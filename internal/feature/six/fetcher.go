// Package six implements ITB SIX schedule scraping, pure in-memory diffing,
// transactional sync with mass-removal protection, follower alerts, class
// reminder scheduling, and the .six / .resolve-subject commands.
package six

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/jackc/pgx/v5"

	"kano/internal/platform"
	"kano/internal/store"
)

const (
	sixBaseURL      = "https://six.itb.ac.id"
	stateKeyCookie  = "six_cookie"
	maxSixPageBytes = 10 << 20 // 10 MiB HTML cap
	maxFetchRetries = 5
)

var (
	ErrNoCookie          = errors.New("cookie SIX belum diatur")
	ErrInvalidCredential = errors.New("cookie SIX tidak valid atau kedaluwarsa")
)

// Fetcher is an authenticated HTTP client for six.itb.ac.id that stores and
// rotates the `khongguan` session cookie in PostgreSQL app_state.
type Fetcher struct {
	http *http.Client
	db   *store.DB
	log  *slog.Logger

	mu         sync.Mutex
	cookie     string
	appContext string
}

func NewFetcher(db *store.DB, log *slog.Logger) *Fetcher {
	return &Fetcher{
		http: platform.NewHTTPClient(30 * time.Second),
		db:   db,
		log:  log.With("component", "six.fetcher"),
	}
}

// SeedCookieIfEmpty stores envCookie in app_state only when no cookie exists yet.
func (f *Fetcher) SeedCookieIfEmpty(ctx context.Context, envCookie string) error {
	envCookie = strings.TrimSpace(envCookie)
	if envCookie == "" {
		return nil
	}
	_, err := f.db.Queries.GetAppState(ctx, stateKeyCookie)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return f.SetCookie(ctx, envCookie)
}

// SetCookie trims and persists a new khongguan cookie into app_state.
func (f *Fetcher) SetCookie(ctx context.Context, raw string) error {
	val := strings.TrimSpace(raw)
	if val == "" {
		return errors.New("nilai cookie kosong")
	}
	if err := f.db.Queries.SetAppState(ctx, store.SetAppStateParams{
		Key:   stateKeyCookie,
		Value: val,
	}); err != nil {
		return err
	}
	f.mu.Lock()
	f.cookie = val
	f.appContext = ""
	f.mu.Unlock()
	return nil
}

// HasCookie reports whether a non-empty SIX cookie is currently configured.
func (f *Fetcher) HasCookie(ctx context.Context) bool {
	c, err := f.loadCookie(ctx)
	return err == nil && c != ""
}

func (f *Fetcher) loadCookie(ctx context.Context) (string, error) {
	f.mu.Lock()
	cached := f.cookie
	f.mu.Unlock()
	if cached != "" {
		return cached, nil
	}

	val, err := f.db.Queries.GetAppState(ctx, stateKeyCookie)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoCookie
	}
	if err != nil {
		return "", err
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return "", ErrNoCookie
	}
	f.mu.Lock()
	f.cookie = val
	f.mu.Unlock()
	return val, nil
}

// BuildAppPath builds /app/<appContext>/<paths...>, initializing appContext on demand.
func (f *Fetcher) BuildAppPath(ctx context.Context, paths []string) ([]string, error) {
	appCtx, err := f.ensureAppContext(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(paths)+2)
	out = append(out, "app", appCtx)
	out = append(out, paths...)
	return out, nil
}

// BuildAppPathWithSems builds /app/<appContext>+<sems>/<paths...>.
func (f *Fetcher) BuildAppPathWithSems(ctx context.Context, paths []string, sems string) ([]string, error) {
	appCtx, err := f.ensureAppContext(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(paths)+2)
	out = append(out, "app", fmt.Sprintf("%s+%s", appCtx, sems))
	out = append(out, paths...)
	return out, nil
}

