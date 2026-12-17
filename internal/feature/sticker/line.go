package sticker

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	imagepng "image/png"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/HugoSmits86/nativewebp"
	"github.com/PuerkitoBio/goquery"
	"github.com/kettek/apng"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"kano/internal/platform"
)

const (
	maxLinePageBytes  = 4 << 20 // 4 MiB HTML cap
	maxLineAssetBytes = 5 << 20 // 5 MiB per sticker/cover cap
	maxStickersPerWA  = 30      // WhatsApp enforces at most 30 stickers per pack
	coverTraySizePx   = 96
)

type linePreviewData struct {
	Type              string `json:"type"`
	ID                string `json:"id"`
	StaticURL         string `json:"staticUrl"`
	FallbackStaticURL string `json:"fallbackStaticUrl"`
	AnimationURL      string `json:"animationUrl"`
	PopupURL          string `json:"popupUrl,omitempty"`
}

// LinePackChunk holds one ready-to-upload WhatsApp sticker pack ZIP (<= 30 stickers).
type LinePackChunk struct {
	PackID        string
	Title         string
	Author        string
	TrayIconName  string
	ZipBytes      []byte
	PackSizeBytes uint64
	Stickers      []*waE2E.StickerPackMessage_Sticker
}

// LineScraper fetches and converts LINE Store sticker/emoji pages into
// WhatsApp StickerPackMessage ZIP bundles.
type LineScraper struct {
	http    *http.Client
	builder *Builder
}

func NewLineScraper(builder *Builder) *LineScraper {
	return &LineScraper{
		http:    platform.NewHTTPClient(20 * time.Second),
		builder: builder,
	}
}

// ParseLineURL validates that rawURL points to a LINE stickershop or emojishop product page.
func ParseLineURL(rawURL string) (shopKind, itemID, cleanURL string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", "", "", errors.New("URL tidak dapat diparse")
	}
	if u.Scheme != "https" {
		return "", "", "", errors.New("URL harus menggunakan skema https")
	}
	if u.Host != "store.line.me" {
		return "", "", "", errors.New("URL harus berasal dari store.line.me")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 {
		return "", "", "", errors.New("URL bukan halaman produk stiker/emoji LINE")
	}
	if parts[0] != "stickershop" && parts[0] != "emojishop" {
		return "", "", "", fmt.Errorf("tipe toko tidak didukung: %q (harus stickershop atau emojishop)", parts[0])
	}
	if parts[1] != "product" || strings.TrimSpace(parts[2]) == "" {
		return "", "", "", errors.New("ID produk stiker/emoji tidak ditemukan pada URL")
	}
	shopKind = strings.TrimSuffix(parts[0], "shop")
	return shopKind, parts[2], u.String(), nil
}

