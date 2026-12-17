package sticker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"

	"kano/internal/bot"
	"kano/internal/wa"
)

// Feature wires .stk and .stkline into the bot router.
type Feature struct {
	builder *Builder
	line    *LineScraper
}

// New creates the sticker feature using the configured ffmpeg/ffprobe paths.
func New(ffmpegPath, ffprobePath string) *Feature {
	b := NewBuilder(ffmpegPath, ffprobePath)
	return &Feature{
		builder: b,
		line:    NewLineScraper(b),
	}
}

// Register registers .stk and .stkline on r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "stk",
		Aliases:     []string{"s"},
		Category:    "Stiker",
		Summary:     "Ubah gambar, video, atau GIF menjadi stiker WhatsApp",
		Usage:       `{prefix}stk [name="Nama Paket"] [Penerbit]`,
		Description: "Kirim media (gambar, video <= 10 detik, GIF, atau dokumen gambar/video) dengan caption `{prefix}stk`, atau balas pesan media dengan `{prefix}stk`.\n\nContoh:\n• `{prefix}stk`\n• `{prefix}stk name=\"Stiker Keren\" Kano`",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run:         f.handleStk,
	})

	r.RegisterCommand(bot.Command{
		Name:        "stkline",
		Category:    "Stiker",
		Summary:     "Unduh paket stiker/emoji dari LINE Store",
		Usage:       "{prefix}stkline <url_store_line>",
		Description: "Mengonversi paket stiker atau emoji (statis maupun animasi) dari `https://store.line.me/stickershop/product/...` atau `emojishop` menjadi paket stiker WhatsApp.\nPaket dengan lebih dari 30 stiker otomatis dipecah menjadi beberapa paket.",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run:         f.handleStkLine,
	})
}

func (f *Feature) handleStk(ctx context.Context, c *bot.Context) error {
	targetMsg := c.Inner
	isViewOnce := c.IsViewOnce

	if quoted := c.Quoted(ctx); quoted != nil && quoted.Inner != nil {
		targetMsg = quoted.Inner
		isViewOnce = quoted.IsViewOnce
	}

	dl, isAnimated, err := extractStickerMedia(targetMsg)
	if err != nil {
		_, _ = c.QuoteReply(ctx, err.Error())
		return nil
	}
	if dl == nil {
		_, _ = c.QuoteReply(ctx, "Kirim atau balas gambar, video (maks. 10 detik), GIF, atau dokumen media untuk dibuat stiker.")
		return nil
	}
	if isViewOnce {
		_, _ = c.QuoteReply(ctx, "Media sekali lihat (view-once) tidak dapat dijadikan stiker.")
		return nil
	}
	if err := wa.ValidateDownloadable(dl); err != nil {
		_, _ = c.QuoteReply(ctx, "Media tidak dapat diunduh. Silakan kirim ulang medianya.")
		return nil
	}

	mediaBytes, err := c.WA.Download(ctx, dl)
	if err != nil {
		_, _ = c.QuoteReply(ctx, "Gagal mengunduh media. Silakan kirim ulang medianya.")
		return err
	}

	packName := c.Cmd.NamedFirst("name")
	publisher := strings.Join(c.Cmd.Args, " ")
	meta := Metadata{
		PackID:        "kano_sticker_packs",
		PackName:      packName,
		PackPublisher: publisher,
	}

	stickerBytes, err := f.builder.Make(ctx, mediaBytes, meta, isAnimated)
	if err != nil {
		switch {
		case errors.Is(err, ErrUnsupportedImage):
			_, _ = c.QuoteReply(ctx, "Format gambar tidak didukung. Gunakan JPG, PNG, GIF, atau WebP.")
			return nil
		case errors.Is(err, ErrDurationTooLong):
			_, _ = c.QuoteReply(ctx, "Durasi video terlalu panjang (maksimal 10 detik).")
			return nil
		case errors.Is(err, ErrFFmpegMissing):
			_, _ = c.QuoteReply(ctx, "Konversi stiker animasi sedang tidak tersedia (ffmpeg tidak terpasang di server).")
			return nil
		default:
			_, _ = c.QuoteReply(ctx, "Gagal membuat stiker. Silakan coba lagi nanti.")
			return err
		}
	}

	_, err = c.ReplySticker(ctx, stickerBytes, isAnimated)
	return err
}

func (f *Feature) handleStkLine(ctx context.Context, c *bot.Context) error {
	rawURL := firstToken(c.Cmd.RawArgs)
	if rawURL == "" {
		_, _ = c.QuoteReplyf(ctx, "Masukkan URL LINE Store. Contoh: `%sstkline https://store.line.me/stickershop/product/12345`", c.Cmd.Prefix)
		return nil
	}

	if _, _, _, err := ParseLineURL(rawURL); err != nil {
		_, _ = c.QuoteReplyf(ctx, "URL tidak valid: %s.", err.Error())
		return nil
	}

	chunks, err := f.line.Scrape(ctx, rawURL, func(title string, total int) {
		_, _ = c.QuoteReplyf(ctx, "Memproses paket *%s* (%d stiker)... Mohon tunggu sebentar.", title, total)
	})
	if err != nil {
		_, _ = c.QuoteReplyf(ctx, "Gagal memproses paket LINE: %s.", err.Error())
		return err
	}

	for _, chunk := range chunks {
		up, err := c.WA.Upload(ctx, chunk.ZipBytes, whatsmeow.MediaStickerPack)
		if err != nil {
			_, _ = c.QuoteReply(ctx, "Gagal mengunggah paket stiker ke server WhatsApp.")
			return fmt.Errorf("upload sticker pack %s: %w", chunk.PackID, err)
		}
		if _, err := c.WA.SendMessage(ctx, c.Info.Chat, buildStickerPackMessage(chunk, up)); err != nil {
			return fmt.Errorf("kirim sticker pack %s: %w", chunk.PackID, err)
		}
	}
	return nil
}

func extractStickerMedia(msg *waE2E.Message) (whatsmeow.DownloadableMessage, bool, error) {
	if msg == nil {
		return nil, false, nil
	}
	if img := msg.GetImageMessage(); img != nil {
		return img, false, nil
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		return vid, true, nil
	}
	if ptv := msg.GetPtvMessage(); ptv != nil {
		return ptv, true, nil
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		mime := strings.ToLower(doc.GetMimetype())
		switch {
		case strings.HasPrefix(mime, "video/"):
			return doc, true, nil
		case mime == "image/gif":
			return doc, true, nil
		case strings.HasPrefix(mime, "image/"):
			return doc, false, nil
		default:
			return nil, false, fmt.Errorf("tipe dokumen `%s` tidak didukung untuk stiker", doc.GetMimetype())
		}
	}
	return nil, false, nil
}

func firstToken(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}
