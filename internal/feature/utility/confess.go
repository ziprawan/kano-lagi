package utility

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"kano/internal/bot"
	"kano/internal/store"
	"kano/internal/wa"
)

func registerConfess(r *bot.Router, db *store.DB) {
	r.RegisterCommand(bot.Command{
		Name:        "confess",
		Aliases:     []string{"c"},
		Category:    "Grup",
		Summary:     "Kirim pesan anonim (teks/media) ke grup tujuan",
		Usage:       "{prefix}confess <pesan>  (atau balas/kirim media dengan caption {prefix}confess)",
		Description: "Mengirim pesan atau media secara anonim ke grup yang mengaktifkan fitur confess. Hanya bisa dilakukan lewat chat pribadi (DM).\nBila Anda tergabung di lebih dari satu grup confess, atur grup tujuan terlebih dahulu dengan `{prefix}confesstarget`.",
		Scope:       bot.ScopeDM,
		Access:      bot.AccessAll,
		Run: func(ctx context.Context, c *bot.Context) error {
			return handleConfess(ctx, c, db)
		},
	})

	r.RegisterCommand(bot.Command{
		Name:        "confesstarget",
		Aliases:     []string{"ct"},
		Category:    "Grup",
		Summary:     "Lihat atau atur grup tujuan confess",
		Usage:       "{prefix}confesstarget [nomor | hapus]",
		Description: "Menampilkan daftar grup yang mengaktifkan confess, memilih grup tujuan berdasarkan nomor, atau menghapus pilihan grup dengan `{prefix}confesstarget hapus`.",
		Scope:       bot.ScopeDM,
		Access:      bot.AccessAll,
		Run: func(ctx context.Context, c *bot.Context) error {
			return handleConfessTarget(ctx, c, db)
		},
	})
}

func handleConfessTarget(ctx context.Context, c *bot.Context, db *store.DB) error {
	ct, err := c.Contact(ctx)
	if err != nil {
		return err
	}

	groups, err := db.Queries.ListEligibleConfessGroups(ctx, ct.ID)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		_, err = c.QuoteReply(ctx, "Belum ada grup yang Anda ikuti yang mengaktifkan fitur confess.")
		return err
	}

	// Clear stale target if the user left the group or confess was disabled.
	currentID := ct.ConfessGroupID
	if currentID != nil && !slices.ContainsFunc(groups, func(g store.Group) bool { return g.ID == *currentID }) {
		currentID = nil
		_ = db.Queries.SetContactConfessGroup(ctx, store.SetContactConfessGroupParams{
			ID:             ct.ID,
			ConfessGroupID: nil,
		})
	}

	if len(c.Cmd.Args) == 0 {
		var b strings.Builder
		b.WriteString("*Daftar Grup Tujuan Confess:*\n")
		for i, g := range groups {
			marker := ""
			if currentID != nil && *currentID == g.ID {
				marker = " *(aktif)*"
			}
			fmt.Fprintf(&b, "%d. %s%s\n", i+1, g.Name, marker)
		}
		fmt.Fprintf(&b, "\nPilih grup dengan `%s%s <nomor>` atau hapus target dengan `%s%s hapus`.",
			c.Cmd.Prefix, c.Cmd.Name, c.Cmd.Prefix, c.Cmd.Name)
		_, err = c.QuoteReply(ctx, b.String())
		return err
	}

	arg := strings.ToLower(c.Cmd.Args[0])
	if arg == "hapus" || arg == "clear" || arg == "reset" || arg == "0" {
		if err := db.Queries.SetContactConfessGroup(ctx, store.SetContactConfessGroupParams{
			ID:             ct.ID,
			ConfessGroupID: nil,
		}); err != nil {
			return err
		}
		_, err = c.QuoteReply(ctx, "Grup tujuan confess berhasil dihapus.")
		return err
	}

	choice, err := strconv.Atoi(arg)
	if err != nil || choice < 1 || choice > len(groups) {
		_, err = c.QuoteReplyf(ctx, "Nomor grup tidak valid. Masukkan angka antara 1 sampai %d.", len(groups))
		return err
	}

	target := groups[choice-1]
	targetID := target.ID
	if err := db.Queries.SetContactConfessGroup(ctx, store.SetContactConfessGroupParams{
		ID:             ct.ID,
		ConfessGroupID: &targetID,
	}); err != nil {
		return err
	}
	_, err = c.QuoteReplyf(ctx, "Grup tujuan confess berhasil diatur ke *%s*.", target.Name)
	return err
}

