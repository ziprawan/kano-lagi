package bot

import (
	"context"
	"fmt"
	"log/slog"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"kano/internal/platform"
	"kano/internal/store"
	"kano/internal/wa"
)

// Participant is a lightweight view of a group member returned by IdentityProvider.
type Participant struct {
	ID         int64
	GroupID    int64
	ContactID  int64
	Role       string
	ContactJID string
	PushName   string
	CustomName string
}

// DisplayName returns the best human-readable label for this participant.
func (p Participant) DisplayName() string {
	if p.CustomName != "" {
		return p.CustomName
	}
	if p.PushName != "" {
		return p.PushName
	}
	return p.ContactJID
}

// IsAdmin reports whether the participant is a group admin or superadmin.
func (p Participant) IsAdmin() bool {
	return p.Role == "admin" || p.Role == "superadmin"
}

// IdentityProvider abstracts lazy contact, group, and participant lookups so
// internal/bot never imports internal/feature/identity directly.
type IdentityProvider interface {
	EnsureContact(ctx context.Context, jid types.JID, pushName string) (store.Contact, error)
	EnsureGroup(ctx context.Context, groupJID types.JID) (store.Group, error)
	EnsureParticipant(ctx context.Context, groupID int64, groupJID types.JID, contactID int64) (Participant, error)
	GetParticipantByJID(ctx context.Context, groupID int64, groupJID types.JID, userJID types.JID) (Participant, error)
}

// Context carries everything a command or reaction handler needs for a single
// incoming WhatsApp message. Contact, group, and participant records are loaded
// lazily so non-command traffic never touches PostgreSQL.
type Context struct {
	WA       *wa.Client
	Log      *slog.Logger
	Config   *platform.Config
	Identity IdentityProvider

	Event      *events.Message
	Info       types.MessageInfo
	Inner      *waE2E.Message
	IsViewOnce bool
	Cmd        ParsedCommand

	replied     bool
	contact     *store.Contact
	group       *store.Group
	participant *Participant
}

// IsGroup reports strictly from the WhatsApp chat JID whether this message
// arrived in a group chat (never inferred from nil DB state).
func (c *Context) IsGroup() bool {
	return c.Info.Chat.Server == types.GroupServer
}

// ChatJID returns the canonical chat JID (non-AD; @g.us for groups, canonical
// @lid or non-AD PN for DMs).
func (c *Context) ChatJID(ctx context.Context) types.JID {
	if c.IsGroup() {
		return c.Info.Chat.ToNonAD()
	}
	return c.WA.CanonicalUserJID(ctx, c.Info.Chat)
}

// SenderJID returns the canonical sender JID (preferring @lid when known).
func (c *Context) SenderJID(ctx context.Context) types.JID {
	return c.WA.CanonicalUserJID(ctx, c.Info.Sender)
}

// IsOwner reports whether the sender matches Config.OwnerJID (in either LID or PN form).
func (c *Context) IsOwner(ctx context.Context) bool {
	if c.Config == nil || c.Config.OwnerJID.IsEmpty() {
		return false
	}
	return c.WA.IsSameUser(ctx, c.Info, c.Config.OwnerJID)
}

// Contact lazily upserts and caches the sender's contact row.
func (c *Context) Contact(ctx context.Context) (store.Contact, error) {
	if c.contact != nil {
		return *c.contact, nil
	}
	if c.Identity == nil {
		return store.Contact{}, fmt.Errorf("identity provider tidak tersedia")
	}
	sender := c.SenderJID(ctx)
	if sender.IsEmpty() || sender.User == "" {
		return store.Contact{}, fmt.Errorf("JID pengirim kosong")
	}
	ct, err := c.Identity.EnsureContact(ctx, sender, c.Info.PushName)
	if err != nil {
		return store.Contact{}, err
	}
	c.contact = &ct
	return ct, nil
}

