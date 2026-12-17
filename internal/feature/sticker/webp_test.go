package sticker

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"testing"

	"github.com/HugoSmits86/nativewebp"
)

func TestInjectEXIF_VP8LDimensionsAndAlpha(t *testing.T) {
	// Create a 512x512 RGBA image with transparent corners so nativewebp emits VP8L with alpha.
	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	img.SetRGBA(256, 256, color.RGBA{R: 255, G: 0, B: 0, A: 255})

	var raw bytes.Buffer
	if err := nativewebp.Encode(&raw, img, nil); err != nil {
		t.Fatalf("nativewebp.Encode: %v", err)
	}

	exif, err := BuildWhatsAppEXIF(Metadata{
		PackID:        "kano_sticker_packs",
		PackName:      "Test Pack",
		PackPublisher: "Kano",
		Emojis:        []string{"🔥"},
	})
	if err != nil {
		t.Fatalf("BuildWhatsAppEXIF: %v", err)
	}

	out, err := InjectEXIF(raw.Bytes(), exif)
	if err != nil {
		t.Fatalf("InjectEXIF: %v", err)
	}

	chunks, err := parseWebPChunks(out)
	if err != nil {
		t.Fatalf("parseWebPChunks: %v", err)
	}

	var gotVP8X, gotEXIF []byte
	for _, ch := range chunks {
		if ch.fourCC == "VP8X" {
			gotVP8X = ch.data
		}
		if ch.fourCC == "EXIF" {
			gotEXIF = ch.data
		}
	}
	if len(gotVP8X) != 10 {
		t.Fatalf("VP8X len = %d, want 10", len(gotVP8X))
	}
	w := readUint24LE(gotVP8X[4:7]) + 1
	h := readUint24LE(gotVP8X[7:10]) + 1
	if w != 512 || h != 512 {
		t.Fatalf("VP8X dimensions = %dx%d, want 512x512", w, h)
	}
	if gotVP8X[0]&(1<<4) == 0 {
		t.Error("expected VP8X HasAlpha bit to be set for transparent VP8L")
	}
	if gotVP8X[0]&(1<<3) == 0 {
		t.Error("expected VP8X HasEXIF bit to be set")
	}
	if !bytes.Equal(gotEXIF, exif) {
		t.Error("EXIF chunk does not match injected payload")
	}

	// Re-injecting new EXIF must replace the old EXIF instead of silently keeping it.
	exif2, err := BuildWhatsAppEXIF(Metadata{PackID: "new_pack", PackName: "Replaced"})
	if err != nil {
		t.Fatalf("BuildWhatsAppEXIF 2: %v", err)
	}
	out2, err := InjectEXIF(out, exif2)
	if err != nil {
		t.Fatalf("InjectEXIF 2: %v", err)
	}
	chunks2, err := parseWebPChunks(out2)
	if err != nil {
		t.Fatalf("parseWebPChunks 2: %v", err)
	}
	exifCount := 0
	for _, ch := range chunks2 {
		if ch.fourCC == "EXIF" {
			exifCount++
			if !bytes.Equal(ch.data, exif2) {
				t.Errorf("EXIF was not replaced: got %q, want %q", ch.data, exif2)
			}
		}
	}
	if exifCount != 1 {
		t.Fatalf("expected exactly 1 EXIF chunk, got %d", exifCount)
	}
}

func TestInjectEXIF_OddLengthPaddingAndMalformedNoPanic(t *testing.T) {
	// Odd-length EXIF payload must be padded properly and parsed back cleanly.
	oddEXIF := []byte{1, 2, 3, 4, 5}
	vp8l := []byte{0x2F, 0xFF, 0xC1, 0x07, 0x10} // 512x512 with alpha_is_used=1
	var bits uint32 = (511) | (511 << 14) | (1 << 28)
	binary.LittleEndian.PutUint32(vp8l[1:5], bits)

	base := buildWebP([]webpChunk{{fourCC: "VP8L", data: vp8l}})
	out, err := InjectEXIF(base, oddEXIF)
	if err != nil {
		t.Fatalf("InjectEXIF odd EXIF: %v", err)
	}
	if len(out)%2 != 0 {
		t.Fatalf("expected even RIFF length, got %d", len(out))
	}

	malformedInputs := [][]byte{
		nil,
		{},
		[]byte("NOT_RIFF"),
		[]byte("RIFF\x04\x00\x00\x00WEBP"),
		[]byte("RIFF\x10\x00\x00\x00WEBPVP8L\x03\x00\x00\x00\x2f\x00\x00"),
		[]byte("RIFF\x10\x00\x00\x00WEBPVP8X\x02\x00\x00\x00\x00\x00"),
		[]byte("RIFF\x10\x00\x00\x00WEBPANMF\x04\x00\x00\x00\x00\x00\x00\x00"),
		[]byte("RIFF\x0f\x00\x00\x00WEBPVP8 \xff\xff\xff\x7f"),
	}
	for i, bad := range malformedInputs {
		if _, err := InjectEXIF(bad, oddEXIF); err == nil {
			t.Errorf("malformed case %d unexpectedly succeeded", i)
		}
	}
}
