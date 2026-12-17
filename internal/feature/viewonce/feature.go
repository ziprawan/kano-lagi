// Package viewonce implements .vo (unwrap view-once media) and its emoji
// approval reaction handler using an atomic pending -> processing -> approved/denied flow.
package viewonce

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"kano/internal/bot"
	"kano/internal/store"
	"kano/internal/wa"
)

// Emoji matching strips U+FE0F variation selectors so clients sending bare
// ✔, ☑, or ✖ match identically to ✔️, ☑️, and ✖️.
var (
	approvalEmojis    = []string{"✅", "✔", "☑"}
	disapprovalEmojis = []string{"❌", "✖", "🚫"}
)

var mediaTypeToMMS = map[string]struct {
	waType  whatsmeow.MediaType
	mmsType string
}{
	"image": {waType: whatsmeow.MediaImage, mmsType: "image"},
	"video": {waType: whatsmeow.MediaVideo, mmsType: "video"},
	"audio": {waType: whatsmeow.MediaAudio, mmsType: "audio"},
}

type voMediaMeta struct {
	mediaType    string
	downloadable whatsmeow.DownloadableMessage
	url          string
	mimetype     string
	caption      string
	isPTT        bool
	seconds      int32
	width        int32
	height       int32
}

// Feature owns the .vo command and its approval reaction handler.
type Feature struct {
	db *store.DB
}

func New(db *store.DB) *Feature {
	return &Feature{db: db}
}

// Register attaches .vo and the view-once approval reaction handler to r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "vo",
		Aliases:     []string{"v"},
		Category:    "Utilitas",
		Summary:     "Buka pesan media sekali lihat (view-once)",
		Usage:       "{prefix}vo  (balas pesan view-once)",
		Description: "Membuka pesan foto, video, atau audio sekali lihat yang dibalas.\n• Bila pesan view-once adalah milik Anda sendiri, bot langsung mengirim ulang medianya.\n• Bila milik orang lain, bot mengirim permintaan izin ke pemilik pesan (reaksi ✅ untuk setuju, ❌ untuk menolak).",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run:         f.handleCommand,
	})
	r.RegisterReaction(f.handleReaction)
}

