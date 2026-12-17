package academic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kano/internal/store"
)

type fakeStudentSyncStore struct {
	sixMajors   []store.SixMajor
	existingNIM map[int32]int32 // nim -> existing owner id
	batches     []store.BulkUpsertStudentsParams
	students    map[int32]store.Student
}

func newFakeStudentSyncStore() *fakeStudentSyncStore {
	return &fakeStudentSyncStore{
		existingNIM: make(map[int32]int32),
		students:    make(map[int32]store.Student),
	}
}

func (f *fakeStudentSyncStore) ListSixMajors(_ context.Context) ([]store.SixMajor, error) {
	return f.sixMajors, nil
}

func (f *fakeStudentSyncStore) FindStudentIDsByNIMs(_ context.Context, nims []int32) ([]store.FindStudentIDsByNIMsRow, error) {
	var out []store.FindStudentIDsByNIMsRow
	for _, nim := range nims {
		if id, ok := f.existingNIM[nim]; ok {
			out = append(out, store.FindStudentIDsByNIMsRow{ID: id, Nim: nim})
		}
	}
	return out, nil
}

func (f *fakeStudentSyncStore) BulkUpsertStudents(_ context.Context, arg store.BulkUpsertStudentsParams) (int64, error) {
	f.batches = append(f.batches, arg)
	var changed int64
	for i, id := range arg.Ids {
		cur, exists := f.students[id]
		nextMajor := arg.Majors[i]
		nextFaculty := arg.Faculties[i]
		if exists {
			if nextMajor == arg.UnknownMajor && cur.Major != "" && cur.Major != arg.UnknownMajor {
				nextMajor = cur.Major
			}
			if nextFaculty == arg.UnknownFaculty && cur.Faculty != "" && cur.Faculty != arg.UnknownFaculty {
				nextFaculty = cur.Faculty
			}
			if cur.Nim == arg.Nims[i] && cur.Name == arg.Names[i] && cur.Major == nextMajor && cur.Faculty == nextFaculty {
				continue
			}
		}
		f.students[id] = store.Student{
			ID:         id,
			Nim:        arg.Nims[i],
			Name:       arg.Names[i],
			CustomName: cur.CustomName,
			Major:      nextMajor,
			Faculty:    nextFaculty,
		}
		f.existingNIM[arg.Nims[i]] = id
		changed++
	}
	return changed, nil
}

func TestEmbeddedEdunexMajorsJSON(t *testing.T) {
	var m map[string]MajorInfo
	if err := json.Unmarshal(embeddedMajorsJSON, &m); err != nil {
		t.Fatalf("unmarshal edunex_majors.json: %v", err)
	}
	if len(m) != 172 {
		t.Fatalf("len(edunex_majors.json) = %d, want 172", len(m))
	}
	for code, info := range m {
		if !isThreeDigits(code) {
			t.Errorf("invalid non-3-digit key %q", code)
		}
		if !isKnownLabel(info.Major, UnknownMajor) {
			t.Errorf("invalid major for %s: %q", code, info.Major)
		}
		if !isKnownLabel(info.Faculty, UnknownFaculty) {
			t.Errorf("invalid faculty for %s: %q", code, info.Faculty)
		}
	}

	checks := map[string]MajorInfo{
		"135": {Major: "S1 - Teknik Informatika", Faculty: "Sekolah Teknik Elektro dan Informatika"},
		"165": {Major: "Tahap Tahun Pertama Stei - Rekayasa", Faculty: "Sekolah Teknik Elektro dan Informatika"},
		"197": {Major: "Tahap Tahun Pertama SBM", Faculty: "Non Fakultas/Sekolah"},
	}
	for code, want := range checks {
		if got := m[code]; got != want {
			t.Errorf("m[%q] = %+v, want %+v", code, got, want)
		}
	}
}