func handleConfess(ctx context.Context, c *bot.Context, db *store.DB) error {
	ct, err := c.Contact(ctx)
	if err != nil {
		return err
	}

	groups, err := db.Queries.ListEligibleConfessGroups(ctx, ct.ID)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		_, err = c.QuoteReply(ctx, "Belum ada grup yang Anda ikuti yang mengaktifkan fitur confess.")
		return err
	}

	var target *store.Group
	if ct.ConfessGroupID != nil {
		for i := range groups {
			if groups[i].ID == *ct.ConfessGroupID {
				target = &groups[i]
				break
			}
		}
		if target == nil {
			_ = db.Queries.SetContactConfessGroup(ctx, store.SetContactConfessGroupParams{
				ID:             ct.ID,
				ConfessGroupID: nil,
			})
		}
	}
	if target == nil && len(groups) == 1 {
		target = &groups[0]
	}
	if target == nil {
		_, err = c.QuoteReplyf(ctx, "Anda tergabung di beberapa grup confess. Pilih grup tujuan dulu dengan `%sconfesstarget`.", c.Cmd.Prefix)
		return err
	}

	targetJID, err := types.ParseJID(target.Jid)
	if err != nil {
		return err
	}

	textArg := strings.TrimSpace(c.Cmd.RawArgs)
	quoted := c.Quoted(ctx)

	sourceMsg := c.Inner
	isQuoted := false
	if quoted != nil && quoted.Inner != nil {
		sourceMsg = quoted.Inner
		isQuoted = true
	}

	// Build a fresh sanitized WhatsApp message (re-uploading media so cross-chat
	// delivery always works and no sender metadata or link previews leak).
	outMsg, needHeader, extraText, ok, err := buildConfessPayload(ctx, c.WA, sourceMsg, textArg, isQuoted)
	if err != nil {
		_, _ = c.QuoteReply(ctx, "Gagal memproses media confess. Pastikan media valid dan kirim ulang.")
		return err
	}
	if !ok {
		_, _ = c.QuoteReplyf(ctx, "Berikan pesan atau balas/kirim media untuk confess. Contoh: `%sconfess Halo semuanya!`", c.Cmd.Prefix)
		return nil
	}

	if needHeader {
		headerMsg := &waE2E.Message{Conversation: proto.String("*Confess masuk:*")}
		hdrResp, err := c.WA.SendMessage(ctx, targetJID, headerMsg)
		if err != nil {
			return fmt.Errorf("kirim header confess: %w", err)
		}
		replyCtx := &waE2E.ContextInfo{
			StanzaID:      proto.String(hdrResp.ID),
			Participant:   proto.String(c.WA.SelfCanonicalJID().String()),
			QuotedMessage: headerMsg,
		}
		attachContextInfo(outMsg, replyCtx)
		if _, err := c.WA.SendMessage(ctx, targetJID, outMsg); err != nil {
			return fmt.Errorf("kirim media confess: %w", err)
		}
		if extraText != "" {
			if _, err := c.WA.SendText(ctx, targetJID, extraText, replyCtx); err != nil {
				return fmt.Errorf("kirim teks tambahan confess: %w", err)
			}
		}
	} else {
		if _, err := c.WA.SendMessage(ctx, targetJID, outMsg); err != nil {
			return fmt.Errorf("kirim confess: %w", err)
		}
	}

	_, err = c.QuoteReplyf(ctx, "Confess berhasil dikirim ke *%s*.", target.Name)
	return err
}

