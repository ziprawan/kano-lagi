package six

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/jackc/pgx/v5"

	"kano/internal/platform"
	"kano/internal/store"
)

const (
	defaultCurriculaYear = 2024
	edunexNullRetryTTL   = 24 * time.Hour
)

var (
	ErrSubjectMapEmpty    = errors.New("tabel six_subject_map masih kosong")
	ErrUnresolvedSubjects = errors.New("kode mata kuliah belum terdaftar di six_subject_map")
)

var knownFaculties = []string{
	"FMIPA", "SITH", "SF", "FTTM", "FITB", "FTI", "STEI",
	"FTMD", "FTSL", "SAPPK", "FSRD", "SBM", "SPITM", "SPS", "NONFS",
}

// ScrapedSemester is the full in-memory snapshot scraped from SIX for one semester.
type ScrapedSemester struct {
	Year     int32
	Term     int32
	Majors   []ScrapedMajor
	Subjects []ScrapedSubject
	Classes  []ScrapedClass
}

type ScrapedMajor struct {
	ID      int32
	Name    string
	Faculty string
}

type ScrapedSubject struct {
	ID            int32
	Code          string
	Name          string
	SKS           int32
	CurriculaYear int32
}

type MajorConstraint struct {
	MajorID int32  `json:"major_id,omitempty"`
	Addon   string `json:"addon,omitempty"`
}

// ClassConstraints is serialized deterministically as JSONB on six_subject_classes.
type ClassConstraints struct {
	Faculties []string          `json:"faculties,omitempty"`
	Majors    []MajorConstraint `json:"majors,omitempty"`
	Stratas   []string          `json:"stratas,omitempty"`
	Campuses  []string          `json:"campuses,omitempty"`
	Semesters []int32           `json:"semesters,omitempty"`
	Others    []string          `json:"others,omitempty"`
}

