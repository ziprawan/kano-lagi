package wa

import (
	"bytes"
	"context"
	"errors"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var (
	ErrMissingDirectPath    = errors.New("direct path media tidak ditemukan")
	ErrMissingFileEncSHA256 = errors.New("file_enc_sha256 media tidak ditemukan")
	ErrMissingFileSHA256    = errors.New("file_sha256 media tidak ditemukan")
	ErrMissingMediaKey      = errors.New("media_key tidak ditemukan")
)

// QuotedMessage represents the message replied to by an incoming message.
type QuotedMessage struct {
	ID          types.MessageID
	Sender      types.JID // Canonical user JID when resolvable
	Raw         *waE2E.Message
	Inner       *waE2E.Message
	IsViewOnce  bool
	ContextInfo *waE2E.ContextInfo
}

// Unwrap peels WhatsApp's FutureProof wrappers (ephemeral/disappearing, view-once,
// document-with-caption, edited) up to depth 6. isViewOnce is true if ANY wrapper
// was a ViewOnce envelope OR if the inner media message has ViewOnce=true.
func Unwrap(m *waE2E.Message) (inner *waE2E.Message, isViewOnce bool) {
	cur := m
	for range 6 {
		if cur == nil {
			return nil, isViewOnce
		}
		switch {
		case cur.EphemeralMessage != nil:
			cur = cur.EphemeralMessage.GetMessage()
		case cur.ViewOnceMessage != nil:
			isViewOnce = true
			cur = cur.ViewOnceMessage.GetMessage()
		case cur.ViewOnceMessageV2 != nil:
			isViewOnce = true
			cur = cur.ViewOnceMessageV2.GetMessage()
		case cur.ViewOnceMessageV2Extension != nil:
			isViewOnce = true
			cur = cur.ViewOnceMessageV2Extension.GetMessage()
		case cur.DocumentWithCaptionMessage != nil:
			cur = cur.DocumentWithCaptionMessage.GetMessage()
		case cur.EditedMessage != nil:
			cur = cur.EditedMessage.GetMessage()
		default:
			goto done
		}
	}
done:
	if cur != nil {
		if cur.ImageMessage.GetViewOnce() || cur.VideoMessage.GetViewOnce() || cur.AudioMessage.GetViewOnce() || cur.PtvMessage.GetViewOnce() {
			isViewOnce = true
		}
	}
	return cur, isViewOnce
}

// ExtractText returns the trimmed text body or media caption from a message,
// working reliably inside ephemeral/disappearing chats via Unwrap.
func ExtractText(m *waE2E.Message) string {
	inner, _ := Unwrap(m)
	if inner == nil {
		return ""
	}
	if s := inner.GetConversation(); s != "" {
		return strings.TrimSpace(s)
	}
	if ext := inner.GetExtendedTextMessage(); ext != nil && ext.GetText() != "" {
		return strings.TrimSpace(ext.GetText())
	}
	if img := inner.GetImageMessage(); img != nil && img.GetCaption() != "" {
		return strings.TrimSpace(img.GetCaption())
	}
	if vid := inner.GetVideoMessage(); vid != nil && vid.GetCaption() != "" {
		return strings.TrimSpace(vid.GetCaption())
	}
	if doc := inner.GetDocumentMessage(); doc != nil && doc.GetCaption() != "" {
		return strings.TrimSpace(doc.GetCaption())
	}
	return ""
}

// ExtractContextInfo locates the ContextInfo field on any inner message subtype
// using protoreflect (handles ephemeral messages by unwrapping first).
func ExtractContextInfo(m *waE2E.Message) *waE2E.ContextInfo {
	inner, _ := Unwrap(m)
	if inner == nil {
		return nil
	}
	msgRef := inner.ProtoReflect()
	fields := msgRef.Descriptor().Fields()
	const target = protoreflect.Name("contextInfo")

	for i := range fields.Len() {
		f := fields.Get(i)
		if !msgRef.Has(f) || f.Kind() != protoreflect.MessageKind {
			continue
		}
		sub := msgRef.Get(f).Message()
		ciField := sub.Descriptor().Fields().ByName(target)
		if ciField == nil || !sub.Has(ciField) {
			continue
		}
		if ci, ok := sub.Get(ciField).Message().Interface().(*waE2E.ContextInfo); ok {
			return ci
		}
	}
	return nil
}

// ExtractQuoted returns the quoted message if raw is a reply.
// In 1-on-1 DMs, WhatsApp sometimes omits ContextInfo.Participant; in that case
// we derive the author from info.Chat (peer) when the quote is not from the bot.
func ExtractQuoted(ctx context.Context, cli *Client, info types.MessageInfo, raw *waE2E.Message) *QuotedMessage {
	ci := ExtractContextInfo(raw)
	if ci == nil || ci.GetQuotedMessage() == nil {
		return nil
	}
	var sender types.JID
	if part := ci.GetParticipant(); part != "" {
		parsed, err := types.ParseJID(part)
		if err == nil {
			sender = cli.CanonicalUserJID(ctx, parsed)
		}
	} else if info.Chat.Server != types.GroupServer {
		// In DMs, if Participant is omitted, the quoted author is the DM peer
		// (unless the bot itself sent it, which callers distinguish with IsMe).
		sender = cli.CanonicalUserJID(ctx, info.Chat)
	}

	qRaw := ci.GetQuotedMessage()
	qInner, qVO := Unwrap(qRaw)
	return &QuotedMessage{
		ID:          ci.GetStanzaID(),
		Sender:      sender,
		Raw:         qRaw,
		Inner:       qInner,
		IsViewOnce:  qVO,
		ContextInfo: ci,
	}
}

// StripContextInfo clears contextInfo on every populated subtype of m via
// protoreflect instead of a brittle manual type switch.
func StripContextInfo(m *waE2E.Message) {
	if m == nil {
		return
	}
	msgRef := m.ProtoReflect()
	fields := msgRef.Descriptor().Fields()
	const target = protoreflect.Name("contextInfo")

	for i := range fields.Len() {
		f := fields.Get(i)
		if !msgRef.Has(f) || f.Kind() != protoreflect.MessageKind {
			continue
		}
		sub := msgRef.Mutable(f).Message()
		ciField := sub.Descriptor().Fields().ByName(target)
		if ciField != nil && sub.Has(ciField) {
			sub.Clear(ciField)
		}
	}
}

// StripSenderMetadata removes per-chat/sender metadata (MessageContextInfo,
// SenderKeyDistributionMessage, ContextInfo) before forwarding a cloned message
// to another chat (e.g. .confess).
func StripSenderMetadata(m *waE2E.Message) {
	if m == nil {
		return
	}
	m.MessageContextInfo = nil
	m.SenderKeyDistributionMessage = nil
	StripContextInfo(m)
}

// IsReactedToMe reports whether a reaction targets a message sent by this bot.
func IsReactedToMe(cli *Client, key *waCommon.MessageKey) bool {
	if key == nil {
		return false
	}
	if key.GetFromMe() {
		return true
	}
	part := key.GetParticipant()
	if part == "" {
		part = key.GetRemoteJID()
	}
	if part == "" {
		return false
	}
	jid, err := types.ParseJID(part)
	if err != nil {
		return false
	}
	return cli.IsMe(jid)
}

// ValidateDownloadable checks that a WhatsApp media struct contains all fields
// required to download and decrypt it.
func ValidateDownloadable(m whatsmeow.DownloadableMessage) error {
	switch {
	case m == nil:
		return ErrMissingDirectPath
	case len(m.GetDirectPath()) == 0:
		return ErrMissingDirectPath
	case len(m.GetFileEncSHA256()) == 0:
		return ErrMissingFileEncSHA256
	case len(m.GetFileSHA256()) == 0:
		return ErrMissingFileSHA256
	case len(m.GetMediaKey()) == 0:
		return ErrMissingMediaKey
	default:
		return nil
	}
}

// GenerateJPEGThumbnail decodes any supported image (JPEG, PNG, GIF, WebP),
// crops extreme aspect ratios to 4:1, scales to at most 100px on the longest
// side, and always encodes a compact JPEG thumbnail for WhatsApp previews.
func GenerateJPEGThumbnail(imgBytes []byte) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("dimensi gambar tidak valid")
	}

	// Center-crop extreme panoramic images to max 4:1 aspect ratio.
	const maxRatio = 4.0
	cropRect := b
	if float64(w)/float64(h) > maxRatio {
		newW := int(math.Round(float64(h) * maxRatio))
		x0 := b.Min.X + (w-newW)/2
		cropRect = image.Rect(x0, b.Min.Y, x0+newW, b.Max.Y)
	} else if float64(h)/float64(w) > maxRatio {
		newH := int(math.Round(float64(w) * maxRatio))
		y0 := b.Min.Y + (h-newH)/2
		cropRect = image.Rect(b.Min.X, y0, b.Max.X, y0+newH)
	}

	cw, ch := cropRect.Dx(), cropRect.Dy()
	const maxDim = 100.0
	scale := 1.0
	if float64(max(cw, ch)) > maxDim {
		scale = maxDim / float64(max(cw, ch))
	}
	dstW := max(1, int(math.Round(float64(cw)*scale)))
	dstH := max(1, int(math.Round(float64(ch)*scale)))

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, cropRect, draw.Over, nil)

	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 65}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
