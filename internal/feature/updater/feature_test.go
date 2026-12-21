package updater

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"

	"kano/internal/store"
	hostupdater "kano/internal/updater"
)

type memStateStore struct {
	mu       sync.Mutex
	values   map[string]string
	getCalls int
}

func newMemStateStore() *memStateStore {
	return &memStateStore{values: make(map[string]string)}
}

func (m *memStateStore) GetAppState(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls++
	v, ok := m.values[key]
	if !ok {
		return "", pgx.ErrNoRows
	}
	return v, nil
}

func (m *memStateStore) SetAppState(_ context.Context, arg store.SetAppStateParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[arg.Key] = arg.Value
	return nil
}

func (m *memStateStore) DeleteAppState(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, key)
	return nil
}

func (m *memStateStore) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.values[key]
	return ok
}

type sentMsg struct {
	chat types.JID
	text string
}

type fakeSender struct {
	mu      sync.Mutex
	sent    []sentMsg
	nextErr error
}

func (s *fakeSender) SendText(_ context.Context, chat types.JID, text string, _ *waE2E.ContextInfo) (whatsmeow.SendResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextErr != nil {
		err := s.nextErr
		s.nextErr = nil
		return whatsmeow.SendResponse{}, err
	}
	s.sent = append(s.sent, sentMsg{chat: chat, text: text})
	return whatsmeow.SendResponse{}, nil
}

type fakeUpdaterAPI struct {
	checkFn func(ctx context.Context) (hostupdater.CheckResponse, error)
	applyFn func(ctx context.Context) (hostupdater.ApplyResponse, error)
}

func (a *fakeUpdaterAPI) Check(ctx context.Context) (hostupdater.CheckResponse, error) {
	return a.checkFn(ctx)
}

func (a *fakeUpdaterAPI) Apply(ctx context.Context) (hostupdater.ApplyResponse, error) {
	return a.applyFn(ctx)
}

func newTestFeature(st stateStore, snd textSender, api updaterAPI, rootCtx context.Context, bootID string, now time.Time) *Feature {
	return &Feature{
		store:           st,
		sender:          snd,
		ownerJID:        types.NewJID("628111111111", types.DefaultUserServer),
		client:          api,
		rootCtx:         rootCtx,
		log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		bootID:          bootID,
		now:             func() time.Time { return now },
		disconnectGrace: 80 * time.Millisecond,
	}
}

func TestNotifyPendingUpdateNoRows(t *testing.T) {
	st := newMemStateStore()
	snd := &fakeSender{}
	f := newTestFeature(st, snd, nil, context.Background(), "boot-new", time.Now())

	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("first NotifyPendingUpdate: %v", err)
	}
	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("second NotifyPendingUpdate: %v", err)
	}
	if st.getCalls != 1 {
		t.Fatalf("expected 1 DB read (cached after ErrNoRows), got %d", st.getCalls)
	}
	if len(snd.sent) != 0 {
		t.Fatalf("expected no messages sent, got %d", len(snd.sent))
	}
}

func TestNotifyPendingUpdateSkipsSameBootID(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	st := newMemStateStore()
	raw, _ := json.Marshal(pendingNotice{
		ChatJID:      "628111111111@s.whatsapp.net",
		SourceBootID: "boot-old",
		FromCommit:   "1111111aaaa",
		ToCommit:     "2222222bbbb",
		CommitCount:  2,
		StartedAt:    now.Add(-20 * time.Second),
	})
	_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: string(raw)})

	snd := &fakeSender{}
	f := newTestFeature(st, snd, nil, context.Background(), "boot-old", now)

	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("NotifyPendingUpdate: %v", err)
	}
	if len(snd.sent) != 0 {
		t.Fatalf("same-boot reconnect must not send confirmation")
	}
	if !st.has(PendingNoticeKey) {
		t.Fatalf("same-boot reconnect must not delete pending notice")
	}
}

func TestNotifyPendingUpdateSendsOnceAndDeletes(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	st := newMemStateStore()
	raw, _ := json.Marshal(pendingNotice{
		ChatJID:      "120363000000@g.us",
		SourceBootID: "boot-old",
		FromCommit:   "abc12349999",
		ToCommit:     "def56789999",
		CommitCount:  3,
		StartedAt:    now.Add(-72 * time.Second),
	})
	_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: string(raw)})

	snd := &fakeSender{}
	f := newTestFeature(st, snd, nil, context.Background(), "boot-new", now)

	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("NotifyPendingUpdate: %v", err)
	}
	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("duplicate NotifyPendingUpdate: %v", err)
	}

	if len(snd.sent) != 1 {
		t.Fatalf("expected 1 confirmation message, got %d", len(snd.sent))
	}
	if snd.sent[0].chat.String() != "120363000000@g.us" {
		t.Fatalf("unexpected chat JID: %s", snd.sent[0].chat.String())
	}
	for _, want := range []string{"Pembaruan selesai", "abc1234", "def5678", "3 commit", "1 menit 12 detik"} {
		if !strings.Contains(snd.sent[0].text, want) {
			t.Fatalf("expected confirmation %q to contain %q", snd.sent[0].text, want)
		}
	}
	if st.has(PendingNoticeKey) {
		t.Fatalf("expected pending notice to be deleted after send")
	}
}

