package updater

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedCall struct {
	name string
	args []string
}

type fakeRunner struct {
	mu    sync.Mutex
	calls []recordedCall
	fn    func(ctx context.Context, dir string, env []string, name string, args ...string) (string, error)
}

func (f *fakeRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{name: name, args: append([]string(nil), args...)})
	f.mu.Unlock()
	return f.fn(ctx, dir, env, name, args...)
}

func (f *fakeRunner) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, strings.TrimSpace(c.name+" "+strings.Join(c.args, " ")))
	}
	return out
}

func TestCheckNoUpdate(t *testing.T) {
	r := &fakeRunner{
		fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "git fetch --prune origin main":
				return "", nil
			case "git status --porcelain --untracked-files=no":
				return "", nil
			case "git rev-parse HEAD":
				return "aaaaaaa1111111\n", nil
			case "git rev-parse origin/main":
				return "aaaaaaa1111111\n", nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return "", nil
			}
		},
	}

	u, err := New(Config{RepoDir: "/repo", Runner: r})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	resp, err := u.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if resp.HasUpdate {
		t.Fatalf("expected HasUpdate=false, got true")
	}
	if resp.CurrentCommit != "aaaaaaa1111111" || resp.RemoteCommit != "aaaaaaa1111111" {
		t.Fatalf("unexpected commits: %+v", resp)
	}
	wantCmds := []string{
		"git fetch --prune origin main",
		"git status --porcelain --untracked-files=no",
		"git rev-parse HEAD",
		"git rev-parse origin/main",
	}
	if !reflect.DeepEqual(r.Commands(), wantCmds) {
		t.Fatalf("commands = %v, want %v", r.Commands(), wantCmds)
	}
}

func TestCheckHasUpdate(t *testing.T) {
	r := &fakeRunner{
		fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "git fetch --prune origin main":
				return "", nil
			case "git status --porcelain --untracked-files=no":
				return "", nil
			case "git rev-parse HEAD":
				return "1111111aaaaaaa\n", nil
			case "git rev-parse origin/main":
				return "2222222bbbbbbb\n", nil
			case "git merge-base --is-ancestor HEAD origin/main":
				return "", nil
			case "git rev-list --count HEAD..origin/main":
				return "2\n", nil
			case "git log --format=%h %s -n 10 HEAD..origin/main":
				return "2222222 feat: second\n3333333 fix: first\n", nil
			default:
				t.Fatalf("unexpected command: %s", cmd)
				return "", nil
			}
		},
	}

	u, err := New(Config{RepoDir: "/repo", Runner: r})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := u.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !resp.HasUpdate || resp.CommitCount != 2 || len(resp.Commits) != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Commits[0] != "2222222 feat: second" {
		t.Fatalf("unexpected first commit: %q", resp.Commits[0])
	}
}

func TestCheckDirtyAndDiverged(t *testing.T) {
	t.Run("dirty", func(t *testing.T) {
		r := &fakeRunner{
			fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
				cmd := name + " " + strings.Join(args, " ")
				switch cmd {
				case "git fetch --prune origin main":
					return "", nil
				case "git status --porcelain --untracked-files=no":
					return " M cmd/bot/main.go\n", nil
				default:
					t.Fatalf("unexpected command: %s", cmd)
					return "", nil
				}
			},
		}
		u, _ := New(Config{RepoDir: "/repo", Runner: r})
		_, err := u.Check(context.Background())
		var opErr *OpError
		if !errors.As(err, &opErr) || opErr.Code != ErrCodeDirty {
			t.Fatalf("expected ErrCodeDirty, got %v", err)
		}
	})

	t.Run("diverged", func(t *testing.T) {
		r := &fakeRunner{
			fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
				cmd := name + " " + strings.Join(args, " ")
				switch cmd {
				case "git fetch --prune origin main":
					return "", nil
				case "git status --porcelain --untracked-files=no":
					return "", nil
				case "git rev-parse HEAD":
					return "1111111\n", nil
				case "git rev-parse origin/main":
					return "2222222\n", nil
				case "git merge-base --is-ancestor HEAD origin/main":
					return "", errors.New("exit status 1")
				default:
					t.Fatalf("unexpected command: %s", cmd)
					return "", nil
				}
			},
		}
		u, _ := New(Config{RepoDir: "/repo", Runner: r})
		_, err := u.Check(context.Background())
		var opErr *OpError
		if !errors.As(err, &opErr) || opErr.Code != ErrCodeDiverged {
			t.Fatalf("expected ErrCodeDiverged, got %v", err)
		}
	})
}