func buildConfessPayload(
	ctx context.Context,
	cli *wa.Client,
	src *waE2E.Message,
	textArg string,
	isQuoted bool,
) (out *waE2E.Message, needHeader bool, extraText string, ok bool, err error) {
	if src == nil {
		return nil, false, "", false, nil
	}

	formatWithHeader := func(body string) string {
		if body == "" {
			return "*Confess masuk:*"
		}
		return "*Confess masuk:*\n\n" + body
	}

	// Media types: re-upload cleanly so WhatsApp cross-chat decryption always succeeds.
	if img := src.GetImageMessage(); img != nil {
		raw, derr := cli.Download(ctx, img)
		if derr != nil {
			return nil, false, "", false, derr
		}
		up, uerr := cli.Upload(ctx, raw, whatsmeow.MediaImage)
		if uerr != nil {
			return nil, false, "", false, uerr
		}
		caption := textArg
		if caption == "" && isQuoted {
			caption = img.GetCaption()
		}
		msg := &waE2E.ImageMessage{
			Mimetype:          proto.String(nonEmpty(img.GetMimetype(), "image/jpeg")),
			Caption:           proto.String(formatWithHeader(caption)),
			URL:               proto.String(up.URL),
			DirectPath:        proto.String(up.DirectPath),
			MediaKey:          up.MediaKey,
			FileEncSHA256:     up.FileEncSHA256,
			FileSHA256:        up.FileSHA256,
			FileLength:        proto.Uint64(up.FileLength),
			MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
		}
		if thumb, terr := wa.GenerateJPEGThumbnail(raw); terr == nil {
			msg.JPEGThumbnail = thumb
		}
		return &waE2E.Message{ImageMessage: msg}, false, "", true, nil
	}

	if vid := src.GetVideoMessage(); vid != nil {
		raw, derr := cli.Download(ctx, vid)
		if derr != nil {
			return nil, false, "", false, derr
		}
		up, uerr := cli.Upload(ctx, raw, whatsmeow.MediaVideo)
		if uerr != nil {
			return nil, false, "", false, uerr
		}
		caption := textArg
		if caption == "" && isQuoted {
			caption = vid.GetCaption()
		}
		return &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				Mimetype:          proto.String(nonEmpty(vid.GetMimetype(), "video/mp4")),
				Caption:           proto.String(formatWithHeader(caption)),
				Seconds:           vid.Seconds,
				GifPlayback:       vid.GifPlayback,
				URL:               proto.String(up.URL),
				DirectPath:        proto.String(up.DirectPath),
				MediaKey:          up.MediaKey,
				FileEncSHA256:     up.FileEncSHA256,
				FileSHA256:        up.FileSHA256,
				FileLength:        proto.Uint64(up.FileLength),
				MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
			},
		}, false, "", true, nil
	}

	if doc := src.GetDocumentMessage(); doc != nil {
		raw, derr := cli.Download(ctx, doc)
		if derr != nil {
			return nil, false, "", false, derr
		}
		up, uerr := cli.Upload(ctx, raw, whatsmeow.MediaDocument)
		if uerr != nil {
			return nil, false, "", false, uerr
		}
		caption := textArg
		if caption == "" && isQuoted {
			caption = doc.GetCaption()
		}
		return &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{
				Mimetype:          proto.String(nonEmpty(doc.GetMimetype(), "application/octet-stream")),
				FileName:          doc.FileName,
				Title:             doc.Title,
				Caption:           proto.String(formatWithHeader(caption)),
				URL:               proto.String(up.URL),
				DirectPath:        proto.String(up.DirectPath),
				MediaKey:          up.MediaKey,
				FileEncSHA256:     up.FileEncSHA256,
				FileSHA256:        up.FileSHA256,
				FileLength:        proto.Uint64(up.FileLength),
				MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
			},
		}, false, "", true, nil
	}

	if aud := src.GetAudioMessage(); aud != nil {
		raw, derr := cli.Download(ctx, aud)
		if derr != nil {
			return nil, false, "", false, derr
		}
		up, uerr := cli.Upload(ctx, raw, whatsmeow.MediaAudio)
		if uerr != nil {
			return nil, false, "", false, uerr
		}
		return &waE2E.Message{
			AudioMessage: &waE2E.AudioMessage{
				Mimetype:          proto.String(nonEmpty(aud.GetMimetype(), "audio/ogg; codecs=opus")),
				PTT:               aud.PTT,
				Seconds:           aud.Seconds,
				URL:               proto.String(up.URL),
				DirectPath:        proto.String(up.DirectPath),
				MediaKey:          up.MediaKey,
				FileEncSHA256:     up.FileEncSHA256,
				FileSHA256:        up.FileSHA256,
				FileLength:        proto.Uint64(up.FileLength),
				MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
			},
		}, true, textArg, true, nil
	}

	if stk := src.GetStickerMessage(); stk != nil {
		raw, derr := cli.Download(ctx, stk)
		if derr != nil {
			return nil, false, "", false, derr
		}
		up, uerr := cli.Upload(ctx, raw, whatsmeow.MediaImage)
		if uerr != nil {
			return nil, false, "", false, uerr
		}
		return &waE2E.Message{
			StickerMessage: &waE2E.StickerMessage{
				Mimetype:      proto.String("image/webp"),
				IsAnimated:    stk.IsAnimated,
				IsLottie:      stk.IsLottie,
				StickerSentTS: proto.Int64(time.Now().Unix()),
				URL:           proto.String(up.URL),
				DirectPath:    proto.String(up.DirectPath),
				MediaKey:      up.MediaKey,
				FileEncSHA256: up.FileEncSHA256,
				FileSHA256:    up.FileSHA256,
				FileLength:    proto.Uint64(up.FileLength),
			},
		}, true, textArg, true, nil
	}

	// Text message (direct or quoted). Always construct a brand-new Conversation
	// so no sender metadata or stale link previews leak.
	body := textArg
	if body == "" && isQuoted {
		body = wa.ExtractText(src)
	}
	if body == "" {
		return nil, false, "", false, nil
	}
	return &waE2E.Message{
		Conversation: proto.String(formatWithHeader(body)),
	}, false, "", true, nil
}

func attachContextInfo(m *waE2E.Message, ci *waE2E.ContextInfo) {
	if m.AudioMessage != nil {
		m.AudioMessage.ContextInfo = ci
	}
	if m.StickerMessage != nil {
		m.StickerMessage.ContextInfo = ci
	}
}

func nonEmpty(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}
