package platform

import (
	"fmt"
	"sync"
	"time"
)

var (
	jakartaOnce sync.Once
	jakartaLoc  *time.Location
)

// Jakarta returns the cached Asia/Jakarta (WIB, UTC+7) timezone location,
// falling back to a fixed UTC+7 zone if tzdata is missing on the host.
func Jakarta() *time.Location {
	jakartaOnce.Do(func() {
		loc, err := time.LoadLocation("Asia/Jakarta")
		if err != nil {
			loc = time.FixedZone("WIB", 7*3600)
		}
		jakartaLoc = loc
	})
	return jakartaLoc
}

// TodayDate converts now into the Asia/Jakarta calendar date represented as
// midnight UTC, matching how pgx encodes PostgreSQL DATE columns.
func TodayDate(now time.Time) time.Time {
	t := now.In(Jakarta())
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// SameDate compares two calendar dates by year, month, and day.
func SameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// FormatUntilMidnight returns the remaining time until the next 00:00 WIB
// formatted in Indonesian (e.g. "3 jam 12 menit").
func FormatUntilMidnight(now time.Time) string {
	t := now.In(Jakarta())
	nextMidnight := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, Jakarta())
	diff := nextMidnight.Sub(t)
	if diff < 0 {
		diff = 0
	}
	hours := int(diff.Hours())
	minutes := int(diff.Minutes()) % 60
	return fmt.Sprintf("%d jam %d menit", hours, minutes)
}