func TestApplySkipsWhenUpToDate(t *testing.T) {
	r := &fakeRunner{
		fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "git fetch --prune origin main", "git status --porcelain --untracked-files=no":
				return "", nil
			case "git rev-parse HEAD", "git rev-parse origin/main":
				return "abcdef1234567\n", nil
			default:
				t.Fatalf("should not run command when up to date: %s", cmd)
				return "", nil
			}
		},
	}

	u, _ := New(Config{RepoDir: "/repo", Runner: r})
	resp, err := u.Apply(context.Background())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !resp.OK || resp.Updated {
		t.Fatalf("expected OK=true Updated=false, got %+v", resp)
	}
}

func TestApplyHappyPathOrder(t *testing.T) {
	r := &fakeRunner{
		fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "git rev-parse HEAD":
				return "oldsha1234567\n", nil
			case "git rev-parse origin/main":
				return "newsha7654321\n", nil
			case "git rev-list --count HEAD..origin/main":
				return "1\n", nil
			case "git log --format=%h %s -n 10 HEAD..origin/main":
				return "newsha7 feat: update\n", nil
			default:
				return "", nil
			}
		},
	}

	u, _ := New(Config{RepoDir: "/repo", Runner: r})
	resp, err := u.Apply(context.Background())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !resp.OK || !resp.Updated || resp.FromCommit != "oldsha1234567" || resp.ToCommit != "newsha7654321" {
		t.Fatalf("unexpected apply response: %+v", resp)
	}

	wantCmds := []string{
		"git fetch --prune origin main",
		"git status --porcelain --untracked-files=no",
		"git rev-parse HEAD",
		"git rev-parse origin/main",
		"git merge-base --is-ancestor HEAD origin/main",
		"git rev-list --count HEAD..origin/main",
		"git log --format=%h %s -n 10 HEAD..origin/main",
		"git pull --ff-only origin main",
		"docker compose build migrate bot",
		"docker compose run --rm migrate up",
		"docker compose up -d --no-build --no-deps --force-recreate bot",
	}
	if !reflect.DeepEqual(r.Commands(), wantCmds) {
		t.Fatalf("commands =\n%v\nwant:\n%v", r.Commands(), wantCmds)
	}
}

func TestApplyRollbackOnBuildAndMigrateFailure(t *testing.T) {
	cases := []struct {
		name      string
		failCmd   string
		wantStage string
	}{
		{
			name:      "build failure",
			failCmd:   "docker compose build migrate bot",
			wantStage: "build",
		},
		{
			name:      "migrate failure",
			failCmd:   "docker compose run --rm migrate up",
			wantStage: "migrate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRunner{
				fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
					cmd := name + " " + strings.Join(args, " ")
					if cmd == tc.failCmd {
						return "fatal boom error", errors.New("exit status 1")
					}
					switch cmd {
					case "git rev-parse HEAD":
						return "oldsha1234567\n", nil
					case "git rev-parse origin/main":
						return "newsha7654321\n", nil
					case "git rev-list --count HEAD..origin/main":
						return "1\n", nil
					case "git log --format=%h %s -n 10 HEAD..origin/main":
						return "newsha7 feat: broken\n", nil
					default:
						return "", nil
					}
				},
			}

			u, _ := New(Config{RepoDir: "/repo", Runner: r})
			_, err := u.Apply(context.Background())
			var opErr *OpError
			if !errors.As(err, &opErr) || opErr.Code != ErrCodeFailed || opErr.Stage != tc.wantStage {
				t.Fatalf("expected failed/%s, got %v", tc.wantStage, err)
			}

			cmds := r.Commands()
			if len(cmds) == 0 || cmds[len(cmds)-1] != "git reset --hard oldsha1234567" {
				t.Fatalf("expected rollback git reset --hard oldsha1234567, got %v", cmds)
			}
			for _, cmd := range cmds {
				if strings.Contains(cmd, "compose up -d") {
					t.Fatalf("bot must not restart after %s failure: %v", tc.wantStage, cmds)
				}
			}
		})
	}
}

