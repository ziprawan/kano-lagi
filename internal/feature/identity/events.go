package identity

import (
	"context"
	"strings"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"kano/internal/bot"
	"kano/internal/wa"
)

// RegisterCommands registers the hidden owner-only .rg command.
func (s *Service) RegisterCommands(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "rg",
		Category:    "Admin",
		Summary:     "Segarkan ulang metadata dan anggota seluruh grup",
		Usage:       "{prefix}rg",
		Description: "Mengambil ulang info dan daftar peserta dari WhatsApp untuk seluruh grup yang tersimpan di database.",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessOwner,
		Hidden:      true,
		Run: func(ctx context.Context, c *bot.Context) error {
			refreshed, failed, err := s.RefreshAllGroups(ctx)
			if err != nil {
				_, _ = c.QuoteReplyf(ctx, "Gagal menyegarkan grup: %s.", err.Error())
				return err
			}
			_, err = c.QuoteReplyf(ctx, "Selesai menyegarkan grup. Berhasil: %d, gagal: %d.", refreshed, failed)
			return err
		},
	})
}

// RegisterEvents attaches real-time identity sync hooks to the WhatsApp event router.
func (s *Service) RegisterEvents(er *wa.EventRouter) {
	er.OnGroupInfo(func(ctx context.Context, ev *events.GroupInfo) error {
		return s.ApplyGroupInfoEvent(ctx, ev)
	})

	er.OnJoinedGroup(func(ctx context.Context, ev *events.JoinedGroup) error {
		s.log.Info("bergabung ke grup", "group", ev.JID.String(), "name", ev.Name)
		_, err := s.SyncGroupInfo(ctx, &ev.GroupInfo)
		return err
	})

	er.OnPushName(func(ctx context.Context, ev *events.PushName) error {
		if ev.NewPushName == "" {
			return nil
		}
		_, err := s.EnsureContact(ctx, ev.JID, ev.NewPushName)
		return err
	})

	er.OnHistorySync(func(ctx context.Context, ev *events.HistorySync) error {
		return s.handleHistorySync(ctx, ev)
	})

	er.OnUndecryptable(func(ctx context.Context, ev *events.UndecryptableMessage) error {
		if ev.IsUnavailable && ev.UnavailableType == events.UnavailableTypeViewOnce {
			if err := s.wa.MarkRead(ctx, []types.MessageID{ev.Info.ID}, ev.Info.Chat, ev.Info.Sender); err != nil {
				s.log.Debug("gagal menandai pesan view-once tidak tersedia sebagai terbaca", "err", err)
			}
		}
		return nil
	})
}

func (s *Service) handleHistorySync(ctx context.Context, ev *events.HistorySync) error {
	if ev == nil || ev.Data == nil {
		return nil
	}

	if pushes := ev.Data.GetPushnames(); len(pushes) > 0 {
		pnNames := make(map[types.JID]string)
		lidNames := make(map[types.JID]string)
		var pns []types.JID

		for _, p := range pushes {
			if p == nil || p.GetID() == "" || p.GetPushname() == "" {
				continue
			}
			jid, err := types.ParseJID(p.GetID())
			if err != nil {
				continue
			}
			jid = jid.ToNonAD()
			switch jid.Server {
			case types.DefaultUserServer:
				if _, ok := pnNames[jid]; !ok {
					pns = append(pns, jid)
				}
				pnNames[jid] = p.GetPushname()
			case types.HiddenUserServer:
				lidNames[jid] = p.GetPushname()
			}
		}

		if len(pns) > 0 {
			resolved, err := s.wa.ResolveManyToLID(ctx, pns)
			if err != nil {
				s.log.Warn("gagal resolusi LID massal saat HistorySync", "err", err)
			} else {
				for pn, name := range pnNames {
					if lid, ok := resolved[pn]; ok && !lid.IsEmpty() && lid.User != "" {
						lidNames[lid.ToNonAD()] = name
					}
				}
			}
		}

		if err := s.BulkUpsertPushNames(ctx, lidNames); err != nil {
			s.log.Error("gagal menyimpan pushname dari HistorySync", "err", err)
		}
	}

	for _, conv := range ev.Data.GetConversations() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if conv == nil || conv.GetID() == "" {
			continue
		}
		jid, err := types.ParseJID(conv.GetID())
		if err != nil || jid.Server != types.GroupServer {
			continue
		}
		if _, err := s.EnsureGroup(ctx, jid); err != nil {
			// Left/removed groups in old history routinely return "not participating".
			if strings.Contains(strings.ToLower(err.Error()), "not participating") {
				s.log.Debug("melewati grup lama dari HistorySync (bukan anggota)", "group", jid.String())
			} else {
				s.log.Warn("gagal inisialisasi grup dari HistorySync", "group", jid.String(), "err", err)
			}
		}
	}
	return nil
}
