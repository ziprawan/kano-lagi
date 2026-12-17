package six

import (
	"errors"
	"testing"
	"time"
)

func int32Ptr(v int32) *int32 { return &v }

func TestComputeDiff_IdempotentAndRoomChanges(t *testing.T) {
	t1 := time.Date(2026, 9, 1, 7, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)

	baseConstraints := ClassConstraints{
		Faculties: []string{"STEI", "FTI"},
		Campuses:  []string{"GANESHA"},
	}

	existing := []ExistingClass{
		{
			ID:          1001,
			SubjectID:   40001,
			SubjectCode: "IF2110",
			SubjectName: "Algoritma",
			MajorID:     135,
			ClassNumber: 1,
			Quota:       int32Ptr(50),
			Lecturers:   []string{"Dosen B", "Dosen A"},
			Constraints: baseConstraints.CanonicalJSON(),
			IsActive:    true,
			Schedules: []ExistingSchedule{
				{ID: 1, StartsAt: t1, EndsAt: t2, Activity: "LECTURE", Method: "IN_PERSON", Rooms: []string{"7602"}},
			},
		},
	}

	// 1. Identical scrape (with unsorted lecturers/faculties) must produce zero diff.
	sameScrape := ScrapedSemester{
		Year: 2026, Term: 1,
		Classes: []ScrapedClass{
			{
				ID:          1001,
				SubjectID:   40001,
				SubjectCode: "IF2110",
				SubjectName: "Algoritma",
				MajorID:     135,
				ClassNumber: 1,
				Quota:       int32Ptr(50),
				Lecturers:   []string{"Dosen A", "Dosen B"},
				Constraints: ClassConstraints{Faculties: []string{"FTI", "STEI"}, Campuses: []string{"GANESHA"}},
				Schedules: []ScrapedSchedule{
					{StartsAt: t1, EndsAt: t2, Activity: "LECTURE", Method: "IN_PERSON", Rooms: []string{"7602"}},
				},
			},
		},
	}
	diff0 := ComputeDiff(existing, sameScrape)
	if len(diff0.AddedClasses) != 0 || len(diff0.ModifiedClasses) != 0 || len(diff0.RemovedClasses) != 0 {
		t.Fatalf("expected no-op diff, got added=%d mod=%d rem=%d",
			len(diff0.AddedClasses), len(diff0.ModifiedClasses), len(diff0.RemovedClasses))
	}

	// 2. Room change on existing schedule must be detected (previously dead in legacy).
	roomChanged := sameScrape
	roomChanged.Classes = []ScrapedClass{sameScrape.Classes[0]}
	roomChanged.Classes[0].Schedules = []ScrapedSchedule{
		{StartsAt: t1, EndsAt: t2, Activity: "LECTURE", Method: "IN_PERSON", Rooms: []string{"7606", "7607"}},
	}
	diff1 := ComputeDiff(existing, roomChanged)
	if len(diff1.ModifiedClasses) != 1 {
		t.Fatalf("expected 1 modified class, got %d", len(diff1.ModifiedClasses))
	}
	if len(diff1.ModifiedClasses[0].RoomChanges) != 1 {
		t.Fatalf("expected 1 room change, got %d", len(diff1.ModifiedClasses[0].RoomChanges))
	}
	if got := diff1.ModifiedClasses[0].RoomChanges[0].NewRooms; len(got) != 2 || got[0] != "7606" || got[1] != "7607" {
		t.Fatalf("unexpected NewRooms: %#v", got)
	}
}

func TestCheckMassRemovalGuard(t *testing.T) {
	existing := make([]ExistingClass, 20)
	for i := range existing {
		existing[i] = ExistingClass{ID: int32(i + 1), IsActive: true}
	}

	// Scraped only 10 of 20 classes -> 50% removed -> must trigger ErrMassRemoval.
	scraped := ScrapedSemester{Year: 2026, Term: 1}
	for i := range 10 {
		scraped.Classes = append(scraped.Classes, ScrapedClass{ID: int32(i + 1)})
	}

	diff := ComputeDiff(existing, scraped)
	if len(diff.RemovedClasses) != 10 {
		t.Fatalf("expected 10 removed classes, got %d", len(diff.RemovedClasses))
	}
	if err := CheckMassRemoval(diff, false); !errors.Is(err, ErrMassRemoval) {
		t.Fatalf("expected ErrMassRemoval, got %v", err)
	}
	if err := CheckMassRemoval(diff, true); err != nil {
		t.Fatalf("expected force=true to bypass guard, got %v", err)
	}
}
