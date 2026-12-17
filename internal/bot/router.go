package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"

	"kano/internal/platform"
	"kano/internal/wa"
)

// Scope restricts where a command may be invoked.
type Scope uint8

const (
	ScopeAny Scope = iota
	ScopeDM
	ScopeGroup
)

// Access controls who is allowed to invoke a command.
type Access uint8

const (
	AccessAll Access = iota
	AccessGroupAdmin
	AccessOwner
)

// Command describes a bot command declaratively so permissions, scope checks,
// feature flags, and Indonesian .help docs live in one place.
type Command struct {
	Name         string
	Aliases      []string
	Category     string
	Summary      string
	Usage        string // May contain {prefix}, replaced with caller's actual prefix.
	Description  string // May contain {prefix}, replaced with caller's actual prefix.
	Scope        Scope
	Access       Access
	RequireGames bool // In groups, requires groups.is_game_allowed == true.
	Hidden       bool // Omitted from .help for non-owners.
	Run          func(ctx context.Context, c *Context) error
}

// ReactionHandler inspects an incoming ReactionMessage. Returning handled=true
// stops further reaction handlers from running on the same event.
type ReactionHandler func(ctx context.Context, c *Context, react *waE2E.ReactionMessage) (handled bool, err error)

// Router dispatches incoming messages to registered commands and reaction handlers.
type Router struct {
	cfg      *platform.Config
	wa       *wa.Client
	identity IdentityProvider
	log      *slog.Logger

	commands  []*Command
	byName    map[string]*Command
	reactions []ReactionHandler
}

// NewRouter creates a command & reaction router and registers built-in commands.
func NewRouter(cfg *platform.Config, waClient *wa.Client, identity IdentityProvider, log *slog.Logger) *Router {
	r := &Router{
		cfg:      cfg,
		wa:       waClient,
		identity: identity,
		log:      log.With("component", "router"),
		byName:   make(map[string]*Command),
	}
	r.registerBuiltins()
	return r
}

// RegisterCommand adds cmd (and all of its aliases) to the dispatch table.
func (r *Router) RegisterCommand(cmd Command) {
	cmd.Name = strings.ToLower(strings.TrimSpace(cmd.Name))
	stored := &cmd
	r.commands = append(r.commands, stored)
	r.byName[cmd.Name] = stored
	for _, alias := range cmd.Aliases {
		a := strings.ToLower(strings.TrimSpace(alias))
		if a != "" {
			r.byName[a] = stored
		}
	}
}

// RegisterReaction adds a reaction handler invoked on incoming ReactionMessages.
func (r *Router) RegisterReaction(h ReactionHandler) {
	r.reactions = append(r.reactions, h)
}

// HandleMessage is the top-level message entry point wired into wa.EventRouter.
func (r *Router) HandleMessage(ctx context.Context, ev *events.Message) error {
	if ev == nil || ev.Message == nil {
		return nil
	}

	// Enforce OwnerOnlyMode BEFORE MarkRead or any database lookup.
	if r.cfg.OwnerOnlyMode && !r.wa.IsSameUser(ctx, ev.Info, r.cfg.OwnerJID) {
		return nil
	}

	if r.cfg.MarkRead && !ev.Info.IsFromMe {
		if err := r.wa.MarkRead(ctx, []string{ev.Info.ID}, ev.Info.Chat, ev.Info.Sender); err != nil {
			r.log.Warn("gagal menandai pesan terbaca", "chat", ev.Info.Chat.String(), "id", ev.Info.ID, "err", err)
		}
	}

	inner, isVO := wa.Unwrap(ev.Message)
	if inner == nil {
		return nil
	}

	msgCtx := &Context{
		WA:         r.wa,
		Log:        r.log,
		Config:     r.cfg,
		Identity:   r.identity,
		Event:      ev,
		Info:       ev.Info,
		Inner:      inner,
		IsViewOnce: isVO,
	}

	// Route reactions separately from text commands.
	if react := inner.GetReactionMessage(); react != nil {
		return r.dispatchReaction(ctx, msgCtx, react)
	}

	text := wa.ExtractText(ev.Message)
	if text == "" {
		return nil
	}

	parsed, ok, parseErr := Parse(r.cfg.Prefixes, text)
	if !ok {
		return nil
	}
	cmd, found := r.byName[parsed.Name]
	if !found {
		return nil
	}
	msgCtx.Cmd = parsed

	if parseErr != nil {
		_, _ = msgCtx.QuoteReplyf(ctx, "Gagal memproses argumen perintah: %s.", parseErr.Error())
		return nil
	}

	return r.executeCommand(ctx, msgCtx, cmd)
}