// CanonicalJSON sorts slices and marshals constraints deterministically so
// JSON comparisons during diffing are stable.
func (c ClassConstraints) CanonicalJSON() json.RawMessage {
	norm := ClassConstraints{
		Faculties: sortedUniqueStrings(c.Faculties),
		Stratas:   sortedUniqueStrings(c.Stratas),
		Campuses:  sortedUniqueStrings(c.Campuses),
		Others:    sortedUniqueStrings(c.Others),
	}
	if len(c.Semesters) > 0 {
		sems := slices.Clone(c.Semesters)
		sort.Slice(sems, func(i, j int) bool { return sems[i] < sems[j] })
		norm.Semesters = slices.Compact(sems)
	}
	if len(c.Majors) > 0 {
		majors := slices.Clone(c.Majors)
		sort.Slice(majors, func(i, j int) bool {
			if majors[i].MajorID != majors[j].MajorID {
				return majors[i].MajorID < majors[j].MajorID
			}
			return majors[i].Addon < majors[j].Addon
		})
		norm.Majors = slices.Compact(majors)
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

type ScrapedSchedule struct {
	StartsAt time.Time
	EndsAt   time.Time
	Activity string
	Method   string
	Rooms    []string
}

type ScrapedClass struct {
	ID            int32
	SubjectID     int32
	SubjectCode   string
	SubjectName   string
	MajorID       int32
	ClassNumber   int32
	Quota         *int32
	EdunexClassID *int32
	TeamsLink     string
	Lecturers     []string
	Constraints   ClassConstraints
	Schedules     []ScrapedSchedule
}

type Scraper struct {
	fetcher    *Fetcher
	db         *store.DB
	edunexHTTP *http.Client
	log        *slog.Logger
}

func NewScraper(fetcher *Fetcher, db *store.DB, log *slog.Logger) *Scraper {
	return &Scraper{
		fetcher:    fetcher,
		db:         db,
		edunexHTTP: platform.NewHTTPClient(5 * time.Second),
		log:        log.With("component", "six.scraper"),
	}
}

// ScrapeActiveSemesters scrapes all active semesters from SIX without touching
// disk caches or package globals. Returns unresolved subject codes if any row
// could not be mapped via subjectMap.
func (s *Scraper) ScrapeActiveSemesters(ctx context.Context, subjectMap map[string]int32) ([]ScrapedSemester, []string, error) {
	if len(subjectMap) == 0 {
		return nil, nil, ErrSubjectMapEmpty
	}

	path, err := s.fetcher.BuildAppPath(ctx, []string{"kelas"})
	if err != nil {
		return nil, nil, err
	}
	_, mainPage, err := s.fetcher.GetPage(ctx, path, nil)
	if err != nil {
		return nil, nil, err
	}

	semsItems := mainPage.Find(`#navbar >:first-child > :nth-child(3) > ul > li:not(.divider)`)
	if semsItems.Length() == 0 {
		return nil, nil, errors.New("daftar semester SIX tidak ditemukan (kemungkinan layout berubah)")
	}

	var (
		semesters      []ScrapedSemester
		unresolvedSet  = make(map[string]struct{})
		unresolvedList []string
	)

	for _, li := range semsItems.EachIter() {
		if !li.HasClass("active") {
			continue
		}
		year, term, err := parseSemesterLabel(li.Text())
		if err != nil {
			return nil, nil, err
		}
		semsCtx := fmt.Sprintf("%d-%d", year, term)

		semsPage, err := s.fetchSchedulePage(ctx, semsCtx, "")
		if err != nil {
			return nil, nil, fmt.Errorf("ambil halaman semester %s: %w", semsCtx, err)
		}
		majors, err := parseMajorsFromDropdown(semsPage)
		if err != nil {
			return nil, nil, fmt.Errorf("parse daftar prodi semester %s: %w", semsCtx, err)
		}

		subjectsByID := make(map[int32]ScrapedSubject)
		classesByID := make(map[int32]ScrapedClass)

		for _, major := range majors {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			majorPage, err := s.fetchSchedulePage(ctx, semsCtx, strconv.Itoa(int(major.ID)))
			if err != nil {
				return nil, nil, fmt.Errorf("ambil jadwal prodi %d: %w", major.ID, err)
			}

			rows := majorPage.Find("tbody tr")
			for rowIdx, row := range rows.EachIter() {
				sub, cls, ok, perr := s.parseSubjectRow(ctx, row, major.ID, subjectMap, unresolvedSet)
				if perr != nil {
					return nil, nil, fmt.Errorf("prodi %d baris %d: %w", major.ID, rowIdx, perr)
				}
				if !ok {
					continue
				}
				subjectsByID[sub.ID] = sub
				// Deduplicate classes by ID within the semester (same class can appear
				// across cross-listed major pages).
				if _, exists := classesByID[cls.ID]; !exists {
					classesByID[cls.ID] = cls
				}
			}
		}

		subjects := make([]ScrapedSubject, 0, len(subjectsByID))
		for _, sub := range subjectsByID {
			subjects = append(subjects, sub)
		}
		sort.Slice(subjects, func(i, j int) bool { return subjects[i].ID < subjects[j].ID })

		classes := make([]ScrapedClass, 0, len(classesByID))
		for _, cls := range classesByID {
			classes = append(classes, cls)
		}
		sort.Slice(classes, func(i, j int) bool { return classes[i].ID < classes[j].ID })

		semesters = append(semesters, ScrapedSemester{
			Year:     year,
			Term:     term,
			Majors:   majors,
			Subjects: subjects,
			Classes:  classes,
		})
	}

	if len(unresolvedSet) > 0 {
		for code := range unresolvedSet {
			unresolvedList = append(unresolvedList, code)
		}
		sort.Strings(unresolvedList)
		return nil, unresolvedList, fmt.Errorf("%w: %s", ErrUnresolvedSubjects, strings.Join(unresolvedList, ", "))
	}

	return semesters, nil, nil
}

func (s *Scraper) fetchSchedulePage(ctx context.Context, semsCtx, prodiID string) (*goquery.Selection, error) {
	path, err := s.fetcher.BuildAppPathWithSems(ctx, []string{"kelas", "jadwal", "kuliah"}, semsCtx)
	if err != nil {
		return nil, err
	}
	_, sel, err := s.fetcher.GetPage(ctx, path, map[string][]string{
		"fakultas": {""},
		"prodi":    {prodiID},
	})
	return sel, err
}

func (s *Scraper) parseSubjectRow(
	ctx context.Context,
	row *goquery.Selection,
	majorID int32,
	subjectMap map[string]int32,
	unresolved map[string]struct{},
) (ScrapedSubject, ScrapedClass, bool, error) {
	cols := row.Children()
	if cols.Length() != 10 {
		return ScrapedSubject{}, ScrapedClass{}, false, fmt.Errorf("jumlah kolom tidak sesuai: %d (harus 10)", cols.Length())
	}
	textAt := func(idx int) string { return strings.TrimSpace(cols.Eq(idx).Text()) }

	code := strings.ToUpper(textAt(2))
	name := textAt(3)
	subjectID, ok := subjectMap[code]
	if !ok || subjectID <= 0 {
		unresolved[code] = struct{}{}
		return ScrapedSubject{}, ScrapedClass{}, false, nil
	}

	sks, err := parseInt32(textAt(4))
	if err != nil {
		return ScrapedSubject{}, ScrapedClass{}, false, fmt.Errorf("parse SKS %q: %w", textAt(4), err)
	}
	classNum, err := parseInt32(textAt(5))
	if err != nil {
		return ScrapedSubject{}, ScrapedClass{}, false, fmt.Errorf("parse nomor kelas %q: %w", textAt(5), err)
	}

	var quota *int32
	if qStr := textAt(6); qStr != "-" && qStr != "" {
		qVal, qerr := parseInt32(qStr)
		if qerr != nil {
			return ScrapedSubject{}, ScrapedClass{}, false, fmt.Errorf("parse kuota %q: %w", qStr, qerr)
		}
		quota = &qVal
	}

	lecturers := make([]string, 0)
	cols.Eq(7).Find("li").Each(func(_ int, li *goquery.Selection) {
		if t := strings.TrimSpace(li.Text()); t != "" {
			lecturers = append(lecturers, t)
		}
	})
	lecturers = sortedUniqueStrings(lecturers)

	constraints := parseConstraintsColumn(cols.Eq(8))

	classID, edunexID, teamsLink, schedules, err := s.parseLastColumn(ctx, cols.Eq(9))
	if err != nil {
		return ScrapedSubject{}, ScrapedClass{}, false, err
	}
	if classID <= 0 {
		// Rare case: class has an https:// Teams link AND "Belum ada" schedule
		// with no collapse div, so SIX exposes no numeric class ID on this row.
		s.log.Warn("melewati baris kelas tanpa ID kelas SIX", "code", code, "class_number", classNum)
		return ScrapedSubject{}, ScrapedClass{}, false, nil
	}

	sub := ScrapedSubject{
		ID:            subjectID,
		Code:          code,
		Name:          name,
		SKS:           sks,
		CurriculaYear: defaultCurriculaYear,
	}
	cls := ScrapedClass{
		ID:            classID,
		SubjectID:     subjectID,
		SubjectCode:   code,
		SubjectName:   name,
		MajorID:       majorID,
		ClassNumber:   classNum,
		Quota:         quota,
		EdunexClassID: edunexID,
		TeamsLink:     teamsLink,
		Lecturers:     lecturers,
		Constraints:   constraints,
		Schedules:     schedules,
	}
	return sub, cls, true, nil
}

func (s *Scraper) parseLastColumn(ctx context.Context, col *goquery.Selection) (
	classID int32,
	edunexID *int32,
	teamsLink string,
	schedules []ScrapedSchedule,
	err error,
) {
	anchors := col.Children().First().Find("a")
	if anchors.Length() != 2 {
		return 0, nil, "", nil, fmt.Errorf("jumlah tautan kelas tidak sesuai: %d (harus 2)", anchors.Length())
	}

	if edunexHref, ok := anchors.Eq(0).Attr("href"); ok && edunexHref != "" {
		if u, uerr := url.Parse(edunexHref); uerr == nil {
			edunexID = s.resolveEdunexClassID(ctx, u)
		}
	}

	teamsHref, ok := anchors.Eq(1).Attr("href")
	if !ok {
		return 0, nil, "", nil, errors.New("atribut href tautan Teams tidak ditemukan")
	}
	if strings.HasPrefix(teamsHref, "https://") {
		teamsLink = teamsHref
	} else {
		// Relative Teams action URL embeds the SIX class ID as the penultimate segment.
		parts := strings.Split(strings.Trim(teamsHref, "/"), "/")
		if len(parts) >= 2 {
			if id, perr := parseInt32(parts[len(parts)-2]); perr == nil && id > 0 {
				classID = id
			}
		}
	}

	// If SIX displays "Belum ada", there are no scheduled meetings yet.
	if col.Find(`span[class~="label-danger"]`).Length() > 0 {
		return classID, edunexID, teamsLink, nil, nil
	}

	ul := col.Find("ul")
	if ul.Length() != 1 {
		return 0, nil, "", nil, fmt.Errorf("elemen <ul> jadwal diharapkan 1, didapat %d", ul.Length())
	}

	if classID == 0 {
		if divID, ok := ul.Find(`div[class~="collapse"]`).Attr("id"); ok {
			if _, rawID, found := strings.Cut(divID, "_"); found {
				if id, perr := parseInt32(rawID); perr == nil && id > 0 {
					classID = id
				}
			}
		}
	}
	if classID == 0 {
		return 0, nil, "", nil, errors.New("tidak dapat menentukan ID kelas SIX dari tautan Teams maupun collapse div")
	}

	ul.Find("li").EachWithBreak(func(idx int, li *goquery.Selection) bool {
		if goquery.NodeName(li.Contents().First()) != "#text" {
			return true
		}
		sched, serr := parseScheduleItem(li.Text())
		if serr != nil {
			err = fmt.Errorf("jadwal ke-%d: %w", idx, serr)
			return false
		}
		schedules = append(schedules, sched)
		return true
	})
	if err != nil {
		return 0, nil, "", nil, err
	}
	return classID, edunexID, teamsLink, schedules, nil
}

func (s *Scraper) resolveEdunexClassID(ctx context.Context, u *url.URL) *int32 {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 {
		return nil
	}
	classCtx := parts[len(parts)-1]
	semsCtx := parts[len(parts)-3]

	subCode, classNumStr, ok := strings.Cut(classCtx, "-")
	if !ok {
		return nil
	}
	classNum, err := parseInt32(classNumStr)
	if err != nil {
		return nil
	}

	cached, err := s.db.Queries.GetSixEdunexCache(ctx, store.GetSixEdunexCacheParams{
		SemsCtx:     semsCtx,
		SubjectCode: subCode,
		ClassNumber: classNum,
	})
	if err == nil {
		// Return cached ID immediately; retry NULL entries once older than 24h.
		if cached.ClassID != nil || time.Since(cached.CachedAt) < edunexNullRetryTTL {
			return cached.ClassID
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil
	}

	var resolved *int32
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err == nil {
		req.Header.Set("User-Agent", platform.UserAgent)
		if resp, derr := s.edunexHTTP.Do(req); derr == nil {
			defer resp.Body.Close()
			if resp.StatusCode < 400 && resp.Request != nil && resp.Request.URL != nil {
				rParts := strings.Split(strings.Trim(resp.Request.URL.Path, "/"), "/")
				if len(rParts) >= 2 {
					if id, perr := parseInt32(rParts[len(rParts)-2]); perr == nil && id > 0 {
						resolved = &id
					}
				}
			}
		}
	}

	// Upsert uses COALESCE(EXCLUDED.class_id, six_edunex_cache.class_id) so a
	// transient timeout never clobbers a previously known ID.
	_ = s.db.Queries.UpsertSixEdunexCache(ctx, store.UpsertSixEdunexCacheParams{
		SemsCtx:     semsCtx,
		SubjectCode: subCode,
		ClassNumber: classNum,
		ClassID:     resolved,
	})
	return resolved
}

func parseSemesterLabel(raw string) (year, term int32, err error) {
	termPart, yearPart, ok := strings.Cut(raw, "-")
	if !ok {
		return 0, 0, fmt.Errorf("format label semester tidak dikenal: %q", raw)
	}
	termStr := strings.TrimSpace(strings.ReplaceAll(termPart, "Semester", ""))
	termVal, err := parseInt32(termStr)
	if err != nil {
		return 0, 0, fmt.Errorf("parse nomor semester %q: %w", termStr, err)
	}
	yearStart, _, ok := strings.Cut(strings.TrimSpace(yearPart), "/")
	if !ok {
		return 0, 0, fmt.Errorf("format tahun semester tidak dikenal: %q", yearPart)
	}
	yearVal, err := parseInt32(strings.TrimSpace(yearStart))
	if err != nil {
		return 0, 0, fmt.Errorf("parse tahun semester %q: %w", yearStart, err)
	}
	return yearVal, termVal, nil
}

func parseMajorsFromDropdown(page *goquery.Selection) ([]ScrapedMajor, error) {
	var (
		majors []ScrapedMajor
		err    error
	)
	page.Find("#prodi optgroup").EachWithBreak(func(i int, g *goquery.Selection) bool {
		faculty, ok := g.Attr("label")
		if !ok {
			err = fmt.Errorf("label optgroup ke-%d tidak ditemukan", i)
			return false
		}
		faculty = strings.TrimSpace(faculty)
		g.Find("option").Each(func(_ int, o *goquery.Selection) {
			val, ok := o.Attr("value")
			if !ok {
				return
			}
			id, perr := parseInt32(strings.TrimSpace(val))
			if perr != nil || id <= 0 {
				return
			}
			_, name, found := strings.Cut(o.Text(), " - ")
			if !found {
				name = o.Text()
			}
			majors = append(majors, ScrapedMajor{
				ID:      id,
				Name:    strings.TrimSpace(name),
				Faculty: faculty,
			})
		})
		return true
	})
	return majors, err
}

func parseConstraintsColumn(col *goquery.Selection) ClassConstraints {
	var c ClassConstraints
	col.Find("p").Each(func(_ int, p *goquery.Selection) {
		children := p.Contents()
		first := strings.TrimSpace(children.First().Text())
		if !strings.HasPrefix(strings.ToLower(first), "batasan:") {
			children.Each(func(_ int, node *goquery.Selection) {
				if goquery.NodeName(node) == "#text" {
					if t := strings.TrimSpace(node.Text()); t != "" {
						c.Others = append(c.Others, t)
					}
				}
			})
			return
		}

		for i, node := range children.EachIter() {
			if i == 0 || goquery.NodeName(node) != "#text" {
				continue
			}
			data := strings.TrimSpace(node.Text())
			if data == "" {
				continue
			}
			switch {
			case slices.Contains(knownFaculties, data):
				c.Faculties = append(c.Faculties, data)
			case strings.HasPrefix(data, "Strata"):
				for _, part := range splitTrim(strings.TrimPrefix(data, "Strata"), "/") {
					if v, ok := normalizeStrata(part); ok {
						c.Stratas = append(c.Stratas, v)
					} else if part != "" {
						c.Others = append(c.Others, data)
					}
				}
			case strings.HasPrefix(data, "Kampus"):
				for _, part := range splitTrim(strings.TrimPrefix(data, "Kampus"), "/") {
					if v, ok := normalizeCampus(part); ok {
						c.Campuses = append(c.Campuses, v)
					} else if part != "" {
						c.Others = append(c.Others, data)
					}
				}
			case strings.HasPrefix(data, "Prodi"):
				for _, part := range splitTrim(strings.TrimPrefix(data, "Prodi"), "/") {
					if part != "" {
						c.Majors = append(c.Majors, parseMajorConstraint(part))
					}
				}
			case strings.HasPrefix(data, "Semester"):
				for _, part := range splitTrim(strings.TrimPrefix(data, "Semester"), "/") {
					if n, err := parseInt32(part); err == nil {
						c.Semesters = append(c.Semesters, n)
					} else if part != "" {
						c.Others = append(c.Others, data)
					}
				}
			case strings.ContainsRune(data, '/'):
				parts := splitTrim(data, "/")
				allFac := len(parts) > 0
				for _, p := range parts {
					if !slices.Contains(knownFaculties, p) {
						allFac = false
						break
					}
				}
				if allFac {
					c.Faculties = append(c.Faculties, parts...)
				} else {
					c.Others = append(c.Others, data)
				}
			default:
				// Preserve unrecognized constraints in Others instead of aborting the scrape.
				c.Others = append(c.Others, data)
			}
		}
	})
	return c
}

func parseMajorConstraint(raw string) MajorConstraint {
	clean := strings.TrimSpace(strings.ReplaceAll(raw, "\u00A0", " "))
	idStr, addon, _ := strings.Cut(clean, " ")
	if id, err := parseInt32(idStr); err == nil && id > 0 {
		return MajorConstraint{MajorID: id, Addon: strings.TrimSpace(addon)}
	}
	return MajorConstraint{Addon: clean}
}

func parseScheduleItem(raw string) (ScrapedSchedule, error) {
	parts := strings.SplitN(strings.TrimSpace(raw), "/\n", 6)
	if len(parts) != 6 {
		return ScrapedSchedule{}, fmt.Errorf("format jadwal tidak sesuai (%d bagian, harus 6)", len(parts))
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}

	times := splitTrim(parts[2], "-")
	if len(times) != 2 {
		return ScrapedSchedule{}, fmt.Errorf("format jam tidak valid: %q", parts[2])
	}
	startsAt, err := parseIndonesianDateTime(parts[1], times[0])
	if err != nil {
		return ScrapedSchedule{}, fmt.Errorf("parse waktu mulai: %w", err)
	}
	endsAt, err := parseIndonesianDateTime(parts[1], times[1])
	if err != nil {
		return ScrapedSchedule{}, fmt.Errorf("parse waktu selesai: %w", err)
	}

	rawRooms := splitTrim(parts[3], "\n")
	var rooms []string
	for _, r := range rawRooms {
		if r != "" && r != "-" {
			rooms = append(rooms, r)
		}
	}
	rooms = sortedUniqueStrings(rooms)

	activity, err := normalizeActivity(parts[4])
	if err != nil {
		return ScrapedSchedule{}, err
	}
	method, err := normalizeMethod(parts[5])
	if err != nil {
		return ScrapedSchedule{}, err
	}

	return ScrapedSchedule{
		StartsAt: startsAt,
		EndsAt:   endsAt,
		Activity: activity,
		Method:   method,
		Rooms:    rooms,
	}, nil
}

func parseIndonesianDateTime(dateStr, timeStr string) (time.Time, error) {
	d := strings.ToLower(dateStr)
	repl := strings.NewReplacer(
		"mei", "may",
		"agu", "aug",
		"okt", "oct",
		"des", "dec",
	)
	d = repl.Replace(d)
	t := strings.ReplaceAll(timeStr, ".", ":")
	return time.Parse("2 Jan 2006 15:04 -0700", fmt.Sprintf("%s %s +0700", d, t))
}

func normalizeStrata(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "s1", "strata s1":
		return "S1", true
	case "s2", "strata s2":
		return "S2", true
	case "s3", "strata s3":
		return "S3", true
	case "pr", "strata pr":
		return "PR", true
	default:
		return "", false
	}
}

func normalizeCampus(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "jatinangor":
		return "JATINANGOR", true
	case "ganesha":
		return "GANESHA", true
	case "cirebon":
		return "CIREBON", true
	case "jakarta":
		return "JAKARTA", true
	default:
		return "", false
	}
}

func normalizeActivity(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "kuliah":
		return "LECTURE", nil
	case "tutorial":
		return "TUTORIAL", nil
	case "praktikum":
		return "LAB_WORK", nil
	case "kuis":
		return "QUIZ", nil
	case "uts":
		return "MIDTERM", nil
	case "uas":
		return "FINAL", nil
	default:
		return "", fmt.Errorf("aktivitas jadwal tidak dikenal: %q", s)
	}
}

func normalizeMethod(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "tatap muka":
		return "IN_PERSON", nil
	case "online / e-learning":
		return "ONLINE", nil
	case "hybrid":
		return "HYBRID", nil
	default:
		return "", fmt.Errorf("metode jadwal tidak dikenal: %q", s)
	}
}

func splitTrim(s, sep string) []string {
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	cp := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			cp = append(cp, t)
		}
	}
	sort.Strings(cp)
	return slices.Compact(cp)
}

func parseInt32(s string) (int32, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	if err != nil {
		return 0, err
	}
	return int32(v), nil
}
