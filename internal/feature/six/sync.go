package six

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"kano/internal/store"
)

var (
	ErrSyncInProgress = errors.New("sinkronisasi SIX sedang berlangsung")
	ErrMassRemoval    = errors.New("lebih dari 30% kelas aktif akan dinonaktifkan; jalankan dengan --force jika memang benar")
)

// ExistingClass is a lightweight semester-scoped DB snapshot fed into ComputeDiff.
type ExistingClass struct {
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
	Constraints   json.RawMessage
	IsActive      bool
	Schedules     []ExistingSchedule
}

type ExistingSchedule struct {
	ID       int64
	StartsAt time.Time
	EndsAt   time.Time
	Activity string
	Method   string
	Rooms    []string
}

type scheduleKey struct {
	startsUnix int64
	endsUnix   int64
	activity   string
	method     string
}

func makeScheduleKey(starts, ends time.Time, activity, method string) scheduleKey {
	return scheduleKey{
		startsUnix: starts.UTC().Unix(),
		endsUnix:   ends.UTC().Unix(),
		activity:   activity,
		method:     method,
	}
}

type ScheduleRoomChange struct {
	Schedule ScrapedSchedule
	OldRooms []string
	NewRooms []string
}

// ClassChange describes every concrete change on an existing class for follower notifications.
type ClassChange struct {
	Class            ScrapedClass
	Reactivated      bool
	QuotaChanged     bool
	OldQuota         *int32
	EdunexChanged    bool
	TeamsChanged     bool
	MajorChanged     bool
	LecturersChanged bool
	OldLecturers     []string
	ConstraintsDiff  bool
	AddedSchedules   []ScrapedSchedule
	RemovedSchedules []ExistingSchedule
	RoomChanges      []ScheduleRoomChange
}

func (c ClassChange) HasChanges() bool {
	return c.Reactivated || c.QuotaChanged || c.EdunexChanged || c.TeamsChanged ||
		c.MajorChanged || c.LecturersChanged || c.ConstraintsDiff ||
		len(c.AddedSchedules) > 0 || len(c.RemovedSchedules) > 0 || len(c.RoomChanges) > 0
}

// SemesterDiff is the pure in-memory diff between existing DB state and a scrape.
type SemesterDiff struct {
	Year                int32
	Term                int32
	ExistingActiveCount int
	Majors              []ScrapedMajor
	Subjects            []ScrapedSubject
	AddedClasses        []ScrapedClass
	ModifiedClasses     []ClassChange
	RemovedClasses      []ExistingClass // Active in DB, absent from scrape -> set is_active=false.
}

// SyncReport summarizes what Service.Sync applied across active semesters.
type SyncReport struct {
	Semesters       []SemesterDiff
	AddedClasses    int
	ModifiedClasses int
	RemovedClasses  int
}

// ComputeDiff compares existing classes for ONE semester against scraped data.
// It performs zero database calls so it is trivial to unit-test.
func ComputeDiff(existing []ExistingClass, scraped ScrapedSemester) SemesterDiff {
	diff := SemesterDiff{
		Year:     scraped.Year,
		Term:     scraped.Term,
		Majors:   scraped.Majors,
		Subjects: scraped.Subjects,
	}

	existingByID := make(map[int32]ExistingClass, len(existing))
	for _, ex := range existing {
		existingByID[ex.ID] = ex
		if ex.IsActive {
			diff.ExistingActiveCount++
		}
	}

	seenScraped := make(map[int32]struct{}, len(scraped.Classes))
	for _, sc := range scraped.Classes {
		seenScraped[sc.ID] = struct{}{}
		ex, exists := existingByID[sc.ID]
		if !exists {
			diff.AddedClasses = append(diff.AddedClasses, sc)
			continue
		}

		change := diffClass(ex, sc)
		if change.HasChanges() {
			diff.ModifiedClasses = append(diff.ModifiedClasses, change)
		}
	}

	for _, ex := range existing {
		if !ex.IsActive {
			continue
		}
		if _, stillThere := seenScraped[ex.ID]; !stillThere {
			diff.RemovedClasses = append(diff.RemovedClasses, ex)
		}
	}

	return diff
}

