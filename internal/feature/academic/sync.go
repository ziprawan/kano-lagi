package academic

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kano/internal/platform"
	"kano/internal/store"
)

//go:embed edunex_majors.json
var embeddedMajorsJSON []byte

const (
	// DefaultEdunexBaseURL is the base origin for Edunex JSON:API endpoints.
	DefaultEdunexBaseURL = "https://api-edunex.cognisia.id"
	// DefaultSyncPageDelay is the polite pause between paginated Edunex API calls.
	DefaultSyncPageDelay = 200 * time.Millisecond

	// UnknownMajor and UnknownFaculty are the exact fallback labels stored when
	// a 3-digit ITB NIM prefix cannot be resolved from any lookup layer.
	UnknownMajor   = "Jurusan tidak diketahui"
	UnknownFaculty = "Fakultas tidak diketahui"

	edunexPageLimit     = 500
	edunexMaxPages      = 2000
	edunexMaxBodyBytes  = 16 << 20 // 16 MiB per page cap
	edunexMaxRetries    = 5
	jwtExpiryWarnWindow = 30 * 24 * time.Hour
)

var (
	// ErrNoEdunexToken is returned when EDUNEX_TOKEN has not been configured.
	ErrNoEdunexToken = errors.New("token Edunex belum diatur (EDUNEX_TOKEN kosong)")
	// ErrEdunexUnauthorized is returned immediately on HTTP 401/403 without retrying.
	ErrEdunexUnauthorized = errors.New("token Edunex tidak valid atau sudah kedaluwarsa (HTTP 401/403)")
	// ErrStudentSyncInProgress is returned when a concurrent student sync is already running.
	ErrStudentSyncInProgress = errors.New("sinkronisasi data mahasiswa sedang berlangsung")
)

// MajorInfo holds the verbatim ITB study program and faculty names for a 3-digit NIM prefix.
type MajorInfo struct {
	Major   string `json:"major"`
	Faculty string `json:"faculty"`
}

// StudentSyncOptions configures Edunex student directory synchronization.
type StudentSyncOptions struct {
	BaseURL    string        // Defaults to DefaultEdunexBaseURL.
	Token      string        // Raw JWT or "Bearer <jwt>" header value.
	MajorsFile string        // Optional JSON override file mapping 3-digit code -> MajorInfo.
	PageDelay  time.Duration // Delay between paginated requests; 0 disables delay.
	DryRun     bool          // Fetch, validate, and count without writing to PostgreSQL.
	HTTPClient *http.Client  // Optional HTTP client override (used in tests).
}

// StudentSyncReport holds aggregate metrics for one Edunex student sync run.
// No individual student names or NIMs are included to avoid leaking PII to logs.
type StudentSyncReport struct {
	PagesFetched        int
	UsersSeen           int
	ValidRows           int
	RowsChanged         int64
	Unchanged           int
	SkippedNonNIM       int
	SkippedNonStudent   int
	SkippedDeleted      int
	SkippedInvalid      int
	SkippedNIMConflict  int
	UnknownMajorCodes   map[string]int
	UnknownFacultyCodes map[string]int
	Duration            time.Duration
}

type studentSyncStore interface {
	ListSixMajors(ctx context.Context) ([]store.SixMajor, error)
	FindStudentIDsByNIMs(ctx context.Context, nims []int32) ([]store.FindStudentIDsByNIMsRow, error)
	BulkUpsertStudents(ctx context.Context, arg store.BulkUpsertStudentsParams) (int64, error)
}

// StudentSyncer synchronizes ITB student rows from Edunex into the students table.
type StudentSyncer struct {
	store     studentSyncStore
	http      *http.Client
	log       *slog.Logger
	baseURL   string
	authValue string
	opts      StudentSyncOptions

	syncMu sync.Mutex
}

// NewStudentSyncer creates a reusable Edunex student syncer. When opts.DryRun is
// true, db may be nil.
func NewStudentSyncer(db *store.DB, opts StudentSyncOptions, log *slog.Logger) *StudentSyncer {
	var st studentSyncStore
	if db != nil && db.Queries != nil {
		st = db.Queries
	}
	return newStudentSyncerWithStore(st, opts, log)
}

