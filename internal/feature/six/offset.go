package six

import (
	"fmt"
	"math"
)

// MaxOffsetMinutes caps class reminders to +/- 1 week (10,080 minutes).
const MaxOffsetMinutes = 10080

// ParseOffset parses a SIX reminder offset such as "-15m", "+1h30m", "^-10",
// "^" (exact end), or "0" (exact start).
//
// Supported syntax:
//   - Optional leading '^' anchors the reminder to class end time (default: start).
//   - Optional '+' or '-' sign (default: '+').
//   - Plain integer minutes (e.g. "-10") OR ordered d/h/m units (e.g. "1d2h30m").
func ParseOffset(raw string) (offsetMinutes int, anchorAtEnd bool, err error) {
	if raw == "" {
		return 0, false, nil
	}

	s := raw
	if s[0] == '^' {
		anchorAtEnd = true
		s = s[1:]
		if s == "" {
			return 0, true, nil
		}
	}

	negative := false
	if s[0] == '+' || s[0] == '-' {
		negative = s[0] == '-'
		s = s[1:]
		if s == "" {
			return 0, false, fmt.Errorf("angka offset tidak ditemukan setelah tanda %q", raw[len(raw)-1])
		}
	}

	var (
		total    int
		curNum   int
		hasNum   bool
		lastRank int // 0=none, 1=d, 2=h, 3=m
	)

	for i := range len(s) {
		ch := s[i]
		if ch >= '0' && ch <= '9' {
			digit := int(ch - '0')
			if curNum > (math.MaxInt32-digit)/10 {
				return 0, false, fmt.Errorf("nilai offset terlalu besar")
			}
			curNum = curNum*10 + digit
			hasNum = true
			continue
		}

		var mult, rank int
		switch ch {
		case 'd':
			mult, rank = 1440, 1
		case 'h':
			mult, rank = 60, 2
		case 'm':
			mult, rank = 1, 3
		default:
			return 0, false, fmt.Errorf("karakter tidak didukung: %q", ch)
		}

		if !hasNum {
			return 0, false, fmt.Errorf("unit %q ditemukan tanpa angka di depannya", ch)
		}
		if rank <= lastRank {
			return 0, false, fmt.Errorf("urutan unit %q tidak valid atau duplikat (harus d -> h -> m)", ch)
		}

		if curNum > MaxOffsetMinutes || curNum*mult > MaxOffsetMinutes || total+curNum*mult > MaxOffsetMinutes {
			return 0, false, fmt.Errorf("nilai offset melebihi batas maksimum 1 pekan (%d menit)", MaxOffsetMinutes)
		}
		total += curNum * mult
		curNum = 0
		hasNum = false
		lastRank = rank
	}

	if hasNum {
		if lastRank != 0 {
			return 0, false, fmt.Errorf("angka terakhir tidak memiliki satuan (m/h/d)")
		}
		if curNum > MaxOffsetMinutes {
			return 0, false, fmt.Errorf("nilai offset melebihi batas maksimum 1 pekan (%d menit)", MaxOffsetMinutes)
		}
		total = curNum
	}

	if negative {
		total = -total
	}
	return total, anchorAtEnd, nil
}