func diffClass(ex ExistingClass, sc ScrapedClass) ClassChange {
	ch := ClassChange{
		Class:       sc,
		Reactivated: !ex.IsActive,
	}

	if !equalInt32Ptr(ex.Quota, sc.Quota) {
		ch.QuotaChanged = true
		ch.OldQuota = ex.Quota
	}
	if !equalInt32Ptr(ex.EdunexClassID, sc.EdunexClassID) {
		ch.EdunexChanged = true
	}
	if ex.TeamsLink != sc.TeamsLink {
		ch.TeamsChanged = true
	}
	if ex.MajorID != sc.MajorID {
		ch.MajorChanged = true
	}

	oldLect := sortedUniqueStrings(ex.Lecturers)
	newLect := sortedUniqueStrings(sc.Lecturers)
	if !slices.Equal(oldLect, newLect) {
		ch.LecturersChanged = true
		ch.OldLecturers = oldLect
	}

	oldConst := normalizeRawJSON(ex.Constraints)
	newConst := sc.Constraints.CanonicalJSON()
	if !bytes.Equal(oldConst, newConst) {
		ch.ConstraintsDiff = true
	}

	// Compare schedules by natural key (starts_at, ends_at, activity, method)
	// and detect room changes on matching schedules.
	exSchedMap := make(map[scheduleKey]ExistingSchedule, len(ex.Schedules))
	for _, es := range ex.Schedules {
		exSchedMap[makeScheduleKey(es.StartsAt, es.EndsAt, es.Activity, es.Method)] = es
	}
	seenSched := make(map[scheduleKey]struct{}, len(sc.Schedules))
	for _, ss := range sc.Schedules {
		k := makeScheduleKey(ss.StartsAt, ss.EndsAt, ss.Activity, ss.Method)
		seenSched[k] = struct{}{}
		es, ok := exSchedMap[k]
		if !ok {
			ch.AddedSchedules = append(ch.AddedSchedules, ss)
			continue
		}
		oldRooms := sortedUniqueStrings(es.Rooms)
		newRooms := sortedUniqueStrings(ss.Rooms)
		if !slices.Equal(oldRooms, newRooms) {
			ch.RoomChanges = append(ch.RoomChanges, ScheduleRoomChange{
				Schedule: ss,
				OldRooms: oldRooms,
				NewRooms: newRooms,
			})
		}
	}
	for k, es := range exSchedMap {
		if _, ok := seenSched[k]; !ok {
			ch.RemovedSchedules = append(ch.RemovedSchedules, es)
		}
	}

	return ch
}

// CheckMassRemoval guards against partial SIX outages deactivating a large
// fraction of active classes in a single run.
func CheckMassRemoval(diff SemesterDiff, force bool) error {
	if force || diff.ExistingActiveCount <= 10 {
		return nil
	}
	if len(diff.RemovedClasses)*100/diff.ExistingActiveCount > 30 {
		return fmt.Errorf("%w (%d/%d kelas aktif pada semester %d-%d)",
			ErrMassRemoval, len(diff.RemovedClasses), diff.ExistingActiveCount, diff.Year, diff.Term)
	}
	return nil
}

