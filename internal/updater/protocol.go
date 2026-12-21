// Package updater implements the host-side Git + Docker Compose self-updater
// daemon and its Unix-socket HTTP client/protocol using only the Go standard library.
package updater

import "strings"

// Stable machine-readable error codes returned over the updater Unix socket API.
const (
	ErrCodeBusy         = "busy"
	ErrCodeDirty        = "dirty"
	ErrCodeDiverged     = "diverged"
	ErrCodeUnauthorized = "unauthorized"
	ErrCodeFailed       = "failed"
	ErrCodeInternal     = "internal"
)

// HealthResponse is returned by GET /health.
type HealthResponse struct {
	OK bool `json:"ok"`
}

// CheckResponse is returned by POST /check.
type CheckResponse struct {
	HasUpdate     bool     `json:"has_update"`
	Branch        string   `json:"branch"`
	Remote        string   `json:"remote"`
	CurrentCommit string   `json:"current_commit"`
	RemoteCommit  string   `json:"remote_commit"`
	CommitCount   int      `json:"commit_count"`
	Commits       []string `json:"commits,omitempty"`
}

// ApplyResponse is returned by POST /apply.
type ApplyResponse struct {
	OK         bool   `json:"ok"`
	Updated    bool   `json:"updated"`
	FromCommit string `json:"from_commit,omitempty"`
	ToCommit   string `json:"to_commit,omitempty"`
	Stage      string `json:"stage,omitempty"`
	Error      string `json:"error,omitempty"`
	Code       string `json:"code,omitempty"`
}

// ErrorResponse is returned on non-2xx responses.
type ErrorResponse struct {
	Code  string `json:"code"`
	Stage string `json:"stage,omitempty"`
	Error string `json:"error"`
}

// ShortSHA returns up to the first 7 characters of a trimmed Git commit SHA.
func ShortSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) <= 7 {
		return s
	}
	return s[:7]
}

// TrimOutput trims outer whitespace and retains at most the trailing maxRunes
// UTF-8 runes, prefixing "...\n" when truncated so tail error details remain visible.
func TrimOutput(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return "...\n" + string(runes[len(runes)-maxRunes:])
}