func (f *Fetcher) ensureAppContext(ctx context.Context) (string, error) {
	f.mu.Lock()
	appCtx := f.appContext
	f.mu.Unlock()
	if appCtx != "" {
		return appCtx, nil
	}
	if _, _, err := f.GetPage(ctx, nil, nil); err != nil {
		return "", err
	}
	f.mu.Lock()
	appCtx = f.appContext
	f.mu.Unlock()
	if appCtx == "" {
		return "", ErrInvalidCredential
	}
	return appCtx, nil
}

// GetPage fetches a SIX HTML page with context-aware retry/backoff on HTTP 429
// and transient 5xx responses, persisting rotated khongguan cookies automatically.
func (f *Fetcher) GetPage(ctx context.Context, paths []string, queries map[string][]string) (*url.URL, *goquery.Selection, error) {
	cookie, err := f.loadCookie(ctx)
	if err != nil {
		return nil, nil, err
	}

	targetURL := buildSixURL(paths, queries).String()
	backoff := 2 * time.Second

	for attempt := 1; attempt <= maxFetchRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, nil, err
		}
		req.AddCookie(&http.Cookie{Name: "khongguan", Value: cookie})
		req.Header.Set("User-Agent", platform.UserAgent)

		resp, err := f.http.Do(req)
		if err != nil {
			return nil, nil, err
		}

		// Persist rotated session cookie even before inspecting status.
		for _, ck := range resp.Cookies() {
			if ck.Name == "khongguan" && strings.TrimSpace(ck.Value) != "" {
				f.log.Info("server SIX mengirim cookie rotasi baru, menyimpan ke app_state")
				cookie = strings.TrimSpace(ck.Value)
				if serr := f.db.Queries.SetAppState(ctx, store.SetAppStateParams{
					Key:   stateKeyCookie,
					Value: cookie,
				}); serr != nil {
					f.log.Warn("gagal menyimpan cookie SIX baru", "err", serr)
				}
				f.mu.Lock()
				f.cookie = cookie
				f.mu.Unlock()
			}
		}

		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 504) {
			wait := retryDelay(resp.Header.Get("Retry-After"), backoff)
			_ = resp.Body.Close()
			if attempt == maxFetchRetries {
				return nil, nil, fmt.Errorf("SIX mengembalikan status %s setelah %d percobaan", resp.Status, maxFetchRetries)
			}
			f.log.Warn("SIX rate-limit/5xx, mencoba ulang", "status", resp.StatusCode, "wait", wait, "attempt", attempt)
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(wait):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		body, rerr := platform.ReadLimited(resp.Body, maxSixPageBytes)
		loc := resp.Request.URL
		status := resp.Status
		statusCode := resp.StatusCode
		_ = resp.Body.Close()

		if rerr != nil {
			return loc, nil, rerr
		}
		if statusCode >= 300 {
			return loc, nil, fmt.Errorf("SIX mengembalikan status HTTP %s", status)
		}

		doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
		if err != nil {
			return loc, nil, err
		}

		newCtx := extractAppContext(doc)
		f.mu.Lock()
		f.appContext = newCtx
		f.mu.Unlock()
		if newCtx == "" {
			return loc, nil, ErrInvalidCredential
		}
		return loc, doc.Selection, nil
	}

	return nil, nil, fmt.Errorf("permintaan ke SIX gagal setelah %d percobaan", maxFetchRetries)
}

func extractAppContext(doc *goquery.Document) string {
	homeHref, ok := doc.Find(`[title="Home"]`).Attr("href")
	if !ok {
		return ""
	}
	u, err := url.Parse(sixBaseURL + homeHref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("context"))
}

func buildSixURL(paths []string, queries map[string][]string) *url.URL {
	u, _ := url.Parse(sixBaseURL)
	if len(paths) > 0 {
		u = u.JoinPath(paths...)
	}
	if len(queries) > 0 {
		q := u.Query()
		for k, vals := range queries {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u
}

func retryDelay(header string, fallback time.Duration) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return min(time.Duration(secs)*time.Second, 60*time.Second)
	}
	return fallback
}
