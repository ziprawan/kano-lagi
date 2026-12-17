package utility

import (
	"context"
	"strings"

	"kano/internal/bot"
	"kano/internal/feature/identity"
	"kano/internal/store"
)

// Register attaches all group/utility commands (.confess, .confesstarget,
// .enable/.disable, .ta, .redirect) to r.
func Register(r *bot.Router, db *store.DB, idSvc *identity.Service) {
	registerConfess(r, db)
	registerSettings(r, idSvc)
	registerTagAll(r)
	registerRedirect(r)
}

func registerSettings(r *bot.Router, idSvc *identity.Service) {
	r.RegisterCommand(bot.Command{
		Name:        "enable",
		Aliases:     []string{"disable"},
		Category:    "Grup",
		Summary:     "Aktifkan atau nonaktifkan fitur grup (game, confess)",
		Usage:       "{prefix}enable [game | confess]  |  {prefix}disable [game | confess]",
		Description: "Tanpa argumen, menampilkan status fitur grup saat ini.\nDengan `game` atau `confess`, mengaktifkan (`{prefix}enable`) atau menonaktifkan (`{prefix}disable`) fitur tersebut di grup ini.",
		Scope:       bot.ScopeGroup,
		Access:      bot.AccessGroupAdmin,
		Run: func(ctx context.Context, c *bot.Context) error {
			grp, err := c.Group(ctx)
			if err != nil {
				return err
			}

			if len(c.Cmd.Args) == 0 {
				_, err = c.QuoteReplyf(ctx,
					"*Pengaturan Grup:*\n• Game: *%s*\n• Confess: *%s*\n\nUbah dengan `%senable <game|confess>` atau `%sdisable <game|confess>`.",
					boolLabel(grp.IsGameAllowed),
					boolLabel(grp.IsConfessAllowed),
					c.Cmd.Prefix, c.Cmd.Prefix,
				)
				return err
			}

			enable := c.Cmd.Name != "disable"
			feature := strings.ToLower(c.Cmd.Args[0])
			switch feature {
			case "game", "games":
				if _, err := idSvc.SetGroupGameAllowed(ctx, grp.ID, enable); err != nil {
					return err
				}
				_, err = c.QuoteReplyf(ctx, "Fitur *game* di grup ini sekarang *%s*.", boolLabel(enable))
				return err

			case "confess":
				if _, err := idSvc.SetGroupConfessAllowed(ctx, grp.ID, enable); err != nil {
					return err
				}
				_, err = c.QuoteReplyf(ctx, "Fitur *confess* di grup ini sekarang *%s*.", boolLabel(enable))
				return err

			default:
				_, err = c.QuoteReplyf(ctx, "Fitur `%s` tidak dikenal. Pilihan yang tersedia: `game`, `confess`.", feature)
				return err
			}
		},
	})
}

func boolLabel(v bool) string {
	if v {
		return "aktif"
	}
	return "nonaktif"
}
