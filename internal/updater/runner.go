package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CmdRunner abstracts shell command execution for deterministic unit tests.
type CmdRunner interface {
	Run(ctx context.Context, dir string, extraEnv []string, name string, args ...string) (string, error)
}

// ExecRunner executes real host commands via os/exec.
type ExecRunner struct{}

// Run executes name with args inside dir, merging extraEnv with the current environment.
func (ExecRunner) Run(ctx context.Context, dir string, extraEnv []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// OpError carries a structured code and stage from an updater operation.
type OpError struct {
	Code    string
	Stage   string
	Message string
	Err     error
}

func (e *OpError) Error() string {
	if e.Stage != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, e.Stage, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *OpError) Unwrap() error { return e.Err }

// Config configures the host Git + Docker Compose Updater.
type Config struct {
	RepoDir   string
	Remote    string
	Branch    string
	DockerBin string
	GitBin    string
	Runner    CmdRunner
	Log       *slog.Logger
}

// Updater serializes update checks and deployments against a Git + Docker Compose repo.
type Updater struct {
	cfg Config
	mu  sync.Mutex
}

// New validates cfg and creates an Updater.
func New(cfg Config) (*Updater, error) {
	cfg.RepoDir = strings.TrimSpace(cfg.RepoDir)
	if cfg.RepoDir == "" {
		return nil, errors.New("repo directory wajib diisi")
	}
	cfg.Remote = strings.TrimSpace(cfg.Remote)
	if cfg.Remote == "" {
		cfg.Remote = "origin"
	}
	cfg.Branch = strings.TrimSpace(cfg.Branch)
	if cfg.Branch == "" {
		cfg.Branch = "main"
	}
	if err := validateGitRef("remote", cfg.Remote); err != nil {
		return nil, err
	}
	if err := validateGitRef("branch", cfg.Branch); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.DockerBin) == "" {
		cfg.DockerBin = "docker"
	}
	if strings.TrimSpace(cfg.GitBin) == "" {
		cfg.GitBin = "git"
	}
	if cfg.Runner == nil {
		cfg.Runner = ExecRunner{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Updater{cfg: cfg}, nil
}

func validateGitRef(label, val string) error {
	if val == "" || strings.HasPrefix(val, "-") || strings.Contains(val, "..") {
		return fmt.Errorf("%s git tidak valid: %q", label, val)
	}
	for _, r := range val {
		valid := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '/' || r == '-'
		if !valid {
			return fmt.Errorf("%s git mengandung karakter tidak valid: %q", label, val)
		}
	}
	return nil
}

func gitEnv() []string {
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=15")
	}
	return env
}

// Check fetches remote/branch and reports whether fast-forward updates exist.
func (u *Updater) Check(ctx context.Context) (CheckResponse, error) {
	if !u.mu.TryLock() {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeBusy,
			Message: "pembaruan lain sedang berjalan",
		}
	}
	defer u.mu.Unlock()

	return u.inspect(ctx)
}

// Apply checks for updates, pulls fast-forward, rebuilds migrate & bot, runs
// migrations, and recreates the bot container. Build and migrate failures roll
// back git to the previous commit so the running bot stays consistent.
func (u *Updater) Apply(ctx context.Context) (ApplyResponse, error) {
	if !u.mu.TryLock() {
		return ApplyResponse{}, &OpError{
			Code:    ErrCodeBusy,
			Message: "pembaruan lain sedang berjalan",
		}
	}
	defer u.mu.Unlock()

	chk, err := u.inspect(ctx)
	if err != nil {
		return ApplyResponse{}, err
	}
	if !chk.HasUpdate {
		return ApplyResponse{
			OK:         true,
			Updated:    false,
			FromCommit: chk.CurrentCommit,
			ToCommit:   chk.RemoteCommit,
		}, nil
	}

	u.cfg.Log.Info("memulai pembaruan",
		"from", ShortSHA(chk.CurrentCommit),
		"to", ShortSHA(chk.RemoteCommit),
		"commits", chk.CommitCount,
	)

	env := gitEnv()
	if out, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "pull", "--ff-only", u.cfg.Remote, u.cfg.Branch); err != nil {
		return ApplyResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "pull",
			Message: errMessage(out, err),
			Err:     err,
		}
	}

	u.cfg.Log.Info("membangun ulang image migrate dan bot")
	if out, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, nil, u.cfg.DockerBin, "compose", "build", "migrate", "bot"); err != nil {
		u.rollbackGit(chk.CurrentCommit)
		return ApplyResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "build",
			Message: errMessage(out, err),
			Err:     err,
		}
	}

	u.cfg.Log.Info("menjalankan migrasi database")
	if out, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, nil, u.cfg.DockerBin, "compose", "run", "--rm", "migrate", "up"); err != nil {
		u.rollbackGit(chk.CurrentCommit)
		return ApplyResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "migrate",
			Message: errMessage(out, err),
			Err:     err,
		}
	}

	u.cfg.Log.Info("memulai ulang container bot")
	if out, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, nil, u.cfg.DockerBin, "compose", "up", "-d", "--no-build", "--no-deps", "--force-recreate", "bot"); err != nil {
		return ApplyResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "restart",
			Message: errMessage(out, err),
			Err:     err,
		}
	}

	u.cfg.Log.Info("pembaruan selesai diterapkan",
		"from", ShortSHA(chk.CurrentCommit),
		"to", ShortSHA(chk.RemoteCommit),
	)
	return ApplyResponse{
		OK:         true,
		Updated:    true,
		FromCommit: chk.CurrentCommit,
		ToCommit:   chk.RemoteCommit,
	}, nil
}