// ApplyDiff persists a SemesterDiff inside a single PostgreSQL transaction.
func ApplyDiff(ctx context.Context, db *store.DB, semesterID int32, diff SemesterDiff, force bool) error {
	if err := CheckMassRemoval(diff, force); err != nil {
		return err
	}

	return db.WithTx(ctx, func(q *store.Queries) error {
		for _, m := range diff.Majors {
			if err := q.UpsertSixMajor(ctx, store.UpsertSixMajorParams{
				ID:      m.ID,
				Name:    m.Name,
				Faculty: m.Faculty,
			}); err != nil {
				return fmt.Errorf("upsert prodi %d: %w", m.ID, err)
			}
		}

		for _, sub := range diff.Subjects {
			if err := q.UpsertSixSubject(ctx, store.UpsertSixSubjectParams{
				ID:            sub.ID,
				Code:          sub.Code,
				Name:          sub.Name,
				Sks:           sub.SKS,
				Category:      nil,
				CurriculaYear: sub.CurriculaYear,
			}); err != nil {
				return fmt.Errorf("upsert matkul %s: %w", sub.Code, err)
			}
		}

		for _, cls := range diff.AddedClasses {
			if err := q.UpsertSixSubjectClass(ctx, store.UpsertSixSubjectClassParams{
				ID:            cls.ID,
				SemesterID:    semesterID,
				SubjectID:     cls.SubjectID,
				MajorID:       cls.MajorID,
				ClassNumber:   cls.ClassNumber,
				Quota:         cls.Quota,
				EdunexClassID: cls.EdunexClassID,
				TeamsLink:     cls.TeamsLink,
				Lecturers:     sortedUniqueStrings(cls.Lecturers),
				Constraints:   cls.Constraints.CanonicalJSON(),
			}); err != nil {
				return fmt.Errorf("insert kelas %d: %w", cls.ID, err)
			}
			for _, sc := range cls.Schedules {
				if err := q.UpsertSixClassSchedule(ctx, store.UpsertSixClassScheduleParams{
					SubjectClassID: cls.ID,
					StartsAt:       sc.StartsAt,
					EndsAt:         sc.EndsAt,
					Activity:       sc.Activity,
					Method:         sc.Method,
					Rooms:          sortedUniqueStrings(sc.Rooms),
				}); err != nil {
					return fmt.Errorf("insert jadwal kelas %d: %w", cls.ID, err)
				}
			}
		}

		for _, mod := range diff.ModifiedClasses {
			cls := mod.Class
			if err := q.UpsertSixSubjectClass(ctx, store.UpsertSixSubjectClassParams{
				ID:            cls.ID,
				SemesterID:    semesterID,
				SubjectID:     cls.SubjectID,
				MajorID:       cls.MajorID,
				ClassNumber:   cls.ClassNumber,
				Quota:         cls.Quota,
				EdunexClassID: cls.EdunexClassID,
				TeamsLink:     cls.TeamsLink,
				Lecturers:     sortedUniqueStrings(cls.Lecturers),
				Constraints:   cls.Constraints.CanonicalJSON(),
			}); err != nil {
				return fmt.Errorf("update kelas %d: %w", cls.ID, err)
			}

			if len(mod.RemovedSchedules) > 0 {
				delIDs := make([]int64, len(mod.RemovedSchedules))
				for i, rs := range mod.RemovedSchedules {
					delIDs[i] = rs.ID
				}
				if err := q.DeleteSixClassSchedules(ctx, delIDs); err != nil {
					return fmt.Errorf("hapus jadwal lama kelas %d: %w", cls.ID, err)
				}
			}
			for _, sc := range mod.AddedSchedules {
				if err := q.UpsertSixClassSchedule(ctx, store.UpsertSixClassScheduleParams{
					SubjectClassID: cls.ID,
					StartsAt:       sc.StartsAt,
					EndsAt:         sc.EndsAt,
					Activity:       sc.Activity,
					Method:         sc.Method,
					Rooms:          sortedUniqueStrings(sc.Rooms),
				}); err != nil {
					return fmt.Errorf("tambah jadwal kelas %d: %w", cls.ID, err)
				}
			}
			for _, rc := range mod.RoomChanges {
				sc := rc.Schedule
				if err := q.UpsertSixClassSchedule(ctx, store.UpsertSixClassScheduleParams{
					SubjectClassID: cls.ID,
					StartsAt:       sc.StartsAt,
					EndsAt:         sc.EndsAt,
					Activity:       sc.Activity,
					Method:         sc.Method,
					Rooms:          sortedUniqueStrings(sc.Rooms),
				}); err != nil {
					return fmt.Errorf("update ruang jadwal kelas %d: %w", cls.ID, err)
				}
			}
		}

		// Mark removed classes inactive instead of hard-deleting them so user
		// followers and reminders are preserved safely.
		if len(diff.RemovedClasses) > 0 {
			ids := make([]int32, len(diff.RemovedClasses))
			for i, rc := range diff.RemovedClasses {
				ids[i] = rc.ID
			}
			if err := q.DeactivateSixSubjectClasses(ctx, ids); err != nil {
				return fmt.Errorf("nonaktifkan kelas hilang: %w", err)
			}
		}

		return nil
	})
}

// Service coordinates SIX scraping, diffing, DB syncing, and notifications.
type Service struct {
	db      *store.DB
	fetcher *Fetcher
	scraper *Scraper
	log     *slog.Logger

	syncMu sync.Mutex
}

