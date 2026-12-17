package wa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow/types/events"
)

// EventRouter dispatches whatsmeow events with bounded concurrency, per-chat
// FIFO ordering for Message and GroupInfo events, panic recovery, timeouts,
// and graceful shutdown.
type EventRouter struct {
	rootCtx    context.Context
	cli        *Client
	log        *slog.Logger
	dumpEvents bool

	sem     chan struct{}
	wg      sync.WaitGroup
	dumpSeq atomic.Uint64

	// Per-chat serialization ensures rapid messages or GroupInfo updates for the
	// same chat never race or apply out of order.
	chatMu     sync.Mutex
	chatQueues map[string]*chatQueue

	onMessage       func(context.Context, *events.Message) error
	onGroupInfo     func(context.Context, *events.GroupInfo) error
	onJoinedGroup   func(context.Context, *events.JoinedGroup) error
	onHistorySync   func(context.Context, *events.HistorySync) error
	onPushName      func(context.Context, *events.PushName) error
	onUndecryptable func(context.Context, *events.UndecryptableMessage) error
	onConnected     func(context.Context) error
	onLoggedOut     func(context.Context) error

	connectedCount atomic.Int64
}

type chatQueue struct {
	ch chan func()
}

// NewEventRouter creates a bounded dispatcher derived from rootCtx.
func NewEventRouter(rootCtx context.Context, cli *Client, log *slog.Logger, maxConcurrent int, dumpEvents bool) *EventRouter {
	if maxConcurrent <= 0 {
		maxConcurrent = 16
	}
	return &EventRouter{
		rootCtx:    rootCtx,
		cli:        cli,
		log:        log.With("component", "events"),
		dumpEvents: dumpEvents,
		sem:        make(chan struct{}, maxConcurrent),
		chatQueues: make(map[string]*chatQueue),
	}
}

func (r *EventRouter) OnMessage(fn func(context.Context, *events.Message) error) { r.onMessage = fn }
func (r *EventRouter) OnGroupInfo(fn func(context.Context, *events.GroupInfo) error) {
	r.onGroupInfo = fn
}
func (r *EventRouter) OnJoinedGroup(fn func(context.Context, *events.JoinedGroup) error) {
	r.onJoinedGroup = fn
}
func (r *EventRouter) OnHistorySync(fn func(context.Context, *events.HistorySync) error) {
	r.onHistorySync = fn
}
func (r *EventRouter) OnPushName(fn func(context.Context, *events.PushName) error) { r.onPushName = fn }
func (r *EventRouter) OnUndecryptable(fn func(context.Context, *events.UndecryptableMessage) error) {
	r.onUndecryptable = fn
}
func (r *EventRouter) OnConnected(fn func(context.Context) error) { r.onConnected = fn }
func (r *EventRouter) OnLoggedOut(fn func(context.Context) error) { r.onLoggedOut = fn }

// Handle is the callback registered with rawClient.AddEventHandler.
func (r *EventRouter) Handle(evt any) {
	if r.dumpEvents {
		r.goAsync("dump", 5*time.Second, func(_ context.Context) error {
			r.writeDump(evt)
			return nil
		})
	}

	switch ev := evt.(type) {
	case *events.Message:
		if r.onMessage == nil {
			return
		}
		chatKey := ev.Info.Chat.ToNonAD().String()
		r.enqueueChat(chatKey, "message", 90*time.Second, func(ctx context.Context) error {
			return r.onMessage(ctx, ev)
		})

	case *events.GroupInfo:
		if r.onGroupInfo == nil {
			return
		}
		chatKey := ev.JID.ToNonAD().String()
		r.enqueueChat(chatKey, "group_info", 30*time.Second, func(ctx context.Context) error {
			return r.onGroupInfo(ctx, ev)
		})

	case *events.JoinedGroup:
		if r.onJoinedGroup == nil {
			return
		}
		r.goAsync("joined_group", 30*time.Second, func(ctx context.Context) error {
			return r.onJoinedGroup(ctx, ev)
		})

	case *events.HistorySync:
		if r.onHistorySync == nil {
			return
		}
		r.goAsync("history_sync", 3*time.Minute, func(ctx context.Context) error {
			return r.onHistorySync(ctx, ev)
		})

	case *events.PushName:
		if r.onPushName == nil {
			return
		}
		r.goAsync("push_name", 15*time.Second, func(ctx context.Context) error {
			return r.onPushName(ctx, ev)
		})

	case *events.UndecryptableMessage:
		if r.onUndecryptable == nil {
			return
		}
		r.goAsync("undecryptable", 15*time.Second, func(ctx context.Context) error {
			return r.onUndecryptable(ctx, ev)
		})

	case *events.Connected:
		count := r.connectedCount.Add(1)
		r.log.Info("terhubung ke server WhatsApp", "count", count)
		r.goAsync("connected", 15*time.Second, func(ctx context.Context) error {
			r.cli.SendPresenceOnline(ctx)
			if r.onConnected != nil {
				return r.onConnected(ctx)
			}
			return nil
		})

	case *events.Disconnected:
		r.log.Warn("terputus dari server WhatsApp, menunggu rekoneksi")

	case *events.LoggedOut:
		r.log.Warn("sesi WhatsApp keluar (LoggedOut), memulai login ulang")
		r.goAsync("logged_out", 0, func(ctx context.Context) error {
			if r.onLoggedOut != nil {
				return r.onLoggedOut(ctx)
			}
			return r.cli.Login(ctx)
		})

	case *events.OfflineSyncCompleted:
		r.log.Info("sinkronisasi pesan offline selesai", "count", ev.Count)

	case *events.KeepAliveTimeout:
		r.log.Debug("keepalive timeout", "error_count", ev.ErrorCount)
	}
}