func TestNotifyPendingUpdateRetriesAfterTransientSendFailure(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	st := newMemStateStore()
	raw, _ := json.Marshal(pendingNotice{
		ChatJID:      "628111111111@s.whatsapp.net",
		SourceBootID: "boot-old",
		FromCommit:   "1111111",
		ToCommit:     "2222222",
		CommitCount:  1,
		StartedAt:    now.Add(-15 * time.Second),
	})
	_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: string(raw)})

	snd := &fakeSender{nextErr: errors.New("temporary wa error")}
	f := newTestFeature(st, snd, nil, context.Background(), "boot-new", now)

	if err := f.NotifyPendingUpdate(context.Background()); err == nil {
		t.Fatalf("expected error on failed SendText")
	}
	if !st.has(PendingNoticeKey) {
		t.Fatalf("pending notice must remain after SendText failure")
	}

	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("retry NotifyPendingUpdate: %v", err)
	}
	if len(snd.sent) != 1 || st.has(PendingNoticeKey) {
		t.Fatalf("expected retry to deliver and delete pending notice")
	}
}

func TestNotifyPendingUpdateDropsStaleNotice(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	st := newMemStateStore()
	raw, _ := json.Marshal(pendingNotice{
		ChatJID:      "628111111111@s.whatsapp.net",
		SourceBootID: "boot-old",
		FromCommit:   "1111111",
		ToCommit:     "2222222",
		CommitCount:  1,
		StartedAt:    now.Add(-45 * time.Minute),
	})
	_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: string(raw)})

	snd := &fakeSender{}
	f := newTestFeature(st, snd, nil, context.Background(), "boot-new", now)

	if err := f.NotifyPendingUpdate(context.Background()); err != nil {
		t.Fatalf("NotifyPendingUpdate: %v", err)
	}
	if len(snd.sent) != 0 || st.has(PendingNoticeKey) {
		t.Fatalf("stale notice should be deleted without sending")
	}
}

func TestRunApplyFailureClearsStateAndNotifies(t *testing.T) {
	st := newMemStateStore()
	_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: "{}"})
	snd := &fakeSender{}
	api := &fakeUpdaterAPI{
		applyFn: func(_ context.Context) (hostupdater.ApplyResponse, error) {
			return hostupdater.ApplyResponse{}, &hostupdater.RemoteError{
				StatusCode: 500,
				Code:       hostupdater.ErrCodeFailed,
				Stage:      "build",
				Message:    "syntax error in main.go",
			}
		},
	}

	f := newTestFeature(st, snd, api, context.Background(), "boot-old", time.Now())
	chat := types.NewJID("628111111111", types.DefaultUserServer)
	f.runApply(chat, "abc12349999")

	if st.has(PendingNoticeKey) {
		t.Fatalf("expected pending notice cleared on build failure")
	}
	if len(snd.sent) != 1 {
		t.Fatalf("expected failure notification, got %d", len(snd.sent))
	}
	for _, want := range []string{"build", "syntax error in main.go", "abc1234"} {
		if !strings.Contains(snd.sent[0].text, want) {
			t.Fatalf("expected failure text %q to contain %q", snd.sent[0].text, want)
		}
	}
}

func TestRunApplyPreservesNoticeOnShutdown(t *testing.T) {
	t.Run("immediate rootCtx cancel", func(t *testing.T) {
		rootCtx, cancelRoot := context.WithCancel(context.Background())
		st := newMemStateStore()
		_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: "{}"})
		snd := &fakeSender{}
		api := &fakeUpdaterAPI{
			applyFn: func(_ context.Context) (hostupdater.ApplyResponse, error) {
				cancelRoot()
				return hostupdater.ApplyResponse{}, context.Canceled
			},
		}

		f := newTestFeature(st, snd, api, rootCtx, "boot-old", time.Now())
		f.runApply(types.NewJID("628111111111", types.DefaultUserServer), "abc1234")

		if !st.has(PendingNoticeKey) {
			t.Fatalf("pending notice must be preserved on shutdown")
		}
		if len(snd.sent) != 0 {
			t.Fatalf("must not send failure notice during expected restart shutdown")
		}
	})

	t.Run("EOF right before SIGTERM within grace period", func(t *testing.T) {
		rootCtx, cancelRoot := context.WithCancel(context.Background())
		st := newMemStateStore()
		_ = st.SetAppState(context.Background(), store.SetAppStateParams{Key: PendingNoticeKey, Value: "{}"})
		snd := &fakeSender{}
		api := &fakeUpdaterAPI{
			applyFn: func(_ context.Context) (hostupdater.ApplyResponse, error) {
				go func() {
					time.Sleep(20 * time.Millisecond)
					cancelRoot()
				}()
				return hostupdater.ApplyResponse{}, errors.New("unexpected EOF")
			},
		}

		f := newTestFeature(st, snd, api, rootCtx, "boot-old", time.Now())
		f.runApply(types.NewJID("628111111111", types.DefaultUserServer), "abc1234")

		if !st.has(PendingNoticeKey) {
			t.Fatalf("pending notice must be preserved when SIGTERM arrives within grace period")
		}
		if len(snd.sent) != 0 {
			t.Fatalf("must not send error when SIGTERM arrives within grace period")
		}
	})
}

func TestFormatIndonesianDuration(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{0, "0 detik"},
		{-5 * time.Second, "0 detik"},
		{38 * time.Second, "38 detik"},
		{60 * time.Second, "1 menit"},
		{72 * time.Second, "1 menit 12 detik"},
	}
	for _, tc := range cases {
		if got := formatIndonesianDuration(tc.in); got != tc.want {
			t.Errorf("formatIndonesianDuration(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
