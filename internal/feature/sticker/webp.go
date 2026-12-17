// Package sticker implements WhatsApp static/animated stickers (.stk) and
// LINE sticker/emoji pack conversion (.stkline).
package sticker

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
)

// Metadata is serialized into WhatsApp's custom TIFF tag 0x5741 inside a WebP
// EXIF chunk so clients show pack name, publisher, and emoji tags.
type Metadata struct {
	PackID        string   `json:"sticker-pack-id,omitempty"`
	PackName      string   `json:"sticker-pack-name,omitempty"`
	PackPublisher string   `json:"sticker-pack-publisher,omitempty"`
	Emojis        []string `json:"emojis,omitempty"`
}

// AnimFrame holds one WebP bitstream frame (VP8 or VP8L, plus optional ALPH)
// ready to be muxed into an animated WebP container.
type AnimFrame struct {
	DurationMS uint32
	Width      uint32
	Height     uint32
	VP8        []byte
	VP8L       []byte
	ALPH       []byte
}

// webpChunk represents a raw 4CC RIFF sub-chunk inside a WEBP container.
type webpChunk struct {
	fourCC string
	data   []byte
}

// BuildWhatsAppEXIF builds the 22-byte little-endian TIFF header expected by
// WhatsApp (tag 0x5741, type UNDEFINED, offset 0x16) followed by the JSON bytes.
func BuildWhatsAppEXIF(meta Metadata) ([]byte, error) {
	payload, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("marshal metadata stiker: %w", err)
	}
	// Fixed 22-byte WhatsApp TIFF/EXIF header:
	//   "II" (LE), magic 42, IFD0 offset 8, 1 entry:
	//   tag 0x5741, type 7 (UNDEFINED), count len(payload), value offset 22 (0x16).
	hdr := [22]byte{
		0x49, 0x49, 0x2A, 0x00,
		0x08, 0x00, 0x00, 0x00,
		0x01, 0x00,
		0x41, 0x57, 0x07, 0x00,
		0x00, 0x00, 0x00, 0x00, // length filled below
		0x16, 0x00, 0x00, 0x00,
	}
	binary.LittleEndian.PutUint32(hdr[14:18], uint32(len(payload)))

	out := make([]byte, 0, len(hdr)+len(payload))
	out = append(out, hdr[:]...)
	out = append(out, payload...)
	return out, nil
}

// InjectEXIF parses a WebP file, replaces any existing EXIF chunk with exif,
// ensures a valid VP8X extended header with accurate dimensions and HasAlpha,
// and forces ANIM.LoopCount to 0 (infinite loop) on animated stickers.
func InjectEXIF(webpBytes, exif []byte) ([]byte, error) {
	chunks, err := parseWebPChunks(webpBytes)
	if err != nil {
		return nil, err
	}

	var (
		hasICC       bool
		hasAlpha     bool
		hasXMP       bool
		hasANIM      bool
		hasANMF      bool
		width        uint32
		height       uint32
		filtered     = make([]webpChunk, 0, len(chunks)+2)
		vp8xWidth    uint32
		vp8xHeight   uint32
		vp8xHasAlpha bool
	)

	for _, ch := range chunks {
		switch ch.fourCC {
		case "VP8X":
			if len(ch.data) < 10 {
				return nil, errors.New("chunk VP8X tidak valid (terlalu pendek)")
			}
			vp8xHasAlpha = (ch.data[0] & (1 << 4)) != 0
			vp8xWidth = readUint24LE(ch.data[4:7]) + 1
			vp8xHeight = readUint24LE(ch.data[7:10]) + 1
			// VP8X will be rebuilt cleanly at the front.
			continue
		case "EXIF":
			// Always drop existing EXIF so the new metadata replaces it.
			continue
		case "ICCP":
			hasICC = true
		case "ALPH":
			hasAlpha = true
		case "XMP ":
			hasXMP = true
		case "ANIM":
			if len(ch.data) < 6 {
				return nil, errors.New("chunk ANIM tidak valid (terlalu pendek)")
			}
			hasANIM = true
			// Force infinite loop (LoopCount = 0) on animated WhatsApp stickers.
			cp := bytes.Clone(ch.data)
			cp[4], cp[5] = 0, 0
			ch.data = cp
		case "ANMF":
			hasANMF = true
			w, h, alpha, err := inspectANMF(ch.data)
			if err != nil {
				return nil, err
			}
			if w > width {
				width = w
			}
			if h > height {
				height = h
			}
			if alpha {
				hasAlpha = true
			}
		case "VP8L":
			w, h, alpha, err := parseVP8LHeader(ch.data)
			if err != nil {
				return nil, err
			}
			width, height = w, h
			if alpha {
				hasAlpha = true
			}
		case "VP8 ":
			w, h, err := parseVP8Header(ch.data)
			if err != nil {
				return nil, err
			}
			width, height = w, h
		}
		filtered = append(filtered, ch)
	}

	// Prefer dimensions from bitstream/frames; fall back to existing VP8X.
	if width == 0 || height == 0 {
		width, height = vp8xWidth, vp8xHeight
	}
	if width == 0 || height == 0 {
		return nil, errors.New("tidak dapat menentukan dimensi gambar WebP")
	}
	if vp8xHasAlpha {
		hasAlpha = true
	}

	vp8xData, err := buildVP8X(width, height, hasICC, hasAlpha, len(exif) > 0, hasXMP, hasANIM && hasANMF)
	if err != nil {
		return nil, err
	}

	outChunks := make([]webpChunk, 0, len(filtered)+2)
	outChunks = append(outChunks, webpChunk{fourCC: "VP8X", data: vp8xData})
	outChunks = append(outChunks, filtered...)
	if len(exif) > 0 {
		outChunks = append(outChunks, webpChunk{fourCC: "EXIF", data: exif})
	}
	return buildWebP(outChunks), nil
}

