package wordle

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"kano/internal/platform"
	"kano/internal/store"
)

const (
	// DefaultWordFinderURL is the public search endpoint used to fetch 5-letter English word lists.
	DefaultWordFinderURL = "https://fly.wordfinderapi.com/api/search"
	// DefaultSeedPageDelay is the polite pause between live API pagination requests.
	DefaultSeedPageDelay = 200 * time.Millisecond

	wordFinderPageSize   = 500
	wordFinderMaxPages   = 500
	wordFinderMaxBytes   = 8 << 20 // 8 MiB per page cap
	wordFinderMaxRetries = 5
	wordleSeedBatchSize  = 500
)

type wordleSeedStore interface {
	BulkUpsertWordleWords(ctx context.Context, arg store.BulkUpsertWordleWordsParams) (int64, error)
	CountWordleWords(ctx context.Context, lang string) (store.CountWordleWordsRow, error)
}

// SeedOptions configures Wordle dictionary seeding via live WordFinderAPI or local files.
type SeedOptions struct {
	BaseURL     string        // Defaults to DefaultWordFinderURL.
	Dictionary  string        // Optional WordFinder dictionary for pass 1 (empty = default otcwl).
	TargetsOnly bool          // When fetching live, skip pass 1 and only fetch dictionary=wordle.
	WordsFile   string        // Optional local .txt, .json, or directory of .json files (is_target=false).
	TargetsFile string        // Optional local .txt, .json, or directory of .json files (is_target=true).
	PageDelay   time.Duration // Delay between live pages; 0 disables delay.
	DryRun      bool          // Fetch/parse/deduplicate without writing to PostgreSQL.
	HTTPClient  *http.Client  // Optional HTTP client override (used in tests).
}

// SeedReport summarizes the outcome of a Wordle seeding run.
type SeedReport struct {
	FetchedAll     int
	FetchedTargets int
	UniqueWords    int
	TargetWords    int
	SkippedInvalid int
	RowsChanged    int64
	TotalInDB      int64
	TargetsInDB    int64
}

type wordFinderResponse struct {
	WordPages []struct {
		WordList []struct {
			Word   string `json:"word"`
			Points int32  `json:"points"`
		} `json:"word_list"`
		Length      int `json:"length"`
		NumWords    int `json:"num_words"`
		NumPages    int `json:"num_pages"`
		CurrentPage int `json:"current_page"`
	} `json:"word_pages"`
}

// Seed fetches or loads 5-letter English Wordle words, normalizes and deduplicates them,
// and bulk-upserts them into wordle_words. When opts.DryRun is true, db may be nil.
func Seed(ctx context.Context, db *store.DB, opts SeedOptions, log *slog.Logger) (SeedReport, error) {
	var st wordleSeedStore
	if !opts.DryRun {
		if db == nil || db.Queries == nil {
			return SeedReport{}, errors.New("koneksi database belum diinisialisasi")
		}
		st = db.Queries
	}
	return seedWithStore(ctx, st, opts, log)
}

