// Command updater runs the lightweight host-side Git + Docker Compose updater
// daemon over a Unix domain socket for Kano bot's owner-only .update command.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"kano/internal/updater"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "updater error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		repoDir              = flag.String("repo", envOr("UPDATER_REPO", "."), "Path repositori Git + docker-compose.yml")
		socketPath           = flag.String("socket", envOr("UPDATER_SOCKET", "/run/kano-updater/updater.sock"), "Path Unix domain socket")
		socketModeStr        = flag.String("socket-mode", "0666", "Izin file Unix socket dalam oktal (mis. 0666 atau 0660)")
		remote               = flag.String("remote", envOr("UPDATER_REMOTE", "origin"), "Nama remote Git")
		branch               = flag.String("branch", envOr("UPDATER_BRANCH", "main"), "Nama branch Git")
		token                = flag.String("token", strings.TrimSpace(os.Getenv("UPDATER_TOKEN")), "Bearer token autentikasi (wajib kecuali --allow-unauthenticated)")
		allowUnauthenticated = flag.Bool("allow-unauthenticated", false, "Izinkan berjalan tanpa UPDATER_TOKEN (tidak disarankan untuk socket 0666)")
		logLevelStr          = flag.String("log-level", envOr("LOG_LEVEL", "info"), "Level log: debug | info | warn | error")
	)
	flag.Parse()

	if strings.TrimSpace(*token) == "" && !*allowUnauthenticated {
		return errors.New("UPDATER_TOKEN wajib diatur (atau jalankan dengan --allow-unauthenticated)")
	}

	modeVal, err := strconv.ParseUint(strings.TrimSpace(*socketModeStr), 8, 32)
	if err != nil {
		return fmt.Errorf("--socket-mode tidak valid (%q): %w", *socketModeStr, err)
	}

	absRepo, err := filepath.Abs(strings.TrimSpace(*repoDir))
	if err != nil {
		return fmt.Errorf("resolusi path --repo: %w", err)
	}
	fi, err := os.Stat(absRepo)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("direktori --repo tidak ditemukan atau bukan direktori: %q", absRepo)
	}

	logLevel, err := parseLogLevel(*logLevelStr)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))

	u, err := updater.New(updater.Config{
		RepoDir: absRepo,
		Remote:  *remote,
		Branch:  *branch,
		Log:     log.With("component", "updater"),
	})
	if err != nil {
		return err
	}

	ln, err := updater.ListenUnix(*socketPath, os.FileMode(modeVal))
	if err != nil {
		return err
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(*socketPath)
	}()

	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	srv := updater.NewServer(u, updater.ServerOptions{
		Token:   *token,
		BaseCtx: baseCtx,
		Log:     log.With("component", "updater-http"),
	})

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("layanan kano-updater siap menerima permintaan",
			"socket", *socketPath,
			"socket_mode", fmt.Sprintf("%04o", modeVal),
			"repo", absRepo,
			"remote", *remote,
			"branch", *branch,
			"auth_enabled", strings.TrimSpace(*token) != "",
		)
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			return fmt.Errorf("http server gagal: %w", serveErr)
		}
		return nil
	case sig := <-sigCh:
		log.Info("menerima sinyal berhenti, mematikan kano-updater", "signal", sig.String())
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelShutdown()

	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warn("shutdown http server melebihi batas waktu", "err", err)
	}
	cancelBase()
	log.Info("kano-updater berhenti dengan bersih")
	return nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("LOG_LEVEL tidak valid: %q", raw)
	}
}
