// Package updater wires the hidden owner-only .update command and post-restart
// WhatsApp confirmation backed by the host kano-updater Unix-socket daemon.
package updater

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"

	"kano/internal/bot"
	"kano/internal/store"
	hostupdater "kano/internal/updater"
	"kano/internal/wa"
)

const (
	// PendingNoticeKey is the app_state key storing a post-restart confirmation payload.
	PendingNoticeKey = "updater.pending_notice"

	staleNoticeTTL      = 30 * time.Minute
	maxCommitsDisplayed = 8
)

type pendingNotice struct {
	ChatJID      string    `json:"chat_jid"`
	SourceBootID string    `json:"source_boot_id"`
	FromCommit   string    `json:"from_commit"`
	ToCommit     string    `json:"to_commit"`
	CommitCount  int       `json:"commit_count"`
	StartedAt    time.Time `json:"started_at"`
}

type stateStore interface {
	GetAppState(ctx context.Context, key string) (string, error)
	SetAppState(ctx context.Context, arg store.SetAppStateParams) error
	DeleteAppState(ctx context.Context, key string) error
}

type textSender interface {
	SendText(ctx context.Context, chat types.JID, text string, ctxInfo *waE2E.ContextInfo) (whatsmeow.SendResponse, error)
}

type updaterAPI interface {
	Check(ctx context.Context) (hostupdater.CheckResponse, error)
	Apply(ctx context.Context) (hostupdater.ApplyResponse, error)
}

// Feature owns the .update command and startup update-completion notifier.
type Feature struct {
	store           stateStore
	sender          textSender
	ownerJID        types.JID
	client          updaterAPI
	rootCtx         context.Context
	log             *slog.Logger
	bootID          string
	now             func() time.Time
	disconnectGrace time.Duration

	notifyMu    sync.Mutex
	startupDone bool
}

// New initializes the updater bot feature. socketPath may be empty when disabled.
func New(db *store.DB, waClient *wa.Client, ownerJID types.JID, socketPath, token string, rootCtx context.Context, log *slog.Logger) *Feature {
	if log == nil {
		log = slog.Default()
	}
	if rootCtx == nil {
		rootCtx = context.Background()
	}

	var st stateStore
	if db != nil && db.Queries != nil {
		st = db.Queries
	}
	var snd textSender
	if waClient != nil {
		snd = waClient
	}
	var cli updaterAPI
	if trimmed := strings.TrimSpace(socketPath); trimmed != "" {
		cli = hostupdater.NewClient(trimmed, token)
	}

	return &Feature{
		store:           st,
		sender:          snd,
		ownerJID:        ownerJID,
		client:          cli,
		rootCtx:         rootCtx,
		log:             log.With("component", "feature.updater"),
		bootID:          newBootID(),
		now:             time.Now,
		disconnectGrace: 2 * time.Second,
	}
}

// Register attaches the hidden owner-only .update command to r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "update",
		Category:    "Admin",
		Summary:     "Periksa pembaruan Git, bangun ulang Docker, dan mulai ulang bot",
		Usage:       "{prefix}update",
		Description: "Memeriksa commit terbaru dari branch remote. Jika tidak ada pembaruan, proses dihentikan. Jika ada pembaruan, menjalankan git pull, build ulang Docker, migrasi database, dan restart bot.",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessOwner,
		Hidden:      true,
		Run:         f.handleUpdate,
	})
}

func (f *Feature) handleUpdate(ctx context.Context, c *bot.Context) error {
	if len(c.Cmd.Args) > 0 {
		_, err := c.QuoteReplyf(ctx, "Gunakan `%supdate` tanpa argumen.", c.Cmd.Prefix)
		return err
	}
	if f.client == nil {
		_, err := c.QuoteReply(ctx, "Fitur pembaruan belum dikonfigurasi (`UPDATER_SOCKET` belum diatur).")
		return err
	}

	chk, err := f.client.Check(ctx)
	if err != nil {
		f.log.Warn("gagal memeriksa pembaruan ke host updater", "err", err)
		_, replyErr := c.QuoteReply(ctx, formatCheckError(err))
		return replyErr
	}

	if !chk.HasUpdate {
		_, err := c.QuoteReplyf(ctx, "Sudah versi terbaru (`%s`). Tidak ada pembaruan.", hostupdater.ShortSHA(chk.CurrentCommit))
		return err
	}

	chatJID := c.Info.Chat.ToNonAD()
	if f.store != nil {
		notice := pendingNotice{
			ChatJID:      chatJID.String(),
			SourceBootID: f.bootID,
			FromCommit:   chk.CurrentCommit,
			ToCommit:     chk.RemoteCommit,
			CommitCount:  chk.CommitCount,
			StartedAt:    f.now().UTC(),
		}
		if raw, err := json.Marshal(notice); err == nil {
			if err := f.store.SetAppState(ctx, store.SetAppStateParams{
				Key:   PendingNoticeKey,
				Value: string(raw),
			}); err != nil {
				f.log.Warn("gagal menyimpan penanda konfirmasi pembaruan ke app_state", "err", err)
			}
		}
	}

	if _, err := c.QuoteReply(ctx, formatUpdateStarting(chk)); err != nil {
		f.log.Warn("gagal mengirim balasan awal pembaruan", "err", err)
	}

	go f.runApply(chatJID, chk.CurrentCommit)
	return nil
}