func TestBusyReturnsConflict(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	r := &fakeRunner{
		fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			if cmd == "git fetch --prune origin main" {
				close(started)
				<-release
			}
			switch cmd {
			case "git rev-parse HEAD", "git rev-parse origin/main":
				return "aaaaaaa\n", nil
			default:
				return "", nil
			}
		},
	}

	u, _ := New(Config{RepoDir: "/repo", Runner: r})
	srv := NewServer(u, ServerOptions{Token: "secret"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	done := make(chan error, 1)
	go func() {
		_, err := u.Check(context.Background())
		done <- err
	}()
	<-started

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/check", nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("second /check: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", resp.StatusCode)
	}
	var body ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Code != ErrCodeBusy {
		t.Fatalf("expected code=%q, got %q", ErrCodeBusy, body.Code)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first check failed: %v", err)
	}
}

func TestServerAuthAndBaseCtxIsolation(t *testing.T) {
	applyStarted := make(chan struct{})
	applyDone := make(chan error, 1)

	r := &fakeRunner{
		fn: func(ctx context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "git rev-parse HEAD":
				return "oldsha1\n", nil
			case "git rev-parse origin/main":
				return "newsha2\n", nil
			case "git rev-list --count HEAD..origin/main":
				return "1\n", nil
			case "git log --format=%h %s -n 10 HEAD..origin/main":
				return "newsha2 feat: x\n", nil
			case "docker compose up -d --no-build --no-deps --force-recreate bot":
				close(applyStarted)
				// Wait long enough for client to have canceled its HTTP request.
				select {
				case <-time.After(120 * time.Millisecond):
					applyDone <- ctx.Err()
					return "", nil
				case <-ctx.Done():
					applyDone <- ctx.Err()
					return "", ctx.Err()
				}
			default:
				return "", nil
			}
		},
	}

	u, _ := New(Config{RepoDir: "/repo", Runner: r})
	srv := NewServer(u, ServerOptions{Token: "topsecret", BaseCtx: context.Background()})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Missing token -> 401.
	resp, err := http.Post(ts.URL+"/check", "", nil)
	if err != nil {
		t.Fatalf("post without token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Wrong token -> 401.
	reqBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/check", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("post wrong token: %v", err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", respBad.StatusCode)
	}

	// 3. Valid token on /apply; cancel client context mid-restart and verify server keeps running.
	clientCtx, cancelClient := context.WithCancel(context.Background())
	reqApply, _ := http.NewRequestWithContext(clientCtx, http.MethodPost, ts.URL+"/apply", nil)
	reqApply.Header.Set("Authorization", "Bearer topsecret")

	go func() {
		r, err := http.DefaultClient.Do(reqApply)
		if err == nil {
			r.Body.Close()
		}
	}()

	<-applyStarted
	cancelClient()

	select {
	case err := <-applyDone:
		if err != nil {
			t.Fatalf("Apply context was canceled when HTTP client disconnected: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Apply to finish after client disconnect")
	}
}

func TestUnixSocketRoundTrip(t *testing.T) {
	// Use a short temp directory to stay well within Windows AF_UNIX 108-byte limit.
	dir, err := os.MkdirTemp("", "ku-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "u.sock")

	r := &fakeRunner{
		fn: func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			switch cmd {
			case "git rev-parse HEAD", "git rev-parse origin/main":
				return "deadbeef1234\n", nil
			default:
				return "", nil
			}
		},
	}

	u, err := New(Config{RepoDir: "/repo", Runner: r})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := ListenUnix(sockPath, 0o660)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	httpSrv := &http.Server{Handler: NewServer(u, ServerOptions{Token: "tok123"}).Handler()}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	client := NewClient(sockPath, "tok123")
	chk, err := client.Check(context.Background())
	if err != nil {
		t.Fatalf("Client.Check: %v", err)
	}
	if chk.HasUpdate || chk.CurrentCommit != "deadbeef1234" {
		t.Fatalf("unexpected unix check response: %+v", chk)
	}

	badClient := NewClient(sockPath, "wrong")
	_, err = badClient.Check(context.Background())
	var remErr *RemoteError
	if !errors.As(err, &remErr) || remErr.StatusCode != http.StatusUnauthorized || remErr.Code != ErrCodeUnauthorized {
		t.Fatalf("expected 401 RemoteError, got %v", err)
	}
}
