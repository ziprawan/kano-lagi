// Package platform holds shared runtime infrastructure (configuration, logging,
// HTTP clients with SSRF protection, WIB clock helpers, and cron scheduling).
package platform

import (
	"crypto/aes"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
	"go.mau.fi/whatsmeow/types"
)

// Config holds all validated runtime settings loaded from the environment.
type Config struct {
	DatabaseURL         string
	OwnerJID            types.JID
	OwnerOnlyMode       bool
	Prefixes            []string
	LogLevel            slog.Level
	LogFormat           string // "text" or "json"
	DumpEvents          bool
	MarkRead            bool
	PddiktiKey          []byte
	PddiktiIV           []byte
	SixCookie           string
	SixSyncCron         string // "off" disables hourly sync
	EdunexToken         string
	EdunexSyncCron      string // "off" disables twice-monthly student sync
	UpdaterSocket       string
	UpdaterToken        string
	FFmpegPath          string
	FFprobePath         string
	DBMaxConns          int32
	MaxConcurrentEvents int
}

// LoadConfig loads optional .env values and validates required environment
// variables explicitly (with no init() side effects).
func LoadConfig() (*Config, error) {
	_ = godotenv.Load()

	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if databaseURL == "" {
		return nil, errors.New("DATABASE_URL belum diatur")
	}

	var ownerJID types.JID
	if raw := strings.TrimSpace(os.Getenv("OWNER_JID")); raw != "" {
		parsed, err := types.ParseJID(raw)
		if err != nil {
			return nil, fmt.Errorf("OWNER_JID tidak valid: %w", err)
		}
		ownerJID = parsed.ToNonAD()
	}

	prefixes := parsePrefixes(os.Getenv("PREFIXES"))
	logLevel, err := parseLogLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return nil, err
	}

	logFormat := strings.ToLower(strings.TrimSpace(os.Getenv("LOG_FORMAT")))
	if logFormat == "" {
		logFormat = "text"
	}
	if logFormat != "text" && logFormat != "json" {
		return nil, fmt.Errorf("LOG_FORMAT harus 'text' atau 'json', didapat %q", logFormat)
	}

	pddiktiKey, pddiktiIV, err := parsePddiktiSecrets(
		strings.TrimSpace(os.Getenv("PDDIKTI_KEY")),
		strings.TrimSpace(os.Getenv("PDDIKTI_IV")),
	)
	if err != nil {
		return nil, err
	}

	sixSyncCron := strings.TrimSpace(os.Getenv("SIX_SYNC_CRON"))
	if sixSyncCron == "" {
		sixSyncCron = "0 * * * *"
	}

	edunexSyncCron := strings.TrimSpace(os.Getenv("EDUNEX_SYNC_CRON"))
	if edunexSyncCron == "" {
		edunexSyncCron = "0 3 1,16 * *"
	}

	ffmpegPath := strings.TrimSpace(os.Getenv("FFMPEG_PATH"))
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	ffprobePath := strings.TrimSpace(os.Getenv("FFPROBE_PATH"))
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}

	dbMaxConns, err := parsePositiveInt("DB_MAX_CONNS", 15)
	if err != nil {
		return nil, err
	}
	maxEvents, err := parsePositiveInt("MAX_CONCURRENT_EVENTS", 16)
	if err != nil {
		return nil, err
	}

	return &Config{
		DatabaseURL:         databaseURL,
		OwnerJID:            ownerJID,
		OwnerOnlyMode:       parseBoolEnv("OWNER_ONLY", false),
		Prefixes:            prefixes,
		LogLevel:            logLevel,
		LogFormat:           logFormat,
		DumpEvents:          parseBoolEnv("DUMP_EVENTS", false),
		MarkRead:            parseBoolEnv("MARK_READ", true),
		PddiktiKey:          pddiktiKey,
		PddiktiIV:           pddiktiIV,
		SixCookie:           strings.TrimSpace(os.Getenv("SIX_COOKIE")),
		SixSyncCron:         sixSyncCron,
		EdunexToken:         strings.TrimSpace(os.Getenv("EDUNEX_TOKEN")),
		EdunexSyncCron:      edunexSyncCron,
		UpdaterSocket:       strings.TrimSpace(os.Getenv("UPDATER_SOCKET")),
		UpdaterToken:        strings.TrimSpace(os.Getenv("UPDATER_TOKEN")),
		FFmpegPath:          ffmpegPath,
		FFprobePath:         ffprobePath,
		DBMaxConns:          int32(dbMaxConns),
		MaxConcurrentEvents: maxEvents,
	}, nil
}

// NewLogger constructs a structured slog.Logger writing to stdout (Docker-friendly).
func NewLogger(cfg *Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

func parsePrefixes(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{"/", "!", "."}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{"/", "!", "."}
	}
	return out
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

func parseBoolEnv(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return v
}

func parsePositiveInt(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s harus berupa bilangan bulat positif, didapat %q", key, raw)
	}
	return n, nil
}

func parsePddiktiSecrets(rawKey, rawIV string) ([]byte, []byte, error) {
	if rawKey == "" && rawIV == "" {
		return nil, nil, nil
	}
	if rawKey == "" || rawIV == "" {
		return nil, nil, errors.New("PDDIKTI_KEY dan PDDIKTI_IV harus diatur bersamaan")
	}
	key, err := base64.StdEncoding.DecodeString(rawKey)
	if err != nil {
		return nil, nil, fmt.Errorf("PDDIKTI_KEY bukan base64 yang valid: %w", err)
	}
	if len(key) != 16 && len(key) != 24 && len(key) != 32 {
		return nil, nil, fmt.Errorf("panjang PDDIKTI_KEY harus 16/24/32 byte, didapat %d", len(key))
	}
	iv, err := base64.StdEncoding.DecodeString(rawIV)
	if err != nil {
		return nil, nil, fmt.Errorf("PDDIKTI_IV bukan base64 yang valid: %w", err)
	}
	if len(iv) != aes.BlockSize {
		return nil, nil, fmt.Errorf("panjang PDDIKTI_IV harus %d byte, didapat %d", aes.BlockSize, len(iv))
	}
	return key, iv, nil
}
