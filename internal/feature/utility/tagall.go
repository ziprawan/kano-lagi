// Package utility provides group utilities: anonymous confessions, group
// feature toggles, admin-only @all tagging, and SSRF-safe URL redirect inspection.
package utility

import (
	"context"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"kano/internal/bot"
)

func registerTagAll(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "ta",
		Category:    "Grup",
		Summary:     "Mention seluruh anggota grup (@all)",
		Usage:       "{prefix}ta",
		Description: "Menyebut seluruh anggota grup menggunakan fitur bawaan WhatsApp (@all). Hanya dapat digunakan oleh admin grup.",
		Scope:       bot.ScopeGroup,
		Access:      bot.AccessGroupAdmin,
		Run: func(ctx context.Context, c *bot.Context) error {
			_, err := c.QuoteReplyWithContext(ctx, "@all", &waE2E.ContextInfo{
				NonJIDMentions: proto.Uint32(1),
			})
			return err
		},
	})
}