func (f *Feature) runApply(chatJID types.JID, fromCommit string) {
	applyCtx, cancel := context.WithTimeout(f.rootCtx, 10*time.Minute)
	defer cancel()

	resp, err := f.client.Apply(applyCtx)

	// If this bot process is already shutting down (Docker SIGTERM during container
	// replacement), leave updater.pending_notice intact for the newly started bot.
	if f.rootCtx.Err() != nil {
		return
	}

	if err != nil {
		var remErr *hostupdater.RemoteError
		if !errors.As(err, &remErr) {
			// Guard against the tiny race where the Unix socket closes just before
			// SIGTERM cancels rootCtx during container replacement.
			if f.waitForShutdownGrace() {
				return
			}
			f.clearPendingNotice()
			f.notifyChat(chatJID, fmt.Sprintf(
				"Koneksi ke layanan updater terputus saat pembaruan berlangsung: %s\nBot tetap berjalan di commit `%s`.",
				err.Error(),
				hostupdater.ShortSHA(fromCommit),
			))
			return
		}

		f.clearPendingNotice()
		f.notifyChat(chatJID, formatApplyFailure(remErr.Stage, remErr.Code, remErr.Message, fromCommit))
		return
	}

	if !resp.OK {
		f.clearPendingNotice()
		f.notifyChat(chatJID, formatApplyFailure(resp.Stage, resp.Code, resp.Error, fromCommit))
		return
	}

	if !resp.Updated {
		f.clearPendingNotice()
		f.notifyChat(chatJID, fmt.Sprintf("Sudah versi terbaru (`%s`). Tidak ada pembaruan.", hostupdater.ShortSHA(resp.ToCommit)))
		return
	}

	// resp.OK && resp.Updated: restart succeeded; leave pending notice for the new container.
}

func (f *Feature) waitForShutdownGrace() bool {
	if f.disconnectGrace <= 0 {
		return f.rootCtx.Err() != nil
	}
	timer := time.NewTimer(f.disconnectGrace)
	defer timer.Stop()
	select {
	case <-f.rootCtx.Done():
		return true
	case <-timer.C:
		return f.rootCtx.Err() != nil
	}
}

func (f *Feature) clearPendingNotice() {
	if f.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.store.DeleteAppState(ctx, PendingNoticeKey); err != nil {
		f.log.Warn("gagal menghapus penanda pembaruan dari app_state", "err", err)
	}
}

func (f *Feature) notifyChat(chatJID types.JID, text string) {
	if f.sender == nil {
		return
	}
	target := chatJID
	if target.IsEmpty() {
		target = f.ownerJID
	}
	if target.IsEmpty() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := f.sender.SendText(ctx, target, text, nil); err != nil {
		f.log.Error("gagal mengirim notifikasi status pembaruan", "chat", target.String(), "err", err)
	}
}

// NotifyPendingUpdate checks app_state once after WhatsApp connects and sends
// a confirmation message if this bot process just booted from a .update restart.
func (f *Feature) NotifyPendingUpdate(ctx context.Context) error {
	f.notifyMu.Lock()
	defer f.notifyMu.Unlock()

	if f.startupDone || f.store == nil || f.sender == nil {
		return nil
	}

	raw, err := f.store.GetAppState(ctx, PendingNoticeKey)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			f.startupDone = true
			return nil
		}
		return fmt.Errorf("baca penanda pembaruan: %w", err)
	}

	var notice pendingNotice
	if err := json.Unmarshal([]byte(raw), &notice); err != nil {
		f.log.Warn("format penanda pembaruan rusak, menghapus", "err", err)
		_ = f.store.DeleteAppState(ctx, PendingNoticeKey)
		f.startupDone = true
		return nil
	}

	// Guard against a pre-restart reconnect consuming its own pending notice.
	if notice.SourceBootID == f.bootID {
		return nil
	}

	if notice.StartedAt.IsZero() || f.now().Sub(notice.StartedAt) > staleNoticeTTL {
		f.log.Warn("penanda pembaruan sudah kedaluwarsa, melewati pengiriman konfirmasi",
			"started_at", notice.StartedAt,
		)
		_ = f.store.DeleteAppState(ctx, PendingNoticeKey)
		f.startupDone = true
		return nil
	}

	target := f.resolveNoticeTarget(notice.ChatJID)
	if target.IsEmpty() {
		_ = f.store.DeleteAppState(ctx, PendingNoticeKey)
		f.startupDone = true
		return nil
	}

	msg := formatUpdateCompleted(notice, f.now().Sub(notice.StartedAt))
	if _, err := f.sender.SendText(ctx, target, msg, nil); err != nil {
		return fmt.Errorf("kirim konfirmasi pembaruan: %w", err)
	}

	f.startupDone = true
	if err := f.store.DeleteAppState(ctx, PendingNoticeKey); err != nil {
		f.log.Warn("konfirmasi pembaruan terkirim, namun gagal menghapus penanda dari app_state", "err", err)
	}
	return nil
}