func newStudentSyncerWithStore(st studentSyncStore, opts StudentSyncOptions, log *slog.Logger) *StudentSyncer {
	if log == nil {
		log = slog.Default()
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultEdunexBaseURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = newEdunexHTTPClient(30 * time.Second)
	}
	return &StudentSyncer{
		store:     st,
		http:      httpClient,
		log:       log.With("component", "academic.sync"),
		baseURL:   baseURL,
		authValue: normalizeAuthHeader(opts.Token),
		opts:      opts,
	}
}

// HasToken reports whether a non-empty Edunex authorization token is configured.
func (s *StudentSyncer) HasToken() bool {
	return s != nil && s.authValue != ""
}

// newEdunexHTTPClient wraps platform.NewHTTPClient with a redirect guard that
// refuses cross-host redirects and HTTPS-to-HTTP downgrades so the Bearer JWT
// is never forwarded off api-edunex.cognisia.id.
func newEdunexHTTPClient(timeout time.Duration) *http.Client {
	cli := platform.NewHTTPClient(timeout)
	cli.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("terlalu banyak pengalihan HTTP dari Edunex")
		}
		if len(via) > 0 {
			origin := via[0].URL
			if !strings.EqualFold(req.URL.Host, origin.Host) {
				return fmt.Errorf("pengalihan lintas-host dari Edunex ditolak (%s -> %s)", origin.Host, req.URL.Host)
			}
			if strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("pengalihan downgrade HTTPS ke HTTP dari Edunex ditolak")
			}
		}
		return nil
	}
	return cli
}

type edunexFacultiesResponse struct {
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			Name      string  `json:"name"`
			DeletedAt *string `json:"deleted_at"`
		} `json:"attributes"`
	} `json:"data"`
	Links struct {
		Next *string `json:"next"`
	} `json:"links"`
}

type edunexMajorsResponse struct {
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			FacultyID int     `json:"faculty_id"`
			Code      string  `json:"code"`
			Name      string  `json:"name"`
			DeletedAt *string `json:"deleted_at"`
		} `json:"attributes"`
	} `json:"data"`
	Links struct {
		Next *string `json:"next"`
	} `json:"links"`
}

type edunexUsersResponse struct {
	Meta struct {
		Count int `json:"count"`
		Total int `json:"total"`
	} `json:"meta"`
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			Username  string  `json:"username"`
			Name      string  `json:"name"`
			Level     string  `json:"level"`
			DeletedAt *string `json:"deleted_at"`
		} `json:"attributes"`
	} `json:"data"`
	Links struct {
		Next *string `json:"next"`
	} `json:"links"`
}

type edunexMajorRaw struct {
	ID        int
	FacultyID int
	Code      string
	Name      string
}

type majorLayers struct {
	live     map[string]MajorInfo
	override map[string]MajorInfo
	embedded map[string]MajorInfo
	sixMap   map[string]MajorInfo
}

func (m majorLayers) resolve(prefix string) (major, faculty string, majorUnknown, facultyUnknown bool) {
	layers := []map[string]MajorInfo{m.live, m.override, m.embedded, m.sixMap}
	for _, layer := range layers {
		if info, ok := layer[prefix]; ok {
			if major == "" && isKnownLabel(info.Major, UnknownMajor) {
				major = strings.TrimSpace(info.Major)
			}
			if faculty == "" && isKnownLabel(info.Faculty, UnknownFaculty) {
				faculty = strings.TrimSpace(info.Faculty)
			}
		}
		if major != "" && faculty != "" {
			break
		}
	}
	if major == "" {
		major = UnknownMajor
		majorUnknown = true
	}
	if faculty == "" {
		faculty = UnknownFaculty
		facultyUnknown = true
	}
	return major, faculty, majorUnknown, facultyUnknown
}