// Scrape downloads a LINE sticker/emoji pack, converts every item into a 512x512
// WebP sticker (static or animated APNG), and splits packs > 30 stickers into chunks.
func (s *LineScraper) Scrape(ctx context.Context, rawURL string, onProgress func(title string, total int)) ([]LinePackChunk, error) {
	itemKind, itemID, pageURL, err := ParseLineURL(rawURL)
	if err != nil {
		return nil, err
	}

	pageBytes, err := s.fetchBytes(ctx, pageURL, maxLinePageBytes)
	if err != nil {
		return nil, fmt.Errorf("gagal mengambil halaman LINE Store: %w", err)
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(pageBytes))
	if err != nil {
		return nil, fmt.Errorf("gagal membaca HTML LINE Store: %w", err)
	}

	title := strings.TrimSpace(doc.Find(`[data-test="sticker-name-title"]`).Text())
	if title == "" {
		title = strings.TrimSpace(doc.Find(`[data-test="emoji-name-title"]`).Text())
	}
	if title == "" {
		return nil, errors.New("gagal menemukan nama paket stiker/emoji")
	}

	author := strings.TrimSpace(doc.Find(`[data-test="sticker-author"]`).Text())
	if author == "" {
		author = strings.TrimSpace(doc.Find(`[data-test="emoji-author"]`).Text())
	}
	if author == "" {
		return nil, errors.New("gagal menemukan nama pembuat stiker/emoji")
	}

	coverSel := doc.Find(`[ref="mainImage"]`)
	if coverSel.Length() != 1 {
		return nil, fmt.Errorf("gagal menemukan gambar sampul (ditemukan %d elemen)", coverSel.Length())
	}
	rawCover, ok := coverSel.Attr("data-preview")
	if !ok {
		return nil, errors.New("atribut data-preview pada sampul tidak ditemukan")
	}
	var coverData linePreviewData
	if err := json.Unmarshal([]byte(rawCover), &coverData); err != nil {
		return nil, fmt.Errorf("data sampul tidak valid: %w", err)
	}
	coverWebP, err := s.fetchCoverWebP(ctx, coverData.StaticURL)
	if err != nil {
		return nil, err
	}

	previews := doc.Find(".FnStickerPreviewItem")
	total := previews.Length()
	if total == 0 {
		return nil, errors.New("tidak ada stiker/emoji ditemukan pada halaman ini")
	}
	if onProgress != nil {
		onProgress(title, total)
	}

	type convertedItem struct {
		bytes      []byte
		isAnimated bool
	}
	items := make([]convertedItem, 0, total)
	basePackID := fmt.Sprintf("line_%s_%s", itemKind, itemID)

	for i, sel := range previews.EachIter() {
		rawAttr, ok := sel.Attr("data-preview")
		if !ok {
			return nil, fmt.Errorf("data stiker ke-%d tidak ditemukan", i+1)
		}
		var parsed linePreviewData
		if err := json.Unmarshal([]byte(rawAttr), &parsed); err != nil {
			return nil, fmt.Errorf("gagal membaca metadata stiker ke-%d: %w", i+1, err)
		}

		assetURL, isAnim := selectLineAssetURL(parsed)
		if assetURL == "" {
			return nil, fmt.Errorf("URL stiker ke-%d kosong", i+1)
		}
		rawAsset, err := s.fetchBytes(ctx, assetURL, maxLineAssetBytes)
		if err != nil {
			return nil, fmt.Errorf("gagal mengunduh stiker ke-%d: %w", i+1, err)
		}

		meta := Metadata{
			PackID:        basePackID,
			PackName:      title,
			PackPublisher: author,
		}
		var stkBytes []byte
		if isAnim {
			stkBytes, err = convertAPNGSticker(rawAsset, meta)
		} else {
			stkBytes, err = s.builder.Make(ctx, rawAsset, meta, false)
		}
		if err != nil {
			return nil, fmt.Errorf("gagal mengonversi stiker ke-%d: %w", i+1, err)
		}
		items = append(items, convertedItem{bytes: stkBytes, isAnimated: isAnim})
	}

	// Split into WhatsApp-compatible chunks of at most 30 stickers each.
	chunkCount := (len(items) + maxStickersPerWA - 1) / maxStickersPerWA
	chunks := make([]LinePackChunk, 0, chunkCount)

	for ci := range chunkCount {
		start := ci * maxStickersPerWA
		end := min(start+maxStickersPerWA, len(items))
		sub := items[start:end]

		packID := basePackID
		packTitle := title
		if chunkCount > 1 {
			packID = fmt.Sprintf("%s_%d", basePackID, ci+1)
			packTitle = fmt.Sprintf("%s (%d/%d)", title, ci+1, chunkCount)
		}
		trayName := packID + ".webp"

		var zipBuf bytes.Buffer
		zw := zip.NewWriter(&zipBuf)
		addEntry := func(name string, data []byte) error {
			w, err := zw.Create(name)
			if err != nil {
				return err
			}
			_, err = w.Write(data)
			return err
		}

		if err := addEntry(trayName, coverWebP); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("tambah sampul ke ZIP: %w", err)
		}
		packSize := uint64(len(coverWebP))
		pbStickers := make([]*waE2E.StickerPackMessage_Sticker, len(sub))

		for j, it := range sub {
			fileName := randomStickerFileName()
			if err := addEntry(fileName, it.bytes); err != nil {
				_ = zw.Close()
				return nil, fmt.Errorf("tambah stiker ke ZIP: %w", err)
			}
			packSize += uint64(len(it.bytes))
			pbStickers[j] = &waE2E.StickerPackMessage_Sticker{
				FileName:           proto.String(fileName),
				IsAnimated:         proto.Bool(it.isAnimated),
				Emojis:             []string{""},
				AccessibilityLabel: proto.String(""),
				IsLottie:           proto.Bool(false),
				Mimetype:           proto.String("image/webp"),
			}
		}

		if err := zw.Close(); err != nil {
			return nil, fmt.Errorf("finalisasi ZIP paket stiker: %w", err)
		}

		chunks = append(chunks, LinePackChunk{
			PackID:        packID,
			Title:         packTitle,
			Author:        author,
			TrayIconName:  trayName,
			ZipBytes:      zipBuf.Bytes(),
			PackSizeBytes: packSize,
			Stickers:      pbStickers,
		})
	}

	return chunks, nil
}

