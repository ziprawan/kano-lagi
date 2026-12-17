package bot

import (
	"context"
	"fmt"
	"strings"
)

func (r *Router) registerBuiltins() {
	r.RegisterCommand(Command{
		Name:        "ping",
		Aliases:     []string{"p"},
		Category:    "Umum",
		Summary:     "Cek apakah bot aktif",
		Usage:       "{prefix}ping",
		Description: "Membalas dengan \"Pong!\" untuk memastikan bot sedang aktif dan merespons pesan.",
		Scope:       ScopeAny,
		Access:      AccessAll,
		Run: func(ctx context.Context, c *Context) error {
			_, err := c.QuoteReply(ctx, "Pong!")
			return err
		},
	})

	r.RegisterCommand(Command{
		Name:        "help",
		Aliases:     []string{"man"},
		Category:    "Umum",
		Summary:     "Lihat daftar perintah atau panduan detail",
		Usage:       "{prefix}help [nama_perintah]",
		Description: "Menampilkan daftar seluruh perintah yang tersedia, atau panduan lengkap untuk satu perintah tertentu.\nContoh: `{prefix}help stk` atau `{prefix}help sawit`.",
		Scope:       ScopeAny,
		Access:      AccessAll,
		Run:         r.handleHelp,
	})
}

func (r *Router) handleHelp(ctx context.Context, c *Context) error {
	prefix := c.Cmd.Prefix
	isOwner := c.IsOwner(ctx)

	if len(c.Cmd.Args) > 0 {
		query := strings.ToLower(strings.TrimPrefix(c.Cmd.Args[0], prefix))
		cmd, ok := r.byName[query]
		if !ok || (cmd.Hidden && !isOwner) {
			_, err := c.QuoteReplyf(ctx, "Perintah `%s` tidak ditemukan. Ketik `%shelp` untuk melihat daftar perintah.", query, prefix)
			return err
		}
		_, err := c.QuoteReply(ctx, formatCommandHelp(cmd, prefix))
		return err
	}

	cmds := r.visibleCommands(isOwner)
	var b strings.Builder
	b.WriteString("*Daftar Perintah Kano*\n")
	fmt.Fprintf(&b, "Prefix aktif: `%s`\n", strings.Join(r.cfg.Prefixes, "` `"))

	curCat := ""
	for _, cmd := range cmds {
		cat := cmd.Category
		if cat == "" {
			cat = "Lainnya"
		}
		if cat != curCat {
			curCat = cat
			fmt.Fprintf(&b, "\n*%s*\n", cat)
		}
		fmt.Fprintf(&b, "• `%s%s` — %s\n", prefix, cmd.Name, cmd.Summary)
	}
	fmt.Fprintf(&b, "\nKetik `%shelp <perintah>` untuk melihat cara penggunaan detail.", prefix)

	_, err := c.QuoteReply(ctx, b.String())
	return err
}

func formatCommandHelp(cmd *Command, prefix string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%s%s* — %s\n", prefix, cmd.Name, cmd.Summary)
	if len(cmd.Aliases) > 0 {
		fmt.Fprintf(&b, "Alias: `%s`\n", strings.Join(cmd.Aliases, "`, `"))
	}
	if cmd.Usage != "" {
		usage := strings.ReplaceAll(cmd.Usage, "{prefix}", prefix)
		fmt.Fprintf(&b, "\n*Penggunaan:*\n`%s`\n", usage)
	}
	if cmd.Description != "" {
		desc := strings.ReplaceAll(cmd.Description, "{prefix}", prefix)
		fmt.Fprintf(&b, "\n*Keterangan:*\n%s\n", desc)
	}

	var notes []string
	switch cmd.Scope {
	case ScopeDM:
		notes = append(notes, "Hanya di chat pribadi (DM)")
	case ScopeGroup:
		notes = append(notes, "Hanya di grup")
	}
	switch cmd.Access {
	case AccessGroupAdmin:
		notes = append(notes, "Khusus admin grup")
	case AccessOwner:
		notes = append(notes, "Khusus pemilik bot")
	}
	if cmd.RequireGames {
		notes = append(notes, "Memerlukan fitur game aktif di grup")
	}
	if len(notes) > 0 {
		fmt.Fprintf(&b, "\n*Syarat:* %s", strings.Join(notes, " • "))
	}
	return strings.TrimSpace(b.String())
}