// Sync runs a single-flight paginated sync from Edunex into the students table.
func (s *StudentSyncer) Sync(ctx context.Context) (StudentSyncReport, error) {
	if !s.syncMu.TryLock() {
		return StudentSyncReport{}, ErrStudentSyncInProgress
	}
	defer s.syncMu.Unlock()

	if s.authValue == "" {
		return StudentSyncReport{}, ErrNoEdunexToken
	}
	if !s.opts.DryRun && s.store == nil {
		return StudentSyncReport{}, errors.New("koneksi database belum diinisialisasi")
	}

	start := time.Now()
	report := StudentSyncReport{
		UnknownMajorCodes:   make(map[string]int),
		UnknownFacultyCodes: make(map[string]int),
	}

	layers, err := s.loadMajorMaps(ctx)
	if err != nil {
		report.Duration = time.Since(start)
		return report, err
	}

	type studentRow struct {
		ID      int32
		NIM     int32
		Name    string
		Major   string
		Faculty string
	}

	// Track NIM -> owner ID across the run so duplicate NIMs on different IDs
	// are detected consistently both in live runs and --dry-run.
	seenRunNIM := make(map[int32]int32)

	for page := 0; page < edunexMaxPages; page++ {
		if ctx.Err() != nil {
			report.Duration = time.Since(start)
			return report, ctx.Err()
		}

		offset := page * edunexPageLimit
		var resp edunexUsersResponse
		if err := s.getJSON(ctx, "/course/users", edunexPageLimit, offset, &resp); err != nil {
			report.Duration = time.Since(start)
			return report, err
		}
		report.PagesFetched++

		byID := make(map[int32]studentRow, len(resp.Data))
		for _, u := range resp.Data {
			report.UsersSeen++
			if u.Attributes.DeletedAt != nil {
				report.SkippedDeleted++
				continue
			}
			if lvl := strings.TrimSpace(u.Attributes.Level); lvl != "" && !strings.EqualFold(lvl, "STUDENT") {
				report.SkippedNonStudent++
				continue
			}
			if !isValidNIM(u.Attributes.Username) {
				report.SkippedNonNIM++
				continue
			}

			id64, err1 := strconv.ParseInt(strings.TrimSpace(u.ID), 10, 32)
			nim64, err2 := strconv.ParseInt(u.Attributes.Username, 10, 32)
			name := strings.TrimSpace(u.Attributes.Name)
			if err1 != nil || err2 != nil || id64 <= 0 || nim64 <= 0 || name == "" {
				report.SkippedInvalid++
				continue
			}

			id := int32(id64)
			nim := int32(nim64)

			if ownerID, dup := seenRunNIM[nim]; dup && ownerID != id {
				report.SkippedNIMConflict++
				continue
			}
			if _, exists := byID[id]; exists {
				continue
			}

			prefix := u.Attributes.Username[:3]
			major, faculty, majorUnk, facultyUnk := layers.resolve(prefix)
			if majorUnk {
				report.UnknownMajorCodes[prefix]++
			}
			if facultyUnk {
				report.UnknownFacultyCodes[prefix]++
			}

			seenRunNIM[nim] = id
			byID[id] = studentRow{
				ID:      id,
				NIM:     nim,
				Name:    name,
				Major:   major,
				Faculty: faculty,
			}
		}

		if len(byID) > 0 {
			rows := make([]studentRow, 0, len(byID))
			for _, r := range byID {
				rows = append(rows, r)
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })

			if s.opts.DryRun {
				report.ValidRows += len(rows)
			} else {
				nims := make([]int32, len(rows))
				for i, r := range rows {
					nims[i] = r.NIM
				}
				existingRows, err := s.store.FindStudentIDsByNIMs(ctx, nims)
				if err != nil {
					report.Duration = time.Since(start)
					return report, fmt.Errorf("cek konflik NIM halaman %d: %w", page, err)
				}
				ownerByNIM := make(map[int32]int32, len(existingRows))
				for _, er := range existingRows {
					ownerByNIM[er.Nim] = er.ID
				}

				filtered := make([]studentRow, 0, len(rows))
				for _, r := range rows {
					if existingID, exists := ownerByNIM[r.NIM]; exists && existingID != r.ID {
						report.SkippedNIMConflict++
						continue
					}
					filtered = append(filtered, r)
				}

				if len(filtered) > 0 {
					ids := make([]int32, len(filtered))
					fnims := make([]int32, len(filtered))
					names := make([]string, len(filtered))
					majors := make([]string, len(filtered))
					faculties := make([]string, len(filtered))
					for i, r := range filtered {
						ids[i] = r.ID
						fnims[i] = r.NIM
						names[i] = r.Name
						majors[i] = r.Major
						faculties[i] = r.Faculty
					}

					changed, err := s.store.BulkUpsertStudents(ctx, store.BulkUpsertStudentsParams{
						UnknownMajor:   UnknownMajor,
						UnknownFaculty: UnknownFaculty,
						Ids:            ids,
						Nims:           fnims,
						Names:          names,
						Majors:         majors,
						Faculties:      faculties,
					})
					if err != nil {
						report.Duration = time.Since(start)
						return report, fmt.Errorf("upsert mahasiswa halaman %d: %w", page, err)
					}
					report.ValidRows += len(filtered)
					report.RowsChanged += changed
					if rem := len(filtered) - int(changed); rem > 0 {
						report.Unchanged += rem
					}
				}
			}
		}

		if resp.Links.Next == nil || strings.TrimSpace(*resp.Links.Next) == "" || len(resp.Data) == 0 {
			break
		}
		if s.opts.PageDelay > 0 {
			if err := sleepSyncContext(ctx, s.opts.PageDelay); err != nil {
				report.Duration = time.Since(start)
				return report, err
			}
		}
	}

	report.Duration = time.Since(start)
	s.log.Info(
		"sinkronisasi mahasiswa Edunex selesai",
		"pages", report.PagesFetched,
		"users_seen", report.UsersSeen,
		"valid", report.ValidRows,
		"changed", report.RowsChanged,
		"unchanged", report.Unchanged,
		"skipped_non_nim", report.SkippedNonNIM,
		"skipped_non_student", report.SkippedNonStudent,
		"skipped_deleted", report.SkippedDeleted,
		"skipped_invalid", report.SkippedInvalid,
		"skipped_nim_conflict", report.SkippedNIMConflict,
		"unknown_major_codes", len(report.UnknownMajorCodes),
		"unknown_faculty_codes", len(report.UnknownFacultyCodes),
		"dry_run", s.opts.DryRun,
		"duration", report.Duration.Round(time.Millisecond),
	)
	return report, nil
}