func (r *Router) dispatchReaction(ctx context.Context, c *Context, react *waE2E.ReactionMessage) error {
	var errs []error
	for _, h := range r.reactions {
		handled, err := h(ctx, c, react)
		if err != nil {
			errs = append(errs, err)
		}
		if handled {
			break
		}
	}
	return errors.Join(errs...)
}

func (r *Router) executeCommand(ctx context.Context, c *Context, cmd *Command) error {
	// 1. Access: Owner check first so hidden owner commands stay invisible.
	if cmd.Access == AccessOwner && !c.IsOwner(ctx) {
		if !cmd.Hidden {
			_, _ = c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan oleh pemilik bot.")
		}
		return nil
	}

	// 2. Scope check (strictly from Chat JID, never from nullable DB state).
	switch cmd.Scope {
	case ScopeDM:
		if c.IsGroup() {
			_, _ = c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di chat pribadi (DM).")
			return nil
		}
	case ScopeGroup:
		if !c.IsGroup() {
			_, _ = c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di dalam grup.")
			return nil
		}
	}

	// 3. Group admin check (bot owner is always allowed).
	if cmd.Access == AccessGroupAdmin && c.IsGroup() && !c.IsOwner(ctx) {
		part, err := c.Participant(ctx)
		if err != nil {
			r.log.Error("gagal memeriksa hak admin grup", "cmd", cmd.Name, "chat", c.Info.Chat.String(), "err", err)
			_, _ = c.QuoteReply(ctx, "Gagal memeriksa status admin grup. Silakan coba lagi nanti.")
			return nil
		}
		if !part.IsAdmin() {
			_, _ = c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan oleh admin grup.")
			return nil
		}
	}

	// 4. Feature flag check for group games.
	if cmd.RequireGames && c.IsGroup() {
		grp, err := c.Group(ctx)
		if err != nil {
			r.log.Error("gagal memuat pengaturan grup", "cmd", cmd.Name, "chat", c.Info.Chat.String(), "err", err)
			_, _ = c.QuoteReply(ctx, "Gagal memuat pengaturan grup. Silakan coba lagi nanti.")
			return nil
		}
		if !grp.IsGameAllowed {
			_, _ = c.QuoteReplyf(ctx, "Fitur game sedang dinonaktifkan di grup ini. Admin dapat mengaktifkannya dengan `%senable game`.", c.Cmd.Prefix)
			return nil
		}
	}

	c.Log = r.log.With("cmd", cmd.Name, "chat", c.Info.Chat.String())
	if err := cmd.Run(ctx, c); err != nil {
		c.Log.Error("perintah gagal dieksekusi", "err", err)
		if !c.HasReplied() {
			_, _ = c.QuoteReply(ctx, "Terjadi kesalahan internal. Silakan coba lagi nanti.")
		}
		return fmt.Errorf("command %s: %w", cmd.Name, err)
	}
	return nil
}

// visibleCommands returns registered commands sorted by category and name.
func (r *Router) visibleCommands(includeHidden bool) []*Command {
	out := make([]*Command, 0, len(r.commands))
	for _, cmd := range r.commands {
		if cmd.Hidden && !includeHidden {
			continue
		}
		out = append(out, cmd)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Name < out[j].Name
	})
	return out
}
