// Package wa provides a thin, context-aware wrapper around go.mau.fi/whatsmeow,
// centralizing JID normalization (PN <-> LID), ephemeral/view-once unwrapping,
// reply helpers, and bounded per-chat event dispatch.
package wa

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// Client wraps *whatsmeow.Client so every RPC carries a context.Context and
// QR re-login is serialized across LoggedOut events.
type Client struct {
	raw     *whatsmeow.Client
	log     *slog.Logger
	loginMu sync.Mutex
	logging atomic.Bool
}

// NewClient wraps an initialized whatsmeow client.
func NewClient(raw *whatsmeow.Client, log *slog.Logger) *Client {
	return &Client{
		raw: raw,
		log: log.With("component", "wa"),
	}
}

// Raw returns the underlying *whatsmeow.Client for low-level hooks (e.g. AddEventHandler).
func (c *Client) Raw() *whatsmeow.Client { return c.raw }

// Store returns the whatsmeow device store.
func (c *Client) Store() *store.Device {
	if c == nil || c.raw == nil {
		return nil
	}
	return c.raw.Store
}

// ConnectOrLogin connects an existing session, or prints a scannable terminal
// QR code when the device has not been paired yet.
func (c *Client) ConnectOrLogin(ctx context.Context) error {
	if c.raw == nil {
		return fmt.Errorf("whatsmeow client belum diinisialisasi")
	}
	if c.raw.Store.ID == nil {
		return c.Login(ctx)
	}
	if err := c.raw.Connect(); err != nil {
		return fmt.Errorf("connect whatsmeow: %w", err)
	}
	c.log.Info("terhubung dengan sesi WhatsApp yang tersimpan", "jid", c.raw.Store.ID.String())
	return nil
}

// Login starts a QR pairing flow; concurrent calls (e.g. duplicate LoggedOut
// events) are deduplicated so only one QR loop runs at a time.
func (c *Client) Login(ctx context.Context) error {
	if !c.logging.CompareAndSwap(false, true) {
		c.log.Warn("proses login QR sudah berjalan, melewati permintaan duplikat")
		return nil
	}
	defer c.logging.Store(false)

	c.loginMu.Lock()
	defer c.loginMu.Unlock()

	qrChan, err := c.raw.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("get QR channel: %w", err)
	}
	if err := c.raw.Connect(); err != nil {
		return fmt.Errorf("connect untuk login QR: %w", err)
	}

	for evt := range qrChan {
		switch evt.Event {
		case "code":
			c.log.Info("pindai QR code berikut di WhatsApp -> Perangkat Tertaut")
			qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
		default:
			c.log.Info("status login WhatsApp", "event", evt.Event)
		}
	}
	return nil
}

// Disconnect closes the WhatsApp websocket cleanly.
func (c *Client) Disconnect() {
	if c != nil && c.raw != nil {
		c.raw.Disconnect()
	}
}

// SendPresenceOnline marks the bot online only when PushName is populated,
// avoiding whatsmeow's "can't send presence without PushName set" warning.
func (c *Client) SendPresenceOnline(ctx context.Context) {
	if c.raw == nil || c.raw.Store == nil || c.raw.Store.PushName == "" {
		return
	}
	if err := c.raw.SendPresence(ctx, types.PresenceAvailable); err != nil {
		c.log.Warn("gagal mengatur status online", "err", err)
	}
}

// SendMessage resolves @lid DMs to a sendable chat JID before transmitting so
// multi-device clients display outgoing messages reliably.
func (c *Client) SendMessage(ctx context.Context, chat types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	target := c.SendableChatJID(ctx, chat)
	return c.raw.SendMessage(ctx, target, msg, extra...)
}

// EditMessage sends a WhatsApp message edit using the exact same sendable chat
// JID for both BuildEdit and SendMessage so group and DM edits stay consistent.
func (c *Client) EditMessage(ctx context.Context, chat types.JID, msgID types.MessageID, newMsg *waE2E.Message) (whatsmeow.SendResponse, error) {
	target := c.SendableChatJID(ctx, chat)
	editMsg := c.raw.BuildEdit(target, msgID, newMsg)
	return c.raw.SendMessage(ctx, target, editMsg)
}

func (c *Client) Download(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
	return c.raw.Download(ctx, msg)
}

func (c *Client) DownloadAndDecrypt(ctx context.Context, url string, mediaKey []byte, appInfo whatsmeow.MediaType, fileEncSHA256, fileSHA256 []byte) ([]byte, error) {
	return c.raw.DangerousInternals().DownloadAndDecrypt(ctx, url, mediaKey, appInfo, fileEncSHA256, fileSHA256)
}

func (c *Client) DownloadMediaWithPath(ctx context.Context, directPath string, encFileHash, fileHash, mediaKey []byte, appInfo whatsmeow.MediaType, mmsType string) ([]byte, error) {
	return c.raw.DownloadMediaWithPath(ctx, directPath, encFileHash, fileHash, mediaKey, appInfo, mmsType, false)
}

func (c *Client) Upload(ctx context.Context, content []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return c.raw.Upload(ctx, content, mediaType)
}

func (c *Client) UploadReader(ctx context.Context, r io.Reader, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return c.raw.UploadReader(ctx, r, nil, mediaType)
}

func (c *Client) GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
	return c.raw.GetGroupInfo(ctx, jid)
}

func (c *Client) MarkRead(ctx context.Context, ids []types.MessageID, chat, sender types.JID) error {
	return c.raw.MarkRead(ctx, ids, time.Now(), chat, sender)
}