// Shutdown waits for all in-flight event handlers to finish (up to ctx deadline).
func (r *EventRouter) Shutdown(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		r.log.Warn("shutdown event router melebihi batas waktu")
	}
}

func (r *EventRouter) enqueueChat(chatKey, kind string, timeout time.Duration, fn func(context.Context) error) {
	r.chatMu.Lock()
	defer r.chatMu.Unlock()

	if r.rootCtx.Err() != nil {
		return
	}

	q, ok := r.chatQueues[chatKey]
	if !ok {
		q = &chatQueue{ch: make(chan func(), 64)}
		r.chatQueues[chatKey] = q
		go r.drainChatQueue(chatKey, q)
	}

	task := func() {
		defer r.wg.Done()
		r.runGuarded(kind, timeout, fn)
	}

	// Non-blocking send while holding chatMu prevents drainChatQueue from
	// evicting this queue between unlock and send (which would orphan task).
	r.wg.Add(1)
	select {
	case q.ch <- task:
	default:
		r.wg.Done()
		r.log.Warn("antrean chat penuh, melewatkan event", "chat", chatKey, "kind", kind)
	}
}

func (r *EventRouter) drainChatQueue(chatKey string, q *chatQueue) {
	idle := time.NewTimer(2 * time.Minute)
	defer idle.Stop()

	for {
		select {
		case task := <-q.ch:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			task()
			idle.Reset(2 * time.Minute)

		case <-idle.C:
			r.chatMu.Lock()
			if len(q.ch) == 0 {
				delete(r.chatQueues, chatKey)
				r.chatMu.Unlock()
				return
			}
			r.chatMu.Unlock()
			idle.Reset(2 * time.Minute)

		case <-r.rootCtx.Done():
			// Drain already queued tasks? They will return quickly once rootCtx is canceled.
			r.chatMu.Lock()
			delete(r.chatQueues, chatKey)
			r.chatMu.Unlock()
			for {
				select {
				case task := <-q.ch:
					task()
				default:
					return
				}
			}
		}
	}
}

func (r *EventRouter) goAsync(kind string, timeout time.Duration, fn func(context.Context) error) {
	if r.rootCtx.Err() != nil {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.runGuarded(kind, timeout, fn)
	}()
}

func (r *EventRouter) runGuarded(kind string, timeout time.Duration, fn func(context.Context) error) {
	// Acquire concurrency slot (respecting shutdown).
	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-r.rootCtx.Done():
		return
	}

	defer func() {
		if rec := recover(); rec != nil {
			r.log.Error("panic pada event handler", "kind", kind, "panic", rec, "stack", string(debug.Stack()))
		}
	}()

	ctx := r.rootCtx
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(r.rootCtx, timeout)
		defer cancel()
	}

	if err := fn(ctx); err != nil && !isContextCanceled(err) {
		r.log.Error("event handler gagal", "kind", kind, "err", err)
	}
}

func isContextCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

func (r *EventRouter) writeDump(evt any) {
	if err := os.MkdirAll("json", 0o755); err != nil {
		r.log.Warn("gagal membuat folder json", "err", err)
		return
	}
	data, err := json.MarshalIndent(evt, "", "  ")
	if err != nil {
		return
	}
	typeName := sanitizeFilename(fmt.Sprintf("%T", evt))
	seq := r.dumpSeq.Add(1)
	name := fmt.Sprintf("%d_%d_%s.json", time.Now().UnixMilli(), seq, typeName)
	if err := os.WriteFile(filepath.Join("json", name), data, 0o644); err != nil {
		r.log.Warn("gagal menulis dump event", "file", name, "err", err)
	}
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "event"
	}
	return b.String()
}