func (s *LineScraper) fetchBytes(ctx context.Context, targetURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", platform.UserAgent)

	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status HTTP %s", resp.Status)
	}
	return platform.ReadLimited(resp.Body, maxBytes)
}

func (s *LineScraper) fetchCoverWebP(ctx context.Context, coverURL string) ([]byte, error) {
	if coverURL == "" {
		return nil, errors.New("URL sampul kosong")
	}
	raw, err := s.fetchBytes(ctx, coverURL, maxLineAssetBytes)
	if err != nil {
		return nil, fmt.Errorf("gagal mengunduh sampul: %w", err)
	}
	img, err := imagepng.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gagal membaca sampul PNG: %w", err)
	}
	tray := FitToSquare(img, coverTraySizePx)
	var out bytes.Buffer
	if err := nativewebp.Encode(&out, tray, nil); err != nil {
		return nil, fmt.Errorf("gagal encode sampul WebP: %w", err)
	}
	return out.Bytes(), nil
}

// selectLineAssetURL picks the animated asset when the LINE item is an
// animation or popup sticker and its animated URL is populated.
func selectLineAssetURL(d linePreviewData) (string, bool) {
	switch d.Type {
	case "animation", "animation_sound":
		if d.AnimationURL != "" {
			return d.AnimationURL, true
		}
	case "popup", "popup_sound":
		if d.PopupURL != "" {
			return d.PopupURL, true
		}
		if d.AnimationURL != "" {
			return d.AnimationURL, true
		}
	}
	if d.StaticURL != "" {
		return d.StaticURL, false
	}
	return d.FallbackStaticURL, false
}

