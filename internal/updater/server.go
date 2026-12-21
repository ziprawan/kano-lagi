package updater

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultCheckTimeout = 45 * time.Second
	defaultApplyTimeout = 10 * time.Minute
)

// Server exposes Updater over HTTP (intended to listen on a local Unix socket).
type Server struct {
	updater      *Updater
	token        string
	baseCtx      context.Context
	checkTimeout time.Duration
	applyTimeout time.Duration
	log          *slog.Logger
}

// ServerOptions configures an HTTP Server around Updater.
type ServerOptions struct {
	Token        string
	BaseCtx      context.Context
	CheckTimeout time.Duration
	ApplyTimeout time.Duration
	Log          *slog.Logger
}

// NewServer constructs an updater HTTP server.
func NewServer(u *Updater, opts ServerOptions) *Server {
	baseCtx := opts.BaseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	checkTimeout := opts.CheckTimeout
	if checkTimeout <= 0 {
		checkTimeout = defaultCheckTimeout
	}
	applyTimeout := opts.ApplyTimeout
	if applyTimeout <= 0 {
		applyTimeout = defaultApplyTimeout
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		updater:      u,
		token:        strings.TrimSpace(opts.Token),
		baseCtx:      baseCtx,
		checkTimeout: checkTimeout,
		applyTimeout: applyTimeout,
		log:          log,
	}
}

// Handler returns the HTTP handler for /health, /check, and /apply.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /check", s.withAuth(s.handleCheck))
	mux.HandleFunc("POST /apply", s.withAuth(s.handleApply))
	return mux
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			got, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, ErrorResponse{
					Code:  ErrCodeUnauthorized,
					Error: "token tidak valid",
				})
				return
			}
		}
		next(w, r)
	}
}

func bearerToken(header string) (string, bool) {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	tok := strings.TrimSpace(header[len(prefix):])
	return tok, tok != ""
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{OK: true})
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.checkTimeout)
	defer cancel()

	resp, err := s.updater.Check(ctx)
	if err != nil {
		s.writeOpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleApply(w http.ResponseWriter, _ *http.Request) {
	// CRITICAL: derive the apply context from s.baseCtx, NEVER from r.Context().
	// When `docker compose up -d ... bot` stops the old bot container, the Unix
	// socket client disconnects and cancels r.Context(); deriving from s.baseCtx
	// ensures the restart command runs to completion and brings the new bot up.
	ctx, cancel := context.WithTimeout(s.baseCtx, s.applyTimeout)
	defer cancel()

	resp, err := s.updater.Apply(ctx)
	if err != nil {
		var opErr *OpError
		if errors.As(err, &opErr) {
			status := statusForOpCode(opErr.Code)
			writeJSON(w, status, ApplyResponse{
				OK:    false,
				Stage: opErr.Stage,
				Code:  opErr.Code,
				Error: opErr.Message,
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, ApplyResponse{
			OK:    false,
			Code:  ErrCodeInternal,
			Error: err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) writeOpError(w http.ResponseWriter, err error) {
	var opErr *OpError
	if errors.As(err, &opErr) {
		writeJSON(w, statusForOpCode(opErr.Code), ErrorResponse{
			Code:  opErr.Code,
			Stage: opErr.Stage,
			Error: opErr.Message,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, ErrorResponse{
		Code:  ErrCodeInternal,
		Error: err.Error(),
	})
}

func statusForOpCode(code string) int {
	switch code {
	case ErrCodeBusy, ErrCodeDirty, ErrCodeDiverged:
		return http.StatusConflict
	case ErrCodeUnauthorized:
		return http.StatusUnauthorized
	default:
		return http.StatusInternalServerError
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ListenUnix creates a Unix domain socket at socketPath with file permissions mode.
// Any stale socket at socketPath is removed first; non-socket paths are rejected.
func ListenUnix(socketPath string, mode os.FileMode) (net.Listener, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil, errors.New("path socket Unix kosong")
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, fmt.Errorf("buat direktori socket: %w", err)
	}
	if fi, err := os.Lstat(socketPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("path %q sudah ada dan bukan Unix socket", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("hapus socket lama %q: %w", socketPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("periksa path socket %q: %w", socketPath, err)
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen Unix socket %q: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, mode); err != nil {
		_ = ln.Close()
		_ = os.Remove(socketPath)
		return nil, fmt.Errorf("atur izin socket %q: %w", socketPath, err)
	}
	return ln, nil
}
