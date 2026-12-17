package wordle

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"kano/internal/store"
)

type fakeWordleSeedStore struct {
	batches []store.BulkUpsertWordleWordsParams
	words   map[string]store.WordleWord
}

func newFakeWordleSeedStore() *fakeWordleSeedStore {
	return &fakeWordleSeedStore{
		words: make(map[string]store.WordleWord),
	}
}

func (f *fakeWordleSeedStore) BulkUpsertWordleWords(_ context.Context, arg store.BulkUpsertWordleWordsParams) (int64, error) {
	f.batches = append(f.batches, arg)
	var changed int64
	for i, w := range arg.Words {
		cur, exists := f.words[w]
		nextTarget := arg.IsTargets[i]
		if exists {
			nextTarget = cur.IsTarget || arg.IsTargets[i]
			if cur.IsTarget == nextTarget && cur.Points == arg.Points[i] {
				continue
			}
		}
		f.words[w] = store.WordleWord{
			Word:     w,
			Points:   arg.Points[i],
			Lang:     arg.Lang,
			IsTarget: nextTarget,
		}
		changed++
	}
	return changed, nil
}

func (f *fakeWordleSeedStore) CountWordleWords(_ context.Context, lang string) (store.CountWordleWordsRow, error) {
	var row store.CountWordleWordsRow
	for _, w := range f.words {
		if w.Lang != lang {
			continue
		}
		row.Total++
		if w.IsTarget {
			row.Targets++
		}
	}
	return row, nil
}