func (u *Updater) inspect(ctx context.Context) (CheckResponse, error) {
	env := gitEnv()
	remoteRef := u.cfg.Remote + "/" + u.cfg.Branch

	if out, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "fetch", "--prune", u.cfg.Remote, u.cfg.Branch); err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "fetch",
			Message: errMessage(out, err),
			Err:     err,
		}
	}

	statusOut, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "status",
			Message: errMessage(statusOut, err),
			Err:     err,
		}
	}
	if strings.TrimSpace(statusOut) != "" {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeDirty,
			Stage:   "status",
			Message: "repositori memiliki perubahan lokal pada file terlacak",
		}
	}

	curOut, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "rev-parse", "HEAD")
	if err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "status",
			Message: errMessage(curOut, err),
			Err:     err,
		}
	}
	currentCommit := strings.TrimSpace(curOut)

	remOut, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "rev-parse", remoteRef)
	if err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "status",
			Message: errMessage(remOut, err),
			Err:     err,
		}
	}
	remoteCommit := strings.TrimSpace(remOut)

	resp := CheckResponse{
		Branch:        u.cfg.Branch,
		Remote:        u.cfg.Remote,
		CurrentCommit: currentCommit,
		RemoteCommit:  remoteCommit,
	}
	if currentCommit == remoteCommit {
		resp.HasUpdate = false
		return resp, nil
	}

	if _, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "merge-base", "--is-ancestor", "HEAD", remoteRef); err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeDiverged,
			Stage:   "status",
			Message: "branch lokal bercabang dari remote (tidak bisa fast-forward)",
			Err:     err,
		}
	}

	revRange := "HEAD.." + remoteRef
	countOut, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "rev-list", "--count", revRange)
	if err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "status",
			Message: errMessage(countOut, err),
			Err:     err,
		}
	}
	count, err := strconv.Atoi(strings.TrimSpace(countOut))
	if err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeInternal,
			Stage:   "status",
			Message: fmt.Sprintf("gagal membaca jumlah commit: %q", strings.TrimSpace(countOut)),
			Err:     err,
		}
	}

	logOut, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, env, u.cfg.GitBin, "log", "--format=%h %s", "-n", "10", revRange)
	if err != nil {
		return CheckResponse{}, &OpError{
			Code:    ErrCodeFailed,
			Stage:   "status",
			Message: errMessage(logOut, err),
			Err:     err,
		}
	}

	var commits []string
	for _, line := range strings.Split(logOut, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			commits = append(commits, line)
		}
	}

	resp.HasUpdate = true
	resp.CommitCount = count
	resp.Commits = commits
	return resp, nil
}

func (u *Updater) rollbackGit(oldCommit string) {
	if strings.TrimSpace(oldCommit) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out, err := u.cfg.Runner.Run(ctx, u.cfg.RepoDir, gitEnv(), u.cfg.GitBin, "reset", "--hard", oldCommit)
	if err != nil {
		u.cfg.Log.Error("gagal rollback git ke commit sebelumnya",
			"commit", ShortSHA(oldCommit),
			"err", err,
			"output", TrimOutput(out, 400),
		)
		return
	}
	u.cfg.Log.Warn("berhasil rollback git ke commit sebelumnya", "commit", ShortSHA(oldCommit))
}

func errMessage(out string, err error) string {
	trimmed := TrimOutput(out, 1200)
	if trimmed != "" {
		return trimmed
	}
	if err != nil {
		return err.Error()
	}
	return "perintah gagal tanpa keluaran"
}