func (s *StudentSyncer) loadMajorMaps(ctx context.Context) (majorLayers, error) {
	var layers majorLayers

	var embedded map[string]MajorInfo
	if err := json.Unmarshal(embeddedMajorsJSON, &embedded); err != nil {
		return layers, fmt.Errorf("parse edunex_majors.json tertanam: %w", err)
	}
	layers.embedded = embedded

	if p := strings.TrimSpace(s.opts.MajorsFile); p != "" {
		raw, err := os.ReadFile(p)
		if err != nil {
			return layers, fmt.Errorf("baca majors-file %q: %w", p, err)
		}
		var override map[string]MajorInfo
		if err := json.Unmarshal(raw, &override); err != nil {
			return layers, fmt.Errorf("parse majors-file %q: %w", p, err)
		}
		layers.override = override
	}

	if s.store != nil {
		sixRows, err := s.store.ListSixMajors(ctx)
		if err != nil {
			s.log.Warn("gagal memuat fallback six_majors, lanjut tanpa fallback SIX", "err", err)
		} else if len(sixRows) > 0 {
			layers.sixMap = make(map[string]MajorInfo, len(sixRows))
			for _, m := range sixRows {
				code := strconv.Itoa(int(m.ID))
				if isThreeDigits(code) {
					layers.sixMap[code] = MajorInfo{
						Major:   strings.TrimSpace(m.Name),
						Faculty: strings.TrimSpace(m.Faculty),
					}
				}
			}
		}
	}

	live, err := s.fetchLiveMajorMap(ctx)
	if err != nil {
		if errors.Is(err, ErrEdunexUnauthorized) {
			return layers, err
		}
		s.log.Warn("gagal memuat metadata jurusan/fakultas dari Edunex, menggunakan peta cadangan", "err", err)
	} else {
		layers.live = live
	}

	return layers, nil
}