func TestIsValidNIM(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"13524001", true},
		{"16525001", true},
		{"00000001", true},
		{"16525001@mahasiswa.itb.ac.id", false},
		{"1352400", false},
		{"135240010", false},
		{"1352400a", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isValidNIM(tc.in); got != tc.want {
			t.Errorf("isValidNIM(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeAuthHeader(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"Bearer ", ""},
		{"bearer", ""},
		{"eyJabc.def.ghi", "Bearer eyJabc.def.ghi"},
		{"Bearer eyJabc.def.ghi", "Bearer eyJabc.def.ghi"},
		{"  bearer   eyJabc.def.ghi  ", "Bearer eyJabc.def.ghi"},
	}
	for _, tc := range tests {
		if got := normalizeAuthHeader(tc.in); got != tc.want {
			t.Errorf("normalizeAuthHeader(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseJWTExpiry(t *testing.T) {
	expUnix := int64(1893456000)
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"1","exp":1893456000}`))
	jwt := header + "." + payload + ".sig"

	got, ok := parseJWTExpiry("Bearer " + jwt)
	if !ok || got.Unix() != expUnix {
		t.Fatalf("parseJWTExpiry(valid) = (%v, %v), want unix %d", got, ok, expUnix)
	}

	noExpPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"1"}`))
	if _, ok := parseJWTExpiry(header + "." + noExpPayload + ".sig"); ok {
		t.Fatal("expected ok=false when exp is absent")
	}
	if _, ok := parseJWTExpiry("not-a-jwt"); ok {
		t.Fatal("expected ok=false for opaque string")
	}
}

func TestEdunexHTTPClientBlocksCrossHostRedirect(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/stolen", http.StatusFound)
	}))
	defer origin.Close()

	cli := newEdunexHTTPClient(5 * time.Second)
	req, err := http.NewRequest(http.MethodGet, origin.URL+"/course/users", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer super-secret-jwt")
	resp, err := cli.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected cross-host redirect to be rejected")
	}
	if leaked.Load() {
		t.Fatal("Authorization header leaked to redirected host")
	}
}