func seedWithStore(ctx context.Context, st wordleSeedStore, opts SeedOptions, log *slog.Logger) (SeedReport, error) {
	if log == nil {
		log = slog.Default()
	}
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultWordFinderURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = platform.NewHTTPClient(30 * time.Second)
	}

	var report SeedReport
	merged := make(map[string]bool)

	addRawWords := func(raw []string, isTarget bool) int {
		added := 0
		for _, r := range raw {
			w, ok := normalizeWordleWord(r)
			if !ok {
				report.SkippedInvalid++
				continue
			}
			merged[w] = merged[w] || isTarget
			added++
		}
		return added
	}

	offline := strings.TrimSpace(opts.WordsFile) != "" || strings.TrimSpace(opts.TargetsFile) != ""
	if offline {
		if p := strings.TrimSpace(opts.WordsFile); p != "" {
			words, err := loadWordsFromPath(p)
			if err != nil {
				return report, fmt.Errorf("muat words-file %q: %w", p, err)
			}
			report.FetchedAll += addRawWords(words, false)
		}
		if p := strings.TrimSpace(opts.TargetsFile); p != "" {
			words, err := loadWordsFromPath(p)
			if err != nil {
				return report, fmt.Errorf("muat targets-file %q: %w", p, err)
			}
			report.FetchedTargets += addRawWords(words, true)
		}
	} else {
		if !opts.TargetsOnly {
			words, err := fetchWordFinderAll(ctx, httpClient, opts.BaseURL, strings.TrimSpace(opts.Dictionary), opts.PageDelay, log)
			if err != nil {
				return report, fmt.Errorf("ambil daftar kata umum: %w", err)
			}
			report.FetchedAll += addRawWords(words, false)
		}
		targets, err := fetchWordFinderAll(ctx, httpClient, opts.BaseURL, "wordle", opts.PageDelay, log)
		if err != nil {
			return report, fmt.Errorf("ambil daftar kata target wordle: %w", err)
		}
		report.FetchedTargets += addRawWords(targets, true)
	}

	sortedWords := make([]string, 0, len(merged))
	for w, isTarget := range merged {
		sortedWords = append(sortedWords, w)
		if isTarget {
			report.TargetWords++
		}
	}
	sort.Strings(sortedWords)
	report.UniqueWords = len(sortedWords)

	if opts.DryRun || len(sortedWords) == 0 {
		if !opts.DryRun && st != nil {
			counts, err := st.CountWordleWords(ctx, wordleLang)
			if err != nil {
				return report, fmt.Errorf("hitung total kata wordle: %w", err)
			}
			report.TotalInDB = counts.Total
			report.TargetsInDB = counts.Targets
		}
		return report, nil
	}

	for start := 0; start < len(sortedWords); start += wordleSeedBatchSize {
		end := min(start+wordleSeedBatchSize, len(sortedWords))
		chunk := sortedWords[start:end]

		points := make([]int32, len(chunk))
		isTargets := make([]bool, len(chunk))
		for i, w := range chunk {
			points[i] = CalculateWordPoints(w)
			isTargets[i] = merged[w]
		}

		changed, err := st.BulkUpsertWordleWords(ctx, store.BulkUpsertWordleWordsParams{
			Words:     chunk,
			Points:    points,
			Lang:      wordleLang,
			IsTargets: isTargets,
		})
		if err != nil {
			return report, fmt.Errorf("simpan batch kata wordle [%d:%d]: %w", start, end, err)
		}
		report.RowsChanged += changed
	}

	counts, err := st.CountWordleWords(ctx, wordleLang)
	if err != nil {
		return report, fmt.Errorf("hitung total kata wordle: %w", err)
	}
	report.TotalInDB = counts.Total
	report.TargetsInDB = counts.Targets

	return report, nil
}

func fetchWordFinderAll(
	ctx context.Context,
	httpClient *http.Client,
	baseURL, dictionary string,
	pageDelay time.Duration,
	log *slog.Logger,
) ([]string, error) {
	var all []string

	for page := 1; page <= wordFinderMaxPages; page++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		respData, err := fetchWordFinderPage(ctx, httpClient, baseURL, dictionary, page, log)
		if err != nil {
			return nil, fmt.Errorf("halaman %d: %w", page, err)
		}
		if len(respData.WordPages) == 0 {
			break
		}

		maxPages := 0
		pageWords := 0
		for _, wp := range respData.WordPages {
			if wp.Length != 0 && wp.Length != wordleWordLen {
				continue
			}
			if wp.NumPages > maxPages {
				maxPages = wp.NumPages
			}
			for _, item := range wp.WordList {
				all = append(all, item.Word)
				pageWords++
			}
		}

		if pageWords == 0 || (maxPages > 0 && page >= maxPages) {
			break
		}
		if pageDelay > 0 {
			if err := sleepContext(ctx, pageDelay); err != nil {
				return nil, err
			}
		}
	}

	return all, nil
}