// convertAPNGSticker decodes an APNG via kettek/apng, composites frames
// according to APNG blend/dispose ops, fits each frame onto 512x512, encodes
// each frame with nativewebp, and muxes into an animated WebP with EXIF.
func convertAPNGSticker(rawAPNG []byte, meta Metadata) ([]byte, error) {
	cfg, err := imagepng.DecodeConfig(bytes.NewReader(rawAPNG))
	if err != nil {
		return nil, fmt.Errorf("baca header PNG: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errors.New("dimensi APNG tidak valid")
	}

	decoded, err := apng.DecodeAll(bytes.NewReader(rawAPNG))
	if err != nil {
		return nil, fmt.Errorf("decode APNG: %w", err)
	}
	rendered := compositeAPNGFrames(decoded.Frames, cfg.Width, cfg.Height)
	if len(rendered) == 0 {
		return nil, errors.New("APNG tidak memiliki frame yang dapat dirender")
	}

	exif, err := BuildWhatsAppEXIF(meta)
	if err != nil {
		return nil, err
	}

	animFrames := make([]AnimFrame, 0, len(rendered))
	for i, rf := range rendered {
		sq := FitToSquare(rf.img, stickerCanvasSize)
		var enc bytes.Buffer
		if err := nativewebp.Encode(&enc, sq, nil); err != nil {
			return nil, fmt.Errorf("encode frame %d ke WebP: %w", i, err)
		}
		vp8, vp8l, alph, err := extractSingleFrame(enc.Bytes())
		if err != nil {
			return nil, fmt.Errorf("ekstrak frame %d: %w", i, err)
		}
		animFrames = append(animFrames, AnimFrame{
			DurationMS: rf.durationMS,
			Width:      stickerCanvasSize,
			Height:     stickerCanvasSize,
			VP8:        vp8,
			VP8L:       vp8l,
			ALPH:       alph,
		})
	}
	return BuildAnimatedWebP(animFrames, stickerCanvasSize, stickerCanvasSize, exif)
}

type compositedFrame struct {
	img        *image.RGBA
	durationMS uint32
}

func compositeAPNGFrames(frames []apng.Frame, width, height int) []compositedFrame {
	if len(frames) == 0 || width <= 0 || height <= 0 {
		return nil
	}
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	var prev *image.RGBA
	out := make([]compositedFrame, 0, len(frames))

	for _, f := range frames {
		// APNG spec: if IsDefault is true and other animation frames exist, the
		// default IDAT image is only a fallback for non-APNG viewers.
		if f.IsDefault && len(frames) > 1 {
			continue
		}
		if f.Image == nil {
			continue
		}
		b := f.Image.Bounds()
		dst := image.Rect(f.XOffset, f.YOffset, f.XOffset+b.Dx(), f.YOffset+b.Dy())

		if f.DisposeOp == apng.DISPOSE_OP_PREVIOUS {
			prev = cloneRGBA(canvas)
		}

		switch f.BlendOp {
		case apng.BLEND_OP_SOURCE:
			draw.Draw(canvas, dst, f.Image, b.Min, draw.Src)
		default: // apng.BLEND_OP_OVER
			draw.Draw(canvas, dst, f.Image, b.Min, draw.Over)
		}

		den := uint32(f.DelayDenominator)
		if den == 0 {
			// Per APNG spec, denominator 0 means 100 (centiseconds).
			den = 100
		}
		durMS := uint32(f.DelayNumerator) * 1000 / den
		out = append(out, compositedFrame{
			img:        cloneRGBA(canvas),
			durationMS: durMS,
		})

		switch f.DisposeOp {
		case apng.DISPOSE_OP_BACKGROUND:
			draw.Draw(canvas, dst, image.Transparent, image.Point{}, draw.Src)
		case apng.DISPOSE_OP_PREVIOUS:
			if prev != nil {
				canvas = cloneRGBA(prev)
			} else {
				canvas = image.NewRGBA(image.Rect(0, 0, width, height))
			}
		}
	}
	return out
}

func cloneRGBA(src *image.RGBA) *image.RGBA {
	dst := image.NewRGBA(src.Bounds())
	copy(dst.Pix, src.Pix)
	return dst
}

func randomStickerFileName() string {
	token := make([]byte, 24)
	_, _ = rand.Read(token)
	return base64.RawURLEncoding.EncodeToString(token) + ".webp"
}

// buildStickerPackMessage constructs the WhatsApp protobuf payload for one uploaded chunk.
func buildStickerPackMessage(chunk LinePackChunk, up whatsmeow.UploadResponse) *waE2E.Message {
	return &waE2E.Message{
		StickerPackMessage: &waE2E.StickerPackMessage{
			StickerPackID:    proto.String(chunk.PackID),
			Name:             proto.String(chunk.Title),
			Publisher:        proto.String(chunk.Author),
			PackDescription:  proto.String(""),
			Stickers:         chunk.Stickers,
			FileLength:       proto.Uint64(up.FileLength),
			FileSHA256:       up.FileSHA256,
			FileEncSHA256:    up.FileEncSHA256,
			MediaKey:         up.MediaKey,
			DirectPath:       proto.String(up.DirectPath),
			TrayIconFileName: proto.String(chunk.TrayIconName),
			StickerPackSize:  proto.Uint64(chunk.PackSizeBytes),
		},
	}
}