func TestStudentSyncFullPipeline(t *testing.T) {
	var retried503 atomic.Bool
	const secretToken = "eyJtest.secret.token"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/course/faculties":
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": "2", "attributes": {"name": "UNKNOWN FACULTY (2)", "deleted_at": null}},
					{"id": "14", "attributes": {"name": "Sekolah Teknik Elektro dan Informatika", "deleted_at": null}},
					{"id": "99", "attributes": {"name": "Fakultas Lama", "deleted_at": "2024-01-01T00:00:00+07:00"}}
				],
				"links": {"next": null}
			}`))
		case "/course/majors":
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": "1", "attributes": {"faculty_id": 2, "code": "1", "name": "UNKNOWN MAJOR (1)", "deleted_at": null}},
					{"id": "1006", "attributes": {"faculty_id": 14, "code": "165", "name": "S1 - Lama STEI", "deleted_at": null}},
					{"id": "1791", "attributes": {"faculty_id": 14, "code": "165", "name": "Tahap Tahun Pertama Stei - Rekayasa", "deleted_at": null}},
					{"id": "1795", "attributes": {"faculty_id": 14, "code": "---", "name": "---", "deleted_at": null}},
					{"id": "1900", "attributes": {"faculty_id": 2, "code": "777", "name": "S1 - Prodi Baru Tanpa Fakultas", "deleted_at": null}}
				],
				"links": {"next": null}
			}`))
		case "/course/users":
			offset := r.URL.Query().Get("page[offset]")
			if offset == "500" && retried503.CompareAndSwap(false, true) {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch offset {
			case "0":
				_, _ = w.Write([]byte(`{
					"meta": {"count": 7, "total": 9},
					"data": [
						{"id": "300", "attributes": {"username": "16525001", "name": "  Budi Santoso  ", "level": "STUDENT", "is_active": 1, "deleted_at": null}},
						{"id": "100", "attributes": {"username": "13524001", "name": "Ani Wijaya", "level": "STUDENT", "is_active": 0, "deleted_at": null}},
						{"id": "101", "attributes": {"username": "16525002@mahasiswa.itb.ac.id", "name": "SSO Only", "level": "STUDENT", "deleted_at": null}},
						{"id": "102", "attributes": {"username": "13524002", "name": "Deleted User", "level": "STUDENT", "deleted_at": "2025-01-01T00:00:00+07:00"}},
						{"id": "103", "attributes": {"username": "13524003", "name": "Lecturer", "level": "LECTURER", "deleted_at": null}},
						{"id": "200", "attributes": {"username": "13524009", "name": "Conflict NIM", "level": "STUDENT", "deleted_at": null}},
						{"id": "250", "attributes": {"username": "77724001", "name": "Partial Meta", "level": "STUDENT", "deleted_at": null}}
					],
					"links": {"next": "https://api-edunex.cognisia.id/course/users?page[limit]=500&page[offset]=500"}
				}`))
			case "500":
				_, _ = w.Write([]byte(`{
					"meta": {"count": 4, "total": 9},
					"data": [
						{"id": "400", "attributes": {"username": "55524001", "name": "Override Student", "level": "STUDENT", "deleted_at": null}},
						{"id": "401", "attributes": {"username": "66624001", "name": "Six Fallback Student", "level": "STUDENT", "deleted_at": null}},
						{"id": "402", "attributes": {"username": "88824001", "name": "Unknown Prefix Student", "level": "STUDENT", "deleted_at": null}},
						{"id": "403", "attributes": {"username": "16525001", "name": "Dup NIM Across Page", "level": "STUDENT", "deleted_at": null}}
					],
					"links": {"next": null}
				}`))
			default:
				t.Errorf("unexpected users offset %q", offset)
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Override JSON file providing 555 and a faculty fallback for 777
	overridePath := filepath.Join(t.TempDir(), "override.json")
	overrideBody := `{"555":{"major":"S1 - Override Major","faculty":"Fakultas Override"},"777":{"major":"","faculty":"Fakultas Dari Override"}}`
	if err := os.WriteFile(overridePath, []byte(overrideBody), 0o644); err != nil {
		t.Fatal(err)
	}

	st := newFakeStudentSyncStore()
	st.sixMajors = []store.SixMajor{
		{ID: 666, Name: "Prodi SIX", Faculty: "FS-SIX"},
	}
	// Pre-existing DB owner for NIM 13524009 under different ID 999 -> must skip ID 200.
	st.existingNIM[13524009] = 999

	syncer := newStudentSyncerWithStore(st, StudentSyncOptions{
		BaseURL:    srv.URL,
		Token:      secretToken,
		MajorsFile: overridePath,
		HTTPClient: srv.Client(),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	report, err := syncer.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync error: %v", err)
	}
	if !retried503.Load() {
		t.Fatal("expected HTTP 503 retry")
	}
	if report.PagesFetched != 2 || report.UsersSeen != 11 {
		t.Fatalf("unexpected pages/users: %+v", report)
	}
	if report.SkippedDeleted != 1 || report.SkippedNonStudent != 1 || report.SkippedNonNIM != 1 || report.SkippedNIMConflict != 2 {
		t.Fatalf("unexpected skip counts: %+v", report)
	}
	if report.ValidRows != 6 || report.RowsChanged != 6 {
		t.Fatalf("unexpected valid/changed counts: %+v", report)
	}

	// Page 0 batch must be sorted ascending by ID: 100, 250, 300 (ID 200 filtered by NIM conflict).
	if len(st.batches) != 2 {
		t.Fatalf("expected 2 batches, got %d", len(st.batches))
	}
	if !reflect.DeepEqual(st.batches[0].Ids, []int32{100, 250, 300}) {
		t.Fatalf("page 0 ids = %v, want [100 250 300]", st.batches[0].Ids)
	}

	// Verify independent resolution precedence:
	// 165 -> live highest ID (1791)
	if s := st.students[300]; s.Name != "Budi Santoso" || s.Major != "Tahap Tahun Pertama Stei - Rekayasa" || s.Faculty != "Sekolah Teknik Elektro dan Informatika" {
		t.Fatalf("student 300 = %+v", s)
	}
	// 135 -> embedded fallback (is_active: 0 kept!)
	if s := st.students[100]; s.Major != "S1 - Teknik Informatika" || s.Faculty != "Sekolah Teknik Elektro dan Informatika" {
		t.Fatalf("student 100 = %+v", s)
	}
	// 777 -> live major + override faculty (independent column resolution!)
	if s := st.students[250]; s.Major != "S1 - Prodi Baru Tanpa Fakultas" || s.Faculty != "Fakultas Dari Override" {
		t.Fatalf("student 250 = %+v", s)
	}
	// 555 -> override file
	if s := st.students[400]; s.Major != "S1 - Override Major" || s.Faculty != "Fakultas Override" {
		t.Fatalf("student 400 = %+v", s)
	}
	// 666 -> six_majors fallback
	if s := st.students[401]; s.Major != "Prodi SIX" || s.Faculty != "FS-SIX" {
		t.Fatalf("student 401 = %+v", s)
	}
	// 888 -> exact unknown fallback strings + recorded in report
	if s := st.students[402]; s.Major != UnknownMajor || s.Faculty != UnknownFaculty {
		t.Fatalf("student 402 = %+v", s)
	}
	if report.UnknownMajorCodes["888"] != 1 || report.UnknownFacultyCodes["888"] != 1 {
		t.Fatalf("unexpected unknown codes: major=%v faculty=%v", report.UnknownMajorCodes, report.UnknownFacultyCodes)
	}
}

func TestStudentSyncAuthFailureAbortsImmediatelyWithoutLeakingToken(t *testing.T) {
	const secretToken = "eyJsecret.never.leak"

	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(statusCode)
		}))

		st := newFakeStudentSyncStore()
		syncer := newStudentSyncerWithStore(st, StudentSyncOptions{
			BaseURL:    srv.URL,
			Token:      "Bearer " + secretToken,
			HTTPClient: srv.Client(),
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))

		_, err := syncer.Sync(context.Background())
		srv.Close()

		if !errors.Is(err, ErrEdunexUnauthorized) {
			t.Fatalf("status %d: err = %v, want ErrEdunexUnauthorized", statusCode, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("status %d: expected 1 request (no retries), got %d", statusCode, calls.Load())
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Fatalf("status %d: error leaked token: %v", statusCode, err)
		}
	}
}

func TestStudentSyncMajors500FallsBackToEmbedded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/course/faculties", "/course/majors":
			w.WriteHeader(http.StatusNotFound)
		case "/course/users":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"data": [
					{"id": "501", "attributes": {"username": "13524055", "name": "Citra Lestari", "level": "STUDENT", "deleted_at": null}}
				],
				"links": {"next": null}
			}`))
		}
	}))
	defer srv.Close()

	st := newFakeStudentSyncStore()
	syncer := newStudentSyncerWithStore(st, StudentSyncOptions{
		BaseURL:    srv.URL,
		Token:      "Bearer dummy-jwt",
		HTTPClient: srv.Client(),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	report, err := syncer.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync should fall back to embedded majors, got error: %v", err)
	}
	if report.RowsChanged != 1 {
		t.Fatalf("RowsChanged = %d, want 1", report.RowsChanged)
	}
	if s := st.students[501]; s.Major != "S1 - Teknik Informatika" || s.Faculty != "Sekolah Teknik Elektro dan Informatika" {
		t.Fatalf("student 501 = %+v", s)
	}
}
