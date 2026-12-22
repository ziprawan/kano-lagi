package sticker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/HugoSmits86/nativewebp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	stickerCanvasSize     = 512
	maxStaticStickerBytes = 100 * 1024
	maxAnimStickerBytes   = 500 * 1024
	maxAnimDurationSec    = 10.0
)

var (
	ErrUnsupportedImage = errors.New("format gambar tidak didukung")
	ErrDurationTooLong  = errors.New("durasi video melebihi 10 detik")
	ErrFFmpegMissing    = errors.New("ffmpeg/ffprobe tidak tersedia di server")
)

// Builder converts static images and short videos/GIFs into WhatsApp WebP stickers.
type Builder struct {
	ffmpegPath  string
	ffprobePath string
}

// NewBuilder creates a sticker builder backed by the configured ffmpeg/ffprobe binaries.
func NewBuilder(ffmpegPath, ffprobePath string) *Builder {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}
	return &Builder{
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
	}
}

// Make produces a 512x512 WebP sticker (static or animated) with WhatsApp EXIF metadata.
func (b *Builder) Make(ctx context.Context, mediaBytes []byte, meta Metadata, animated bool) ([]byte, error) {
	exif, err := BuildWhatsAppEXIF(meta)
	if err != nil {
		return nil, err
	}

	var rawWebP []byte
	if animated {
		rawWebP, err = b.makeAnimated(ctx, mediaBytes)
	} else {
		rawWebP, err = b.makeStatic(ctx, mediaBytes)
	}
	if err != nil {
		return nil, err
	}
	return InjectEXIF(rawWebP, exif)
}

func (b *Builder) makeStatic(ctx context.Context, mediaBytes []byte) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(mediaBytes))
	if err != nil {
		return nil, ErrUnsupportedImage
	}
	canvas := FitToSquare(src, stickerCanvasSize)

	var buf bytes.Buffer
	if err := nativewebp.Encode(&buf, canvas, nil); err != nil {
		return nil, fmt.Errorf("encode webp statis: %w", err)
	}
	if buf.Len() <= maxStaticStickerBytes {
		return buf.Bytes(), nil
	}

	// Lossless WebP exceeded WhatsApp's 100 KB static limit; if ffmpeg is
	// available, fall back to lossy libwebp stepping down quality.
	if _, err := exec.LookPath(b.ffmpegPath); err != nil {
		return buf.Bytes(), nil
	}
	if lossy, err := b.encodeStaticLossy(ctx, mediaBytes); err == nil && len(lossy) > 0 {
		return lossy, nil
	}
	return buf.Bytes(), nil
}

func (b *Builder) encodeStaticLossy(ctx context.Context, mediaBytes []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "kano_stk_static_*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	inPath := filepath.Join(dir, "in")
	outPath := filepath.Join(dir, "out.webp")
	if err := os.WriteFile(inPath, mediaBytes, 0o600); err != nil {
		return nil, err
	}

	vf := "scale=512:512:force_original_aspect_ratio=decrease,pad=512:512:(ow-iw)/2:(oh-ih)/2:color=0x00000000"
	var last []byte
	for _, q := range []string{"75", "50", "30"} {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, b.ffmpegPath,
			"-y", "-v", "error", "-i", inPath,
			"-vf", vf, "-frames:v", "1",
			"-c:v", "libwebp", "-q:v", q, "-pix_fmt", "yuva420p",
			outPath,
		)
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("ffmpeg statis gagal: %s", stderr.String())
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			return nil, err
		}
		last = data
		if len(data) <= maxStaticStickerBytes {
			return data, nil
		}
	}
	return last, nil
}

type ffprobeOutput struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
		Duration  string `json:"duration"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func (b *Builder) makeAnimated(ctx context.Context, mediaBytes []byte) ([]byte, error) {
	if _, err := exec.LookPath(b.ffmpegPath); err != nil {
		return nil, ErrFFmpegMissing
	}
	if _, err := exec.LookPath(b.ffprobePath); err != nil {
		return nil, ErrFFmpegMissing
	}

	// Write input to a temporary file rather than pipe:0 so MP4 files with
	// trailing moov atoms can be probed and decoded reliably.
	dir, err := os.MkdirTemp("", "kano_stk_anim_*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	inPath := filepath.Join(dir, "in")
	outPath := filepath.Join(dir, "out.webp")
	if err := os.WriteFile(inPath, mediaBytes, 0o600); err != nil {
		return nil, err
	}

	if err := b.checkDuration(ctx, inPath); err != nil {
		return nil, err
	}

	var last []byte
	for _, q := range []string{"50", "30", "15"} {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, b.ffmpegPath, animatedFFmpegArgs(inPath, outPath, q)...)
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("konversi video ke stiker gagal: %s", stderr.String())
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			return nil, err
		}
		last = data
		if len(data) <= maxAnimStickerBytes {
			return data, nil
		}
	}
	if len(last) == 0 {
		return nil, errors.New("hasil konversi stiker animasi kosong")
	}
	return last, nil
}

func animatedFFmpegArgs(inPath, outPath, quality string) []string {
	const vf = "scale=512:512:force_original_aspect_ratio=decrease,format=rgba,pad=512:512:(ow-iw)/2:(oh-ih)/2:color=0x00000000,fps=15"
	return []string{
		"-y", "-v", "error", "-i", inPath,
		"-vf", vf,
		"-c:v", "libwebp_anim", "-lossless", "0", "-q:v", quality,
		"-loop", "0", "-preset", "default", "-an", "-fps_mode", "passthrough",
		"-pix_fmt", "yuva420p",
		outPath,
	}
}

func (b *Builder) checkDuration(ctx context.Context, inPath string) error {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, b.ffprobePath,
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		inPath,
	)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffprobe gagal: %w", err)
	}

	var probe ffprobeOutput
	if err := json.Unmarshal(stdout.Bytes(), &probe); err != nil {
		return fmt.Errorf("parse hasil ffprobe: %w", err)
	}
	if len(probe.Streams) == 0 {
		return errors.New("tidak ditemukan stream media pada file")
	}

	if d, err := strconv.ParseFloat(probe.Format.Duration, 64); err == nil && d > maxAnimDurationSec {
		return ErrDurationTooLong
	}
	for _, s := range probe.Streams {
		if s.CodecType == "video" {
			if d, err := strconv.ParseFloat(s.Duration, 64); err == nil && d > maxAnimDurationSec {
				return ErrDurationTooLong
			}
		}
	}
	return nil
}

// FitToSquare scales src preserving aspect ratio and centers it on a size x size
// transparent RGBA canvas.
func FitToSquare(src image.Image, size int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	if src == nil || size <= 0 {
		return dst
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return dst
	}

	scale := float64(size) / float64(max(w, h))
	newW := max(1, int(math.Round(float64(w)*scale)))
	newH := max(1, int(math.Round(float64(h)*scale)))
	x0 := (size - newW) / 2
	y0 := (size - newH) / 2

	draw.CatmullRom.Scale(dst, image.Rect(x0, y0, x0+newW, y0+newH), src, b, draw.Over, nil)
	return dst
}