func (f *Feature) resolveNoticeTarget(rawChatJID string) types.JID {
	if trimmed := strings.TrimSpace(rawChatJID); trimmed != "" {
		if parsed, err := types.ParseJID(trimmed); err == nil && !parsed.IsEmpty() {
			return parsed.ToNonAD()
		}
	}
	return f.ownerJID
}

func formatCheckError(err error) string {
	var remErr *hostupdater.RemoteError
	if errors.As(err, &remErr) {
		switch remErr.Code {
		case hostupdater.ErrCodeBusy:
			return "Proses pembaruan lain sedang berjalan. Tunggu hingga selesai."
		case hostupdater.ErrCodeDirty:
			return "Pembaruan dibatalkan: repositori di server memiliki perubahan lokal yang belum di-commit."
		case hostupdater.ErrCodeDiverged:
			return "Pembaruan dibatalkan: branch lokal bercabang dari remote (tidak bisa fast-forward)."
		case hostupdater.ErrCodeUnauthorized:
			return "Gagal autentikasi ke layanan updater. Periksa kecocokan `UPDATER_TOKEN` di `.env`."
		default:
			if remErr.Message != "" {
				return fmt.Sprintf("Gagal memeriksa pembaruan:\n```\n%s\n```", hostupdater.TrimOutput(remErr.Message, 800))
			}
		}
	}
	return "Gagal menghubungi layanan updater di host. Pastikan service systemd `kano-updater` sedang berjalan."
}

func formatUpdateStarting(chk hostupdater.CheckResponse) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Ditemukan %d commit baru (`%s` → `%s`):\n",
		chk.CommitCount,
		hostupdater.ShortSHA(chk.CurrentCommit),
		hostupdater.ShortSHA(chk.RemoteCommit),
	)
	limit := len(chk.Commits)
	if limit > maxCommitsDisplayed {
		limit = maxCommitsDisplayed
	}
	for i := range limit {
		fmt.Fprintf(&b, "• %s\n", chk.Commits[i])
	}
	if chk.CommitCount > limit {
		fmt.Fprintf(&b, "… dan %d commit lainnya\n", chk.CommitCount-limit)
	}
	b.WriteString("\nMenjalankan `git pull`, build ulang Docker, migrasi, dan restart bot...")
	return b.String()
}

func formatApplyFailure(stage, code, msg, fromCommit string) string {
	switch code {
	case hostupdater.ErrCodeBusy:
		return "Proses pembaruan lain sedang berjalan. Tunggu hingga selesai."
	case hostupdater.ErrCodeDirty:
		return "Pembaruan dibatalkan: repositori di server memiliki perubahan lokal yang belum di-commit."
	case hostupdater.ErrCodeDiverged:
		return "Pembaruan dibatalkan: branch lokal bercabang dari remote (tidak bisa fast-forward)."
	case hostupdater.ErrCodeUnauthorized:
		return "Gagal autentikasi ke layanan updater. Periksa kecocokan `UPDATER_TOKEN` di `.env`."
	}

	label := stage
	if label == "" {
		label = "tidak diketahui"
	}
	detail := hostupdater.TrimOutput(msg, 800)
	if detail == "" {
		detail = "tidak ada detail keluaran"
	}
	return fmt.Sprintf(
		"Pembaruan gagal pada tahap `%s`:\n```\n%s\n```\nBot tetap berjalan di commit `%s`.",
		label,
		detail,
		hostupdater.ShortSHA(fromCommit),
	)
}

func formatUpdateCompleted(n pendingNotice, elapsed time.Duration) string {
	return fmt.Sprintf(
		"Pembaruan selesai! Bot kembali aktif.\nCommit: `%s` → `%s` (%d commit)\nDurasi: %s",
		hostupdater.ShortSHA(n.FromCommit),
		hostupdater.ShortSHA(n.ToCommit),
		n.CommitCount,
		formatIndonesianDuration(elapsed),
	)
}

func formatIndonesianDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSec := int(d.Round(time.Second).Seconds())
	if totalSec < 60 {
		return fmt.Sprintf("%d detik", totalSec)
	}
	mins := totalSec / 60
	secs := totalSec % 60
	if secs == 0 {
		return fmt.Sprintf("%d menit", mins)
	}
	return fmt.Sprintf("%d menit %d detik", mins, secs)
}

func newBootID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("boot-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