func fetchWordFinderPage(
	ctx context.Context,
	httpClient *http.Client,
	baseURL, dictionary string,
	page int,
	log *slog.Logger,
) (wordFinderResponse, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return wordFinderResponse{}, fmt.Errorf("URL WordFinder tidak valid: %w", err)
	}
	q := u.Query()
	q.Set("contains", "_____")
	q.Set("page_token", strconv.Itoa(page))
	q.Set("length", strconv.Itoa(wordleWordLen))
	q.Set("page_size", strconv.Itoa(wordFinderPageSize))
	q.Set("word_sorting", "az")
	q.Set("group_by_length", "true")
	if dictionary != "" {
		q.Set("dictionary", dictionary)
	}
	u.RawQuery = q.Encode()

	backoff := 2 * time.Second
	for attempt := 1; attempt <= wordFinderMaxRetries; attempt++ {
		if ctx.Err() != nil {
			return wordFinderResponse{}, ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return wordFinderResponse{}, err
		}
		req.Header.Set("User-Agent", platform.UserAgent)

		resp, err := httpClient.Do(req)
		if err != nil {
			if attempt == wordFinderMaxRetries || ctx.Err() != nil {
				return wordFinderResponse{}, err
			}
			log.Warn("gagal menghubungi WordFinderAPI, mencoba ulang", "page", page, "attempt", attempt, "err", err)
			if serr := sleepContext(ctx, backoff); serr != nil {
				return wordFinderResponse{}, serr
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 504) {
			wait := parseRetryAfter(resp.Header.Get("Retry-After"), backoff)
			status := resp.Status
			_ = resp.Body.Close()
			if attempt == wordFinderMaxRetries {
				return wordFinderResponse{}, fmt.Errorf("WordFinderAPI mengembalikan HTTP %s setelah %d percobaan", status, wordFinderMaxRetries)
			}
			log.Warn("WordFinderAPI rate-limit/5xx, mencoba ulang", "status", resp.StatusCode, "page", page, "wait", wait, "attempt", attempt)
			if serr := sleepContext(ctx, wait); serr != nil {
				return wordFinderResponse{}, serr
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		body, rerr := platform.ReadLimited(resp.Body, wordFinderMaxBytes)
		statusCode := resp.StatusCode
		status := resp.Status
		_ = resp.Body.Close()

		if rerr != nil {
			return wordFinderResponse{}, rerr
		}
		if statusCode != http.StatusOK {
			return wordFinderResponse{}, fmt.Errorf("WordFinderAPI mengembalikan HTTP %s", status)
		}

		var parsed wordFinderResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return wordFinderResponse{}, fmt.Errorf("parse JSON WordFinderAPI: %w", err)
		}
		return parsed, nil
	}

	return wordFinderResponse{}, fmt.Errorf("permintaan WordFinderAPI gagal setelah %d percobaan", wordFinderMaxRetries)
}

func loadWordsFromPath(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return loadWordsFromFile(path)
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 && isDirPath(filepath.Join(path, entry.Name())) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".json" && ext != ".txt" {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	var all []string
	for _, name := range names {
		words, err := loadWordsFromFile(filepath.Join(path, name))
		if err != nil {
			return nil, fmt.Errorf("file %s: %w", name, err)
		}
		all = append(all, words...)
	}
	return all, nil
}

func isDirPath(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func loadWordsFromFile(path string) ([]string, error) {
	if strings.EqualFold(filepath.Ext(path), ".json") {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var parsed wordFinderResponse
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse JSON %q: %w", path, err)
		}
		var words []string
		for _, wp := range parsed.WordPages {
			if wp.Length != 0 && wp.Length != wordleWordLen {
				continue
			}
			for _, item := range wp.WordList {
				words = append(words, item.Word)
			}
		}
		return words, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var words []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		words = append(words, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return words, nil
}

// normalizeWordleWord strictly accepts 5-letter ASCII alphabetic words and
// returns them uppercased so seeded rows match runtime dict-api inserts.
func normalizeWordleWord(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) != wordleWordLen {
		return "", false
	}
	for i := range len(s) {
		ch := s[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
			return "", false
		}
	}
	return strings.ToUpper(s), true
}

func parseRetryAfter(header string, fallback time.Duration) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return min(time.Duration(secs)*time.Second, 60*time.Second)
	}
	return fallback
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