// BuildAnimatedWebP assembles an animated WebP container from encoded frames
// and appends the given WhatsApp EXIF payload.
func BuildAnimatedWebP(frames []AnimFrame, width, height uint32, exif []byte) ([]byte, error) {
	if len(frames) == 0 {
		return nil, errors.New("tidak ada frame untuk WebP animasi")
	}
	if width == 0 || height == 0 {
		return nil, errors.New("dimensi WebP animasi harus > 0")
	}

	hasAlpha := false
	anmfChunks := make([]webpChunk, 0, len(frames))
	for i, f := range frames {
		fw, fh := f.Width, f.Height
		if fw == 0 {
			fw = width
		}
		if fh == 0 {
			fh = height
		}
		if len(f.ALPH) > 0 {
			hasAlpha = true
		}
		if len(f.VP8L) > 0 {
			_, _, alpha, err := parseVP8LHeader(f.VP8L)
			if err != nil {
				return nil, fmt.Errorf("frame %d VP8L tidak valid: %w", i, err)
			}
			if alpha {
				hasAlpha = true
			}
		}

		// ANMF 16-byte header: X(3), Y(3), W-1(3), H-1(3), Duration(3), Flags(1).
		// Flags: bit 1 = blending (1 = do not blend / overwrite canvas), bit 0 = disposal (0 = none).
		var hdr [16]byte
		writeUint24LE(hdr[6:9], fw-1)
		writeUint24LE(hdr[9:12], fh-1)
		writeUint24LE(hdr[12:15], f.DurationMS)
		hdr[15] = 1 << 1 // overwrite canvas cleanly since APNG frames are pre-composited

		var payload bytes.Buffer
		payload.Write(hdr[:])
		if len(f.ALPH) > 0 {
			writeChunk(&payload, "ALPH", f.ALPH)
		}
		switch {
		case len(f.VP8L) > 0:
			writeChunk(&payload, "VP8L", f.VP8L)
		case len(f.VP8) > 0:
			writeChunk(&payload, "VP8 ", f.VP8)
		default:
			return nil, fmt.Errorf("frame %d tidak memiliki payload VP8/VP8L", i)
		}
		anmfChunks = append(anmfChunks, webpChunk{fourCC: "ANMF", data: payload.Bytes()})
	}

	vp8xData, err := buildVP8X(width, height, false, hasAlpha, len(exif) > 0, false, true)
	if err != nil {
		return nil, err
	}
	bg := color.RGBA{0, 0, 0, 0}
	animData := []byte{bg.B, bg.G, bg.R, bg.A, 0, 0} // BGRA + LoopCount 0

	chunks := make([]webpChunk, 0, len(anmfChunks)+3)
	chunks = append(chunks,
		webpChunk{fourCC: "VP8X", data: vp8xData},
		webpChunk{fourCC: "ANIM", data: animData},
	)
	chunks = append(chunks, anmfChunks...)
	if len(exif) > 0 {
		chunks = append(chunks, webpChunk{fourCC: "EXIF", data: exif})
	}
	return buildWebP(chunks), nil
}

// extractSingleFrame extracts the primary VP8/VP8L/ALPH bitstreams from a
// single-frame WebP byte slice (used when muxing APNG frames encoded via nativewebp).
func extractSingleFrame(webpBytes []byte) (vp8, vp8l, alph []byte, err error) {
	chunks, err := parseWebPChunks(webpBytes)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, ch := range chunks {
		switch ch.fourCC {
		case "VP8 ":
			vp8 = ch.data
		case "VP8L":
			vp8l = ch.data
		case "ALPH":
			alph = ch.data
		}
	}
	if len(vp8) == 0 && len(vp8l) == 0 {
		return nil, nil, nil, errors.New("frame WebP tidak memiliki chunk VP8/VP8L")
	}
	return vp8, vp8l, alph, nil
}