func NewService(db *store.DB, log *slog.Logger) *Service {
	f := NewFetcher(db, log)
	return &Service{
		db:      db,
		fetcher: f,
		scraper: NewScraper(f, db, log),
		log:     log.With("component", "six"),
	}
}

func (s *Service) Fetcher() *Fetcher { return s.fetcher }

// Sync runs a single-flight scrape -> pure diff -> transactional apply across
// all active SIX semesters.
func (s *Service) Sync(ctx context.Context, force bool) (SyncReport, error) {
	if !s.syncMu.TryLock() {
		return SyncReport{}, ErrSyncInProgress
	}
	defer s.syncMu.Unlock()

	subjectRows, err := s.db.Queries.ListSixSubjectMap(ctx)
	if err != nil {
		return SyncReport{}, fmt.Errorf("muat six_subject_map: %w", err)
	}
	subjectMap := make(map[string]int32, len(subjectRows))
	for _, row := range subjectRows {
		subjectMap[row.Code] = row.SubjectID
	}

	scrapedSems, _, err := s.scraper.ScrapeActiveSemesters(ctx, subjectMap)
	if err != nil {
		return SyncReport{}, err
	}

	var report SyncReport
	for _, scSem := range scrapedSems {
		semRow, err := s.db.Queries.UpsertSixSemester(ctx, store.UpsertSixSemesterParams{
			Year: scSem.Year,
			Term: scSem.Term,
		})
		if err != nil {
			return report, fmt.Errorf("upsert semester %d-%d: %w", scSem.Year, scSem.Term, err)
		}

		existing, err := s.loadExistingSemesterClasses(ctx, semRow.ID)
		if err != nil {
			return report, err
		}

		diff := ComputeDiff(existing, scSem)
		if err := ApplyDiff(ctx, s.db, semRow.ID, diff, force); err != nil {
			return report, err
		}

		report.Semesters = append(report.Semesters, diff)
		report.AddedClasses += len(diff.AddedClasses)
		report.ModifiedClasses += len(diff.ModifiedClasses)
		report.RemovedClasses += len(diff.RemovedClasses)
	}
	return report, nil
}

func (s *Service) loadExistingSemesterClasses(ctx context.Context, semesterID int32) ([]ExistingClass, error) {
	classRows, err := s.db.Queries.ListSixClassesBySemester(ctx, semesterID)
	if err != nil {
		return nil, fmt.Errorf("muat kelas semester %d: %w", semesterID, err)
	}
	schedRows, err := s.db.Queries.ListSixSchedulesBySemester(ctx, semesterID)
	if err != nil {
		return nil, fmt.Errorf("muat jadwal semester %d: %w", semesterID, err)
	}

	schedsByClass := make(map[int32][]ExistingSchedule)
	for _, sr := range schedRows {
		schedsByClass[sr.SubjectClassID] = append(schedsByClass[sr.SubjectClassID], ExistingSchedule{
			ID:       sr.ID,
			StartsAt: sr.StartsAt,
			EndsAt:   sr.EndsAt,
			Activity: sr.Activity,
			Method:   sr.Method,
			Rooms:    sr.Rooms,
		})
	}

	out := make([]ExistingClass, 0, len(classRows))
	for _, cr := range classRows {
		out = append(out, ExistingClass{
			ID:            cr.ID,
			SubjectID:     cr.SubjectID,
			SubjectCode:   cr.SubjectCode,
			SubjectName:   cr.SubjectName,
			MajorID:       cr.MajorID,
			ClassNumber:   cr.ClassNumber,
			Quota:         cr.Quota,
			EdunexClassID: cr.EdunexClassID,
			TeamsLink:     cr.TeamsLink,
			Lecturers:     cr.Lecturers,
			Constraints:   cr.Constraints,
			IsActive:      cr.IsActive,
			Schedules:     schedsByClass[cr.ID],
		})
	}
	return out, nil
}

func equalInt32Ptr(a, b *int32) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func normalizeRawJSON(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{}`)
	}
	var c ClassConstraints
	if err := json.Unmarshal(raw, &c); err != nil {
		return raw
	}
	return c.CanonicalJSON()
}