// Group lazily loads (or initializes via WhatsApp) and caches the group row.
func (c *Context) Group(ctx context.Context) (store.Group, error) {
	if !c.IsGroup() {
		return store.Group{}, fmt.Errorf("bukan chat grup")
	}
	if c.group != nil {
		return *c.group, nil
	}
	if c.Identity == nil {
		return store.Group{}, fmt.Errorf("identity provider tidak tersedia")
	}
	grp, err := c.Identity.EnsureGroup(ctx, c.Info.Chat.ToNonAD())
	if err != nil {
		return store.Group{}, err
	}
	c.group = &grp
	return grp, nil
}

// Participant lazily loads and caches the sender's participant record in this group.
func (c *Context) Participant(ctx context.Context) (Participant, error) {
	if c.participant != nil {
		return *c.participant, nil
	}
	grp, err := c.Group(ctx)
	if err != nil {
		return Participant{}, err
	}
	ct, err := c.Contact(ctx)
	if err != nil {
		return Participant{}, err
	}
	part, err := c.Identity.EnsureParticipant(ctx, grp.ID, c.Info.Chat.ToNonAD(), ct.ID)
	if err != nil {
		return Participant{}, err
	}
	c.participant = &part
	return part, nil
}

// Quoted extracts the replied-to message (unwrapping ephemeral envelopes).
func (c *Context) Quoted(ctx context.Context) *wa.QuotedMessage {
	return wa.ExtractQuoted(ctx, c.WA, c.Info, c.Event.Message)
}

// MarkReplied marks that the handler already sent a user-facing reply so the
// router will not append a redundant generic error message.
func (c *Context) MarkReplied() { c.replied = true }

// HasReplied reports whether this context has already replied to the chat.
func (c *Context) HasReplied() bool { return c.replied }

// Reply sends a plain (non-quoted) text message in the current chat.
func (c *Context) Reply(ctx context.Context, text string) (whatsmeow.SendResponse, error) {
	c.replied = true
	return c.WA.SendText(ctx, c.Info.Chat, text, nil)
}

// QuoteReply sends a literal quoted text reply (no fmt.Sprintf formatting).
func (c *Context) QuoteReply(ctx context.Context, text string) (whatsmeow.SendResponse, error) {
	c.replied = true
	return c.WA.QuoteReply(ctx, c.Info, c.Event.Message, text, nil)
}

// QuoteReplyf sends a formatted quoted text reply.
func (c *Context) QuoteReplyf(ctx context.Context, format string, args ...any) (whatsmeow.SendResponse, error) {
	c.replied = true
	return c.WA.QuoteReplyf(ctx, c.Info, c.Event.Message, format, args...)
}

// QuoteReplyWithContext sends a quoted text reply merged with extra ContextInfo
// (such as MentionedJID or NonJIDMentions).
func (c *Context) QuoteReplyWithContext(ctx context.Context, text string, extra *waE2E.ContextInfo) (whatsmeow.SendResponse, error) {
	c.replied = true
	return c.WA.QuoteReply(ctx, c.Info, c.Event.Message, text, extra)
}

// ReplySticker uploads and sends a WebP sticker quoting the incoming message.
func (c *Context) ReplySticker(ctx context.Context, webpBytes []byte, isAnimated bool) (whatsmeow.SendResponse, error) {
	c.replied = true
	return c.WA.ReplySticker(ctx, c.Info, c.Event.Message, webpBytes, isAnimated, true)
}

// ReplyImage uploads and sends an image with caption quoting the incoming message.
func (c *Context) ReplyImage(ctx context.Context, imgBytes []byte, mimetype, caption string) (whatsmeow.SendResponse, error) {
	c.replied = true
	return c.WA.ReplyImage(ctx, c.Info, c.Event.Message, imgBytes, mimetype, caption, true, nil)
}

// React sends an emoji reaction on the incoming message.
func (c *Context) React(ctx context.Context, emoji string) (whatsmeow.SendResponse, error) {
	return c.WA.React(ctx, c.Info, emoji)
}