func (f *Feature) handleCommand(ctx context.Context, c *bot.Context) error {
	quoted := c.Quoted(ctx)
	if quoted == nil || quoted.Inner == nil {
		_, err := c.QuoteReply(ctx, "Balas pesan media sekali lihat (view-once) yang ingin dibuka.")
		return err
	}
	if !quoted.IsViewOnce {
		_, err := c.QuoteReply(ctx, "Pesan yang dibalas bukan media sekali lihat (view-once).")
		return err
	}

	meta, ok := extractViewOnceMedia(quoted.Inner)
	if !ok {
		_, err := c.QuoteReply(ctx, "Tipe media sekali lihat ini tidak didukung (hanya foto, video, atau audio).")
		return err
	}
	if err := wa.ValidateDownloadable(meta.downloadable); err != nil {
		_, err = c.QuoteReply(ctx, "Media sekali lihat tidak dapat diunduh (metadata media tidak lengkap).")
		return err
	}

	chatJID := c.ChatJID(ctx).String()
	senderJID := c.SenderJID(ctx)

	existing, err := f.db.Queries.GetVoRequestByMessage(ctx, store.GetVoRequestByMessageParams{
		ChatJid:   chatJID,
		MessageID: quoted.ID,
	})
	if err == nil {
		msg := fmt.Sprintf("Pesan view-once ini sudah pernah diminta oleh @%s", jidUser(existing.RequesterJid))
		switch existing.Status {
		case "approved":
			msg += " dan sudah disetujui oleh pemilik pesan."
		case "denied":
			msg += " dan ditolak oleh pemilik pesan."
		case "processing":
			msg += " dan sedang diproses."
		default:
			msg += " (masih menunggu persetujuan pemilik pesan)."
		}
		_, err = c.QuoteReplyWithContext(ctx, msg, &waE2E.ContextInfo{
			MentionedJID: []string{existing.RequesterJid},
		})
		return err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	// Self-unwrap: download & re-upload cleanly (never mutate quoted protobuf in place).
	if !quoted.Sender.IsEmpty() && c.WA.IsSameUser(ctx, c.Info, quoted.Sender) {
		raw, err := c.WA.Download(ctx, meta.downloadable)
		if err != nil {
			_, _ = c.QuoteReply(ctx, "Gagal mengunduh media view-once.")
			return err
		}
		sent, err := sendUnwrappedMedia(ctx, c.WA, c.Info.Chat, raw, meta.mediaType, meta.mimetype, meta.caption, meta.isPTT, meta.seconds, meta.width, meta.height, c.WA.BuildReplyContextInfo(ctx, c.Info, c.Event.Message))
		if err != nil {
			return err
		}
		c.MarkReplied()
		_ = f.db.Queries.InsertVoRequestApproved(ctx, store.InsertVoRequestApprovedParams{
			ChatJid:           chatJID,
			MessageID:         quoted.ID,
			RequesterJid:      senderJID.String(),
			MessageOwnerJid:   quoted.Sender.String(),
			ApprovalMessageID: sent.ID,
			Url:               meta.url,
			DirectPath:        meta.downloadable.GetDirectPath(),
			MediaKey:          meta.downloadable.GetMediaKey(),
			FileSha256:        meta.downloadable.GetFileSHA256(),
			FileEncSha256:     meta.downloadable.GetFileEncSHA256(),
			MediaType:         meta.mediaType,
			Mimetype:          meta.mimetype,
			Caption:           meta.caption,
			IsPtt:             meta.isPTT,
			Seconds:           meta.seconds,
			Width:             meta.width,
			Height:            meta.height,
		})
		return nil
	}

	if quoted.Sender.IsEmpty() || quoted.Sender.User == "" {
		_, err := c.QuoteReply(ctx, "Gagal mengenali pemilik pesan view-once untuk meminta persetujuan.")
		return err
	}

	prompt := fmt.Sprintf("Menunggu persetujuan dari @%s (berikan reaksi ✅ untuk menyetujui, atau ❌ / abaikan untuk menolak).", quoted.Sender.User)
	sent, err := c.QuoteReplyWithContext(ctx, prompt, &waE2E.ContextInfo{
		MentionedJID: []string{quoted.Sender.String()},
	})
	if err != nil {
		return err
	}

	_, err = f.db.Queries.UpsertPendingVoRequest(ctx, store.UpsertPendingVoRequestParams{
		ChatJid:           chatJID,
		MessageID:         quoted.ID,
		RequesterJid:      senderJID.String(),
		MessageOwnerJid:   quoted.Sender.String(),
		ApprovalMessageID: sent.ID,
		Url:               meta.url,
		DirectPath:        meta.downloadable.GetDirectPath(),
		MediaKey:          meta.downloadable.GetMediaKey(),
		FileSha256:        meta.downloadable.GetFileSHA256(),
		FileEncSha256:     meta.downloadable.GetFileEncSHA256(),
		MediaType:         meta.mediaType,
		Mimetype:          meta.mimetype,
		Caption:           meta.caption,
		IsPtt:             meta.isPTT,
		Seconds:           meta.seconds,
		Width:             meta.width,
		Height:            meta.height,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func (f *Feature) handleReaction(ctx context.Context, c *bot.Context, react *waE2E.ReactionMessage) (bool, error) {
	key := react.GetKey()
	if !wa.IsReactedToMe(c.WA, key) {
		return false, nil
	}

	emoji := normalizeEmoji(react.GetText())
	approved := slices.Contains(approvalEmojis, emoji)
	denied := slices.Contains(disapprovalEmojis, emoji)
	if !approved && !denied {
		return false, nil
	}

	req, err := f.db.Queries.GetVoRequestByApproval(ctx, store.GetVoRequestByApprovalParams{
		ChatJid:           c.ChatJID(ctx).String(),
		ApprovalMessageID: key.GetID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// Only the original view-once sender may approve or deny.
	ownerJID, perr := types.ParseJID(req.MessageOwnerJid)
	if perr != nil || !c.WA.IsSameUser(ctx, c.Info, ownerJID) {
		return true, nil
	}

	// Atomically claim pending -> processing so concurrent reactions cannot race.
	claimed, err := f.db.Queries.ClaimVoRequestForProcessing(ctx, req.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}

	replyCtx := &waE2E.ContextInfo{
		StanzaID:    proto.String(key.GetID()),
		Participant: proto.String(c.WA.SelfCanonicalJID().String()),
		QuotedMessage: &waE2E.Message{
			Conversation: proto.String("Permintaan pembukaan view-once"),
		},
	}

	if denied {
		if err := f.db.Queries.SetVoRequestStatus(ctx, store.SetVoRequestStatusParams{
			ID:     claimed.ID,
			Status: "denied",
		}); err != nil {
			return true, err
		}
		_, err = c.WA.SendText(ctx, c.Info.Chat, "Permintaan ditolak.", replyCtx)
		return true, err
	}

	raw, err := downloadStoredVoMedia(ctx, c.WA, claimed)
	if err != nil {
		// Revert to pending on transient error so the owner can retry cleanly.
		_ = f.db.Queries.SetVoRequestStatus(ctx, store.SetVoRequestStatusParams{ID: claimed.ID, Status: "pending"})
		_, _ = c.WA.SendText(ctx, c.Info.Chat, "Gagal mengunduh media view-once. Silakan coba reaksi ✅ lagi.", replyCtx)
		return true, err
	}

	if _, err := sendUnwrappedMedia(
		ctx, c.WA, c.Info.Chat, raw,
		claimed.MediaType, claimed.Mimetype, claimed.Caption,
		claimed.IsPtt, claimed.Seconds, claimed.Width, claimed.Height,
		replyCtx,
	); err != nil {
		_ = f.db.Queries.SetVoRequestStatus(ctx, store.SetVoRequestStatusParams{ID: claimed.ID, Status: "pending"})
		return true, err
	}

	if err := f.db.Queries.SetVoRequestStatus(ctx, store.SetVoRequestStatusParams{
		ID:     claimed.ID,
		Status: "approved",
	}); err != nil {
		return true, err
	}
	return true, nil
}

func extractViewOnceMedia(msg *waE2E.Message) (voMediaMeta, bool) {
	if msg == nil {
		return voMediaMeta{}, false
	}
	if img := msg.GetImageMessage(); img != nil {
		return voMediaMeta{
			mediaType:    "image",
			downloadable: img,
			url:          img.GetURL(),
			mimetype:     img.GetMimetype(),
			caption:      img.GetCaption(),
			width:        int32(img.GetWidth()),
			height:       int32(img.GetHeight()),
		}, true
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return voMediaMeta{
			mediaType:    "video",
			downloadable: vid,
			url:          vid.GetURL(),
			mimetype:     vid.GetMimetype(),
			caption:      vid.GetCaption(),
			seconds:      int32(vid.GetSeconds()),
			width:        int32(vid.GetWidth()),
			height:       int32(vid.GetHeight()),
		}, true
	}
	if aud := msg.GetAudioMessage(); aud != nil {
		return voMediaMeta{
			mediaType:    "audio",
			downloadable: aud,
			url:          aud.GetURL(),
			mimetype:     aud.GetMimetype(),
			isPTT:        aud.GetPTT(),
			seconds:      int32(aud.GetSeconds()),
		}, true
	}
	return voMediaMeta{}, false
}

func downloadStoredVoMedia(ctx context.Context, cli *wa.Client, req store.VoRequest) ([]byte, error) {
	info, ok := mediaTypeToMMS[req.MediaType]
	if !ok {
		return nil, fmt.Errorf("tipe media tidak dikenal: %q", req.MediaType)
	}
	if req.Url != "" && !strings.HasPrefix(req.Url, "https://web.whatsapp.net") {
		return cli.DownloadAndDecrypt(ctx, req.Url, req.MediaKey, info.waType, req.FileEncSha256, req.FileSha256)
	}
	if req.DirectPath != "" {
		return cli.DownloadMediaWithPath(ctx, req.DirectPath, req.FileEncSha256, req.FileSha256, req.MediaKey, info.waType, info.mmsType)
	}
	return nil, whatsmeow.ErrNoURLPresent
}

func sendUnwrappedMedia(
	ctx context.Context,
	cli *wa.Client,
	chat types.JID,
	raw []byte,
	mediaType, mimetype, caption string,
	isPTT bool,
	seconds, width, height int32,
	ctxInfo *waE2E.ContextInfo,
) (whatsmeow.SendResponse, error) {
	info, ok := mediaTypeToMMS[mediaType]
	if !ok {
		return whatsmeow.SendResponse{}, fmt.Errorf("tipe media tidak dikenal: %q", mediaType)
	}
	up, err := cli.Upload(ctx, raw, info.waType)
	if err != nil {
		return whatsmeow.SendResponse{}, fmt.Errorf("upload ulang media view-once: %w", err)
	}
	now := time.Now().Unix()
	msg := &waE2E.Message{}

	switch mediaType {
	case "image":
		if mimetype == "" {
			mimetype = "image/jpeg"
		}
		img := &waE2E.ImageMessage{
			Mimetype:          proto.String(mimetype),
			URL:               proto.String(up.URL),
			DirectPath:        proto.String(up.DirectPath),
			MediaKey:          up.MediaKey,
			FileEncSHA256:     up.FileEncSHA256,
			FileSHA256:        up.FileSHA256,
			FileLength:        proto.Uint64(up.FileLength),
			MediaKeyTimestamp: proto.Int64(now),
			ContextInfo:       ctxInfo,
		}
		if caption != "" {
			img.Caption = proto.String(caption)
		}
		if width > 0 {
			img.Width = proto.Uint32(uint32(width))
		}
		if height > 0 {
			img.Height = proto.Uint32(uint32(height))
		}
		if thumb, terr := wa.GenerateJPEGThumbnail(raw); terr == nil {
			img.JPEGThumbnail = thumb
		}
		msg.ImageMessage = img

	case "video":
		if mimetype == "" {
			mimetype = "video/mp4"
		}
		vid := &waE2E.VideoMessage{
			Mimetype:          proto.String(mimetype),
			URL:               proto.String(up.URL),
			DirectPath:        proto.String(up.DirectPath),
			MediaKey:          up.MediaKey,
			FileEncSHA256:     up.FileEncSHA256,
			FileSHA256:        up.FileSHA256,
			FileLength:        proto.Uint64(up.FileLength),
			MediaKeyTimestamp: proto.Int64(now),
			ContextInfo:       ctxInfo,
		}
		if caption != "" {
			vid.Caption = proto.String(caption)
		}
		if seconds > 0 {
			vid.Seconds = proto.Uint32(uint32(seconds))
		}
		if width > 0 {
			vid.Width = proto.Uint32(uint32(width))
		}
		if height > 0 {
			vid.Height = proto.Uint32(uint32(height))
		}
		msg.VideoMessage = vid

	case "audio":
		if mimetype == "" {
			mimetype = "audio/ogg; codecs=opus"
		}
		aud := &waE2E.AudioMessage{
			Mimetype:          proto.String(mimetype),
			PTT:               proto.Bool(isPTT),
			URL:               proto.String(up.URL),
			DirectPath:        proto.String(up.DirectPath),
			MediaKey:          up.MediaKey,
			FileEncSHA256:     up.FileEncSHA256,
			FileSHA256:        up.FileSHA256,
			FileLength:        proto.Uint64(up.FileLength),
			MediaKeyTimestamp: proto.Int64(now),
			ContextInfo:       ctxInfo,
		}
		if seconds > 0 {
			aud.Seconds = proto.Uint32(uint32(seconds))
		}
		msg.AudioMessage = aud
	}

	return cli.SendMessage(ctx, chat, msg)
}

func normalizeEmoji(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\ufe0f", "")
}

func jidUser(raw string) string {
	if j, err := types.ParseJID(raw); err == nil && j.User != "" {
		return j.User
	}
	return raw
}
