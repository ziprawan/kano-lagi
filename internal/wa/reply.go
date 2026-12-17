package wa

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// BuildReplyContextInfo creates a ContextInfo that quotes the incoming message.
func (c *Client) BuildReplyContextInfo(ctx context.Context, info types.MessageInfo, raw *waE2E.Message) *waE2E.ContextInfo {
	inner, _ := Unwrap(raw)
	sender := c.CanonicalUserJID(ctx, info.Sender)
	return &waE2E.ContextInfo{
		StanzaID:      proto.String(info.ID),
		Participant:   proto.String(sender.String()),
		QuotedMessage: inner,
	}
}

// SendText sends a plain text message to chat (with optional extra ContextInfo).
func (c *Client) SendText(ctx context.Context, chat types.JID, text string, ctxInfo *waE2E.ContextInfo) (whatsmeow.SendResponse, error) {
	if ctxInfo != nil {
		return c.SendMessage(ctx, chat, &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text:        proto.String(text),
				ContextInfo: ctxInfo,
			},
		})
	}
	return c.SendMessage(ctx, chat, &waE2E.Message{
		Conversation: proto.String(text),
	})
}

// QuoteReply sends a literal text reply quoting info/raw. Unlike the legacy
// helper, it never runs fmt.Sprintf on literal text so '%' characters stay intact.
func (c *Client) QuoteReply(ctx context.Context, info types.MessageInfo, raw *waE2E.Message, text string, extraCtx *waE2E.ContextInfo) (whatsmeow.SendResponse, error) {
	ci := c.BuildReplyContextInfo(ctx, info, raw)
	if extraCtx != nil {
		proto.Merge(ci, extraCtx)
	}
	return c.SendText(ctx, info.Chat, text, ci)
}

// QuoteReplyf formats text with fmt.Sprintf and sends it as a quoted reply.
func (c *Client) QuoteReplyf(ctx context.Context, info types.MessageInfo, raw *waE2E.Message, format string, args ...any) (whatsmeow.SendResponse, error) {
	return c.QuoteReply(ctx, info, raw, fmt.Sprintf(format, args...), nil)
}

// ReplySticker uploads a WebP sticker and sends it, properly setting IsAnimated.
func (c *Client) ReplySticker(ctx context.Context, info types.MessageInfo, raw *waE2E.Message, webpBytes []byte, isAnimated, quoted bool) (whatsmeow.SendResponse, error) {
	up, err := c.Upload(ctx, webpBytes, whatsmeow.MediaImage)
	if err != nil {
		return whatsmeow.SendResponse{}, fmt.Errorf("upload stiker: %w", err)
	}

	stk := &waE2E.StickerMessage{
		StickerSentTS: proto.Int64(time.Now().Unix()),
		Mimetype:      proto.String("image/webp"),
		URL:           proto.String(up.URL),
		DirectPath:    proto.String(up.DirectPath),
		MediaKey:      up.MediaKey,
		FileEncSHA256: up.FileEncSHA256,
		FileSHA256:    up.FileSHA256,
		FileLength:    proto.Uint64(up.FileLength),
		IsAnimated:    proto.Bool(isAnimated),
		IsLottie:      proto.Bool(false),
	}
	if quoted {
		stk.ContextInfo = c.BuildReplyContextInfo(ctx, info, raw)
	}
	return c.SendMessage(ctx, info.Chat, &waE2E.Message{StickerMessage: stk})
}

// ReplyImage uploads an image, generates a JPEG preview thumbnail, and sends it.
// If mimetype is empty, it is sniffed from imgBytes (defaulting to image/jpeg).
func (c *Client) ReplyImage(ctx context.Context, info types.MessageInfo, raw *waE2E.Message, imgBytes []byte, mimetype, caption string, quoted bool, extraCtx *waE2E.ContextInfo) (whatsmeow.SendResponse, error) {
	up, err := c.Upload(ctx, imgBytes, whatsmeow.MediaImage)
	if err != nil {
		return whatsmeow.SendResponse{}, fmt.Errorf("upload gambar: %w", err)
	}
	if mimetype == "" {
		mimetype = http.DetectContentType(imgBytes)
		if mimetype == "application/octet-stream" {
			mimetype = "image/jpeg"
		}
	}

	imgMsg := &waE2E.ImageMessage{
		Mimetype:          proto.String(mimetype),
		URL:               proto.String(up.URL),
		DirectPath:        proto.String(up.DirectPath),
		MediaKey:          up.MediaKey,
		FileEncSHA256:     up.FileEncSHA256,
		FileSHA256:        up.FileSHA256,
		FileLength:        proto.Uint64(up.FileLength),
		MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
	}
	if thumb, err := GenerateJPEGThumbnail(imgBytes); err == nil {
		imgMsg.JPEGThumbnail = thumb
	}
	if caption != "" {
		imgMsg.Caption = proto.String(caption)
	}
	if quoted {
		imgMsg.ContextInfo = c.BuildReplyContextInfo(ctx, info, raw)
		if extraCtx != nil {
			proto.Merge(imgMsg.ContextInfo, extraCtx)
		}
	} else if extraCtx != nil {
		imgMsg.ContextInfo = extraCtx
	}

	return c.SendMessage(ctx, info.Chat, &waE2E.Message{ImageMessage: imgMsg})
}

// React sends an emoji reaction (or removes it when emoji == "") on the target message.
func (c *Client) React(ctx context.Context, info types.MessageInfo, emoji string) (whatsmeow.SendResponse, error) {
	key := &waCommon.MessageKey{
		RemoteJID: proto.String(c.SendableChatJID(ctx, info.Chat).String()),
		FromMe:    proto.Bool(info.IsFromMe),
		ID:        proto.String(info.ID),
	}
	if info.Chat.Server == types.GroupServer {
		key.Participant = proto.String(c.CanonicalUserJID(ctx, info.Sender).String())
	}
	return c.SendMessage(ctx, info.Chat, &waE2E.Message{
		ReactionMessage: &waE2E.ReactionMessage{
			Key:               key,
			Text:              proto.String(emoji),
			SenderTimestampMS: proto.Int64(time.Now().UnixMilli()),
		},
	})
}