func TestNormalizeWordleWord(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"apple", "APPLE", true},
		{"  CrAnE \r\n", "CRANE", true},
		{"four", "", false},
		{"sixers", "", false},
		{"café!", "", false},
		{"cafés", "", false},
		{"don't", "", false},
		{"ab12c", "", false},
		{"", "", false},
	}

	for _, tc := range tests {
		got, ok := normalizeWordleWord(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("normalizeWordleWord(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSeedLiveTwoPassPaginationRetryAndMerge(t *testing.T) {
	var retried429 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		dict := q.Get("dictionary")
		page := q.Get("page_token")

		if dict == "" && page == "2" && retried429.CompareAndSwap(false, true) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}

		var payload wordFinderResponse
		switch {
		case dict == "" && page == "1":
			payload = wordFinderResponse{
				WordPages: []struct {
					WordList []struct {
						Word   string `json:"word"`
						Points int32  `json:"points"`
					} `json:"word_list"`
					Length      int `json:"length"`
					NumWords    int `json:"num_words"`
					NumPages    int `json:"num_pages"`
					CurrentPage int `json:"current_page"`
				}{
					{
						Length:      4, // non-5-letter bucket must be ignored
						NumWords:    1,
						NumPages:    99,
						CurrentPage: 1,
						WordList: []struct {
							Word   string `json:"word"`
							Points int32  `json:"points"`
						}{{Word: "four", Points: 7}},
					},
					{
						Length:      5,
						NumWords:    4,
						NumPages:    2,
						CurrentPage: 1,
						WordList: []struct {
							Word   string `json:"word"`
							Points int32  `json:"points"`
						}{
							{Word: "aahed", Points: 9},
							{Word: "aback", Points: 13},
							{Word: "don't", Points: 0}, // invalid
						},
					},
				},
			}
		case dict == "" && page == "2":
			payload = wordFinderResponse{
				WordPages: []struct {
					WordList []struct {
						Word   string `json:"word"`
						Points int32  `json:"points"`
					} `json:"word_list"`
					Length      int `json:"length"`
					NumWords    int `json:"num_words"`
					NumPages    int `json:"num_pages"`
					CurrentPage int `json:"current_page"`
				}{
					{
						Length:      5,
						NumWords:    4,
						NumPages:    2,
						CurrentPage: 2,
						WordList: []struct {
							Word   string `json:"word"`
							Points int32  `json:"points"`
						}{
							{Word: "crane", Points: 7},
							{Word: "AAHED", Points: 9}, // duplicate across case
						},
					},
				},
			}
		case dict == "wordle" && page == "1":
			payload = wordFinderResponse{
				WordPages: []struct {
					WordList []struct {
						Word   string `json:"word"`
						Points int32  `json:"points"`
					} `json:"word_list"`
					Length      int `json:"length"`
					NumWords    int `json:"num_words"`
					NumPages    int `json:"num_pages"`
					CurrentPage int `json:"current_page"`
				}{
					{
						Length:      5,
						NumWords:    2,
						NumPages:    1,
						CurrentPage: 1,
						WordList: []struct {
							Word   string `json:"word"`
							Points int32  `json:"points"`
						}{
							{Word: "aback", Points: 13},
							{Word: "abase", Points: 7},
						},
					},
				},
			}
		default:
			t.Errorf("unexpected request: dict=%q page=%q", dict, page)
			w.WriteHeader(http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	st := newFakeWordleSeedStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	report, err := seedWithStore(context.Background(), st, SeedOptions{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	}, logger)
	if err != nil {
		t.Fatalf("seedWithStore error: %v", err)
	}

	if !retried429.Load() {
		t.Fatal("expected HTTP 429 retry to be triggered")
	}
	if report.FetchedAll != 4 || report.FetchedTargets != 2 || report.SkippedInvalid != 1 {
		t.Fatalf("unexpected fetch counts: %+v", report)
	}
	if report.UniqueWords != 4 || report.TargetWords != 2 || report.RowsChanged != 4 || report.TotalInDB != 4 || report.TargetsInDB != 2 {
		t.Fatalf("unexpected report totals: %+v", report)
	}
	if len(st.batches) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(st.batches))
	}

	wantWords := []string{"AAHED", "ABACK", "ABASE", "CRANE"}
	wantPoints := []int32{9, 13, 7, 7}
	wantTargets := []bool{false, true, true, false}
	if !reflect.DeepEqual(st.batches[0].Words, wantWords) {
		t.Fatalf("words = %v, want %v", st.batches[0].Words, wantWords)
	}
	if !reflect.DeepEqual(st.batches[0].Points, wantPoints) {
		t.Fatalf("points = %v, want %v", st.batches[0].Points, wantPoints)
	}
	if !reflect.DeepEqual(st.batches[0].IsTargets, wantTargets) {
		t.Fatalf("is_targets = %v, want %v", st.batches[0].IsTargets, wantTargets)
	}
}

func TestSeedLiveTargetsOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("dictionary"); got != "wordle" {
			t.Fatalf("expected only dictionary=wordle, got %q", got)
		}
		_, _ = w.Write([]byte(`{"word_pages":[{"length":5,"num_pages":1,"current_page":1,"word_list":[{"word":"slate","points":5}]}]}`))
	}))
	defer srv.Close()

	st := newFakeWordleSeedStore()
	report, err := seedWithStore(context.Background(), st, SeedOptions{
		BaseURL:     srv.URL,
		TargetsOnly: true,
		HTTPClient:  srv.Client(),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("seedWithStore error: %v", err)
	}
	if report.FetchedAll != 0 || report.FetchedTargets != 1 || report.TargetWords != 1 || report.TotalInDB != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestSeedOfflineFilesAndDryRun(t *testing.T) {
	dir := t.TempDir()

	// Directory with JSON files for all-words pass
	jsonDir := filepath.Join(dir, "pages")
	if err := os.MkdirAll(jsonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := `{"word_pages":[{"length":5,"num_pages":2,"current_page":1,"word_list":[{"word":"apple","points":9},{"word":"bad","points":6}]}]}`
	p2 := `{"word_pages":[{"length":5,"num_pages":2,"current_page":2,"word_list":[{"word":"crane","points":7}]}]}`
	if err := os.WriteFile(filepath.Join(jsonDir, "wordle_1.json"), []byte(p1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jsonDir, "wordle_2.json"), []byte(p2), 0o644); err != nil {
		t.Fatal(err)
	}

	// Plain-text targets file
	targetsPath := filepath.Join(dir, "targets.txt")
	if err := os.WriteFile(targetsPath, []byte("# comment\n\ncrane\ncafé!\nSLATE\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Offline dry-run must work with nil DB and unreachable BaseURL (no HTTP requests).
	report, err := Seed(context.Background(), nil, SeedOptions{
		BaseURL:     "http://127.0.0.1:1/should-not-be-called",
		WordsFile:   jsonDir,
		TargetsFile: targetsPath,
		DryRun:      true,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("offline dry-run Seed error: %v", err)
	}
	if report.UniqueWords != 3 || report.TargetWords != 2 || report.SkippedInvalid != 2 || report.RowsChanged != 0 {
		t.Fatalf("unexpected dry-run report: %+v", report)
	}

	// Single JSON file into fake store
	st := newFakeWordleSeedStore()
	report2, err := seedWithStore(context.Background(), st, SeedOptions{
		BaseURL:     "http://127.0.0.1:1/should-not-be-called",
		WordsFile:   filepath.Join(jsonDir, "wordle_1.json"),
		TargetsFile: targetsPath,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("offline store Seed error: %v", err)
	}
	if report2.TotalInDB != 3 || report2.TargetsInDB != 2 || report2.RowsChanged != 3 {
		t.Fatalf("unexpected store report: %+v", report2)
	}
}