func parseWebPChunks(b []byte) ([]webpChunk, error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return nil, errors.New("bukan file RIFF/WEBP yang valid")
	}
	var chunks []webpChunk
	pos := 12
	for pos < len(b) {
		if len(b)-pos < 8 {
			return nil, errors.New("header chunk WebP terpotong")
		}
		fourCC := string(b[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		pos += 8
		if size > uint64(len(b)-pos) {
			return nil, fmt.Errorf("ukuran chunk %q melebihi sisa data", fourCC)
		}
		data := b[pos : pos+int(size)]
		chunks = append(chunks, webpChunk{fourCC: fourCC, data: data})
		pos += int(size)
		// RIFF chunks with odd length are followed by a 1-byte zero pad (if present).
		if size%2 == 1 && pos < len(b) {
			pos++
		}
	}
	return chunks, nil
}

// parseVP8LHeader decodes VP8L lossless dimensions and alpha flag:
// byte 0 = 0x2F signature; bytes 1..4 (little-endian uint32):
//   - bits 0..13:  width - 1
//   - bits 14..27: height - 1
//   - bit 28:      alpha_is_used (byte 4 bit 4)
func parseVP8LHeader(data []byte) (width, height uint32, hasAlpha bool, err error) {
	if len(data) < 5 {
		return 0, 0, false, errors.New("header VP8L terlalu pendek")
	}
	if data[0] != 0x2F {
		return 0, 0, false, fmt.Errorf("signature VP8L tidak valid: 0x%02x", data[0])
	}
	bits := binary.LittleEndian.Uint32(data[1:5])
	width = (bits & 0x3FFF) + 1
	height = ((bits >> 14) & 0x3FFF) + 1
	hasAlpha = (data[4] & 0x10) != 0
	return width, height, hasAlpha, nil
}

// parseVP8Header decodes VP8 lossy keyframe dimensions (RFC 6386).
func parseVP8Header(data []byte) (width, height uint32, err error) {
	if len(data) < 10 {
		return 0, 0, errors.New("header VP8 terlalu pendek")
	}
	if data[3] != 0x9D || data[4] != 0x01 || data[5] != 0x2A {
		return 0, 0, errors.New("start code keyframe VP8 tidak valid")
	}
	width = uint32(binary.LittleEndian.Uint16(data[6:8]) & 0x3FFF)
	height = uint32(binary.LittleEndian.Uint16(data[8:10]) & 0x3FFF)
	return width, height, nil
}

// inspectANMF returns the right/bottom extent (X+W, Y+H) and whether the frame
// contains alpha (ALPH chunk or VP8L with alpha_is_used).
func inspectANMF(data []byte) (maxW, maxH uint32, hasAlpha bool, err error) {
	if len(data) < 16 {
		return 0, 0, false, errors.New("header ANMF terlalu pendek")
	}
	x := readUint24LE(data[0:3]) * 2
	y := readUint24LE(data[3:6]) * 2
	w := readUint24LE(data[6:9]) + 1
	h := readUint24LE(data[9:12]) + 1
	maxW = x + w
	maxH = y + h

	pos := 16
	for pos < len(data) {
		if len(data)-pos < 8 {
			return 0, 0, false, errors.New("sub-chunk ANMF terpotong")
		}
		fourCC := string(data[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if size > uint64(len(data)-pos) {
			return 0, 0, false, fmt.Errorf("ukuran sub-chunk ANMF %q melebihi sisa data", fourCC)
		}
		sub := data[pos : pos+int(size)]
		if fourCC == "ALPH" {
			hasAlpha = true
		} else if fourCC == "VP8L" {
			if _, _, a, perr := parseVP8LHeader(sub); perr == nil && a {
				hasAlpha = true
			}
		}
		pos += int(size)
		if size%2 == 1 && pos < len(data) {
			pos++
		}
	}
	return maxW, maxH, hasAlpha, nil
}

func buildVP8X(width, height uint32, hasICC, hasAlpha, hasEXIF, hasXMP, hasAnim bool) ([]byte, error) {
	const max24 = (1 << 24)
	if width == 0 || height == 0 || width > max24 || height > max24 {
		return nil, fmt.Errorf("dimensi VP8X di luar batas: %dx%d", width, height)
	}
	var out [10]byte
	if hasICC {
		out[0] |= 1 << 5
	}
	if hasAlpha {
		out[0] |= 1 << 4
	}
	if hasEXIF {
		out[0] |= 1 << 3
	}
	if hasXMP {
		out[0] |= 1 << 2
	}
	if hasAnim {
		out[0] |= 1 << 1
	}
	writeUint24LE(out[4:7], width-1)
	writeUint24LE(out[7:10], height-1)
	return out[:], nil
}

func buildWebP(chunks []webpChunk) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	for _, ch := range chunks {
		writeChunk(&body, ch.fourCC, ch.data)
	}
	var out bytes.Buffer
	out.Grow(8 + body.Len())
	out.WriteString("RIFF")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(body.Len()))
	out.Write(sz[:])
	out.Write(body.Bytes())
	return out.Bytes()
}

func writeChunk(buf *bytes.Buffer, fourCC string, data []byte) {
	buf.WriteString(fourCC)
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(data)))
	buf.Write(sz[:])
	buf.Write(data)
	if len(data)%2 == 1 {
		buf.WriteByte(0)
	}
}

func readUint24LE(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}

func writeUint24LE(dst []byte, v uint32) {
	const maxUint24 = (1 << 24) - 1
	if v > maxUint24 {
		v = maxUint24
	}
	dst[0] = byte(v)
	dst[1] = byte(v >> 8)
	dst[2] = byte(v >> 16)
}