func (s *StudentSyncer) fetchLiveMajorMap(ctx context.Context) (map[string]MajorInfo, error) {
	faculties := make(map[int]string)
	for page := 0; page < edunexMaxPages; page++ {
		var resp edunexFacultiesResponse
		if err := s.getJSON(ctx, "/course/faculties", edunexPageLimit, page*edunexPageLimit, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Data {
			if item.Attributes.DeletedAt != nil {
				continue
			}
			fid, err := strconv.Atoi(strings.TrimSpace(item.ID))
			if err != nil || fid <= 0 {
				continue
			}
			name := strings.TrimSpace(item.Attributes.Name)
			if !isKnownLabel(name, UnknownFaculty) {
				continue
			}
			faculties[fid] = name
		}
		if resp.Links.Next == nil || strings.TrimSpace(*resp.Links.Next) == "" || len(resp.Data) == 0 {
			break
		}
		if s.opts.PageDelay > 0 {
			if err := sleepSyncContext(ctx, s.opts.PageDelay); err != nil {
				return nil, err
			}
		}
	}

	var majors []edunexMajorRaw
	for page := 0; page < edunexMaxPages; page++ {
		var resp edunexMajorsResponse
		if err := s.getJSON(ctx, "/course/majors", edunexPageLimit, page*edunexPageLimit, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Data {
			if item.Attributes.DeletedAt != nil {
				continue
			}
			mid, err := strconv.Atoi(strings.TrimSpace(item.ID))
			if err != nil || mid <= 0 {
				continue
			}
			majors = append(majors, edunexMajorRaw{
				ID:        mid,
				FacultyID: item.Attributes.FacultyID,
				Code:      strings.TrimSpace(item.Attributes.Code),
				Name:      strings.TrimSpace(item.Attributes.Name),
			})
		}
		if resp.Links.Next == nil || strings.TrimSpace(*resp.Links.Next) == "" || len(resp.Data) == 0 {
			break
		}
		if s.opts.PageDelay > 0 {
			if err := sleepSyncContext(ctx, s.opts.PageDelay); err != nil {
				return nil, err
			}
		}
	}

	return buildEdunexMajors(majors, faculties), nil
}

// buildEdunexMajors selects the highest numeric major ID for each valid 3-digit
// ITB prodi code, keeping Edunex strings verbatim and filtering placeholder names.
func buildEdunexMajors(majors []edunexMajorRaw, faculties map[int]string) map[string]MajorInfo {
	bestID := make(map[string]int, len(majors))
	out := make(map[string]MajorInfo, len(majors))

	for _, m := range majors {
		if !isThreeDigits(m.Code) || !isKnownLabel(m.Name, UnknownMajor) {
			continue
		}
		if prevID, exists := bestID[m.Code]; exists && m.ID <= prevID {
			continue
		}
		bestID[m.Code] = m.ID
		out[m.Code] = MajorInfo{
			Major:   m.Name,
			Faculty: faculties[m.FacultyID],
		}
	}
	return out
}

func (s *StudentSyncer) getJSON(ctx context.Context, path string, limit, offset int, dst any) error {
	u, err := url.Parse(s.baseURL + path)
	if err != nil {
		return fmt.Errorf("URL Edunex tidak valid: %w", err)
	}
	q := u.Query()
	q.Set("page[limit]", strconv.Itoa(limit))
	q.Set("page[offset]", strconv.Itoa(offset))
	u.RawQuery = q.Encode()

	backoff := 2 * time.Second
	for attempt := 1; attempt <= edunexMaxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", s.authValue)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", platform.UserAgent)

		resp, err := s.http.Do(req)
		if err != nil {
			if attempt == edunexMaxRetries || ctx.Err() != nil {
				return fmt.Errorf("permintaan ke Edunex %s gagal: %w", path, err)
			}
			s.log.Warn("gagal menghubungi Edunex, mencoba ulang", "path", path, "offset", offset, "attempt", attempt, "err", err)
			if serr := sleepSyncContext(ctx, backoff); serr != nil {
				return serr
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			_ = resp.Body.Close()
			return ErrEdunexUnauthorized
		}

		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 504) {
			wait := parseSyncRetryAfter(resp.Header.Get("Retry-After"), backoff)
			status := resp.Status
			_ = resp.Body.Close()
			if attempt == edunexMaxRetries {
				return fmt.Errorf("Edunex %s mengembalikan HTTP %s setelah %d percobaan", path, status, edunexMaxRetries)
			}
			s.log.Warn("Edunex rate-limit/5xx, mencoba ulang", "path", path, "offset", offset, "status", resp.StatusCode, "wait", wait, "attempt", attempt)
			if serr := sleepSyncContext(ctx, wait); serr != nil {
				return serr
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		body, rerr := platform.ReadLimited(resp.Body, edunexMaxBodyBytes)
		statusCode := resp.StatusCode
		status := resp.Status
		_ = resp.Body.Close()

		if rerr != nil {
			return fmt.Errorf("baca respons Edunex %s: %w", path, rerr)
		}
		if statusCode != http.StatusOK {
			return fmt.Errorf("Edunex %s mengembalikan HTTP %s", path, status)
		}
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("parse JSON Edunex %s: %w", path, err)
		}
		return nil
	}

	return fmt.Errorf("permintaan Edunex %s gagal setelah %d percobaan", path, edunexMaxRetries)
}

// RegisterJobs wires the twice-monthly Edunex student sync cron into sched.
func (f *Feature) RegisterJobs(sched *platform.Scheduler, spec string) error {
	if strings.EqualFold(strings.TrimSpace(spec), "off") {
		return nil
	}
	return sched.AddJob("students_sync", spec, 30*time.Minute, f.runScheduledStudentSync)
}

func (f *Feature) runScheduledStudentSync(ctx context.Context) error {
	if !f.studentSync.HasToken() {
		f.log.Debug("melewati sinkronisasi mahasiswa terjadwal: EDUNEX_TOKEN belum diatur")
		return nil
	}

	report, err := f.studentSync.Sync(ctx)
	if err != nil {
		if errors.Is(err, ErrEdunexUnauthorized) {
			f.notifyOwner(ctx,
				"⚠️ *Sinkronisasi Mahasiswa Edunex Gagal (Autentikasi)*\n\n"+
					"Token `EDUNEX_TOKEN` tidak valid atau sudah kedaluwarsa (HTTP 401/403).\n"+
					"Perbarui `EDUNEX_TOKEN` di file `.env`, lalu jalankan `docker compose up -d`.\n"+
					"Anda juga dapat menjalankan `docker compose run --rm seed students` untuk sinkronisasi segera atau menunggu jadwal berikutnya (tanggal 1 & 16).",
			)
			return err
		}
		f.notifyOwner(ctx, fmt.Sprintf(
			"⚠️ *Sinkronisasi Mahasiswa Edunex Gagal*\n\n%s",
			truncateText(err.Error(), 400),
		))
		return err
	}

	if len(report.UnknownMajorCodes) > 0 || len(report.UnknownFacultyCodes) > 0 {
		f.log.Warn(
			"ditemukan awalan NIM tanpa peta jurusan/fakultas",
			"unknown_major_codes", report.UnknownMajorCodes,
			"unknown_faculty_codes", report.UnknownFacultyCodes,
		)
	}

	if exp, ok := parseJWTExpiry(f.studentSync.authValue); ok && time.Until(exp) <= jwtExpiryWarnWindow {
		expWIB := exp.In(platform.Jakarta()).Format("02 Jan 2006 15:04 WIB")
		f.notifyOwner(ctx, fmt.Sprintf(
			"ℹ️ *Pengingat Token Edunex*\n\nToken `EDUNEX_TOKEN` akan kedaluwarsa pada *%s*.\nSegera perbarui `EDUNEX_TOKEN` di `.env` lalu restart container (`docker compose up -d`) sebelum sinkronisasi berikutnya gagal.",
			expWIB,
		))
	}

	return nil
}

func (f *Feature) notifyOwner(ctx context.Context, msg string) {
	if f.wa == nil || f.ownerJID.IsEmpty() {
		return
	}
	if _, err := f.wa.SendText(ctx, f.ownerJID, msg, nil); err != nil {
		f.log.Warn("gagal mengirim notifikasi sinkronisasi mahasiswa ke pemilik bot", "err", err)
	}
}

// isValidNIM is an exact port of the reference checkNIM(): 8 ASCII digits only.
func isValidNIM(s string) bool {
	if len(s) != nimLength {
		return false
	}
	for i := range nimLength {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isThreeDigits(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := range 3 {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isKnownLabel(val, unknownFallback string) bool {
	s := strings.TrimSpace(val)
	if s == "" || strings.EqualFold(s, unknownFallback) {
		return false
	}
	if strings.HasPrefix(strings.ToUpper(s), "UNKNOWN ") {
		return false
	}
	return true
}

func normalizeAuthHeader(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) >= 7 && strings.EqualFold(s[:7], "bearer ") {
		rest := strings.TrimSpace(s[7:])
		if rest == "" {
			return ""
		}
		return "Bearer " + rest
	}
	if strings.EqualFold(s, "bearer") {
		return ""
	}
	return "Bearer " + s
}

func parseJWTExpiry(authHeader string) (time.Time, bool) {
	tok := strings.TrimSpace(authHeader)
	if len(tok) >= 7 && strings.EqualFold(tok[:7], "bearer ") {
		tok = strings.TrimSpace(tok[7:])
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(claims.Exp), 0).UTC(), true
}

func parseSyncRetryAfter(header string, fallback time.Duration) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return min(time.Duration(secs)*time.Second, 60*time.Second)
	}
	return fallback
}

func sleepSyncContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncateText(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
