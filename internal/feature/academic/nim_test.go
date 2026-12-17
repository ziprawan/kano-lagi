package academic

import (
	"reflect"
	"testing"
)

func TestFindLowerUpperNIM(t *testing.T) {
	tests := []struct {
		name      string
		left      string
		right     string
		wantLower int32
		wantUpper int32
		wantOK    bool
	}{
		{name: "single 8-digit exact", left: "13524001", wantLower: 13524001, wantUpper: 13524001, wantOK: true},
		{name: "single prefix", left: "13524", wantLower: 13524000, wantUpper: 13524999, wantOK: true},
		{name: "single 1-digit prefix", left: "1", wantLower: 10000000, wantUpper: 19999999, wantOK: true},
		{name: "all-9 single digit prefix", left: "9", wantLower: 90000000, wantUpper: 99999999, wantOK: true},
		{name: "all-9 two-digit prefix", left: "99", wantLower: 99000000, wantUpper: 99999999, wantOK: true},
		{name: "all-9 exact 8-digit", left: "99999999", wantLower: 99999999, wantUpper: 99999999, wantOK: true},
		{name: "over 8 digits truncated", left: "1352400199", wantLower: 13524001, wantUpper: 13524001, wantOK: true},
		{name: "explicit inclusive range", left: "10124001", right: "10124005", wantLower: 10124001, wantUpper: 10124005, wantOK: true},
		{name: "reversed range swapped", left: "10124050", right: "10124001", wantLower: 10124001, wantUpper: 10124050, wantOK: true},
		{name: "short right suffix inherits left prefix", left: "10120", right: "4", wantLower: 10120000, wantUpper: 10124000, wantOK: true},
		{name: "short left padded with zeros", left: "1", right: "20", wantLower: 10000000, wantUpper: 20000000, wantOK: true},
		{name: "huge digits truncated safely", left: "99999999999999999999999", wantLower: 99999999, wantUpper: 99999999, wantOK: true},
		{name: "zero rejected", left: "0", wantOK: false},
		{name: "non-numeric rejected", left: "abc", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var lower, upper int32
			var ok bool
			if tc.right != "" {
				lower, upper, ok = findLowerUpperNIM(tc.left, tc.right)
			} else {
				lower, upper, ok = findLowerUpperNIM(tc.left)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if lower != tc.wantLower || upper != tc.wantUpper {
				t.Fatalf("got [%d, %d], want [%d, %d]", lower, upper, tc.wantLower, tc.wantUpper)
			}
		})
	}
}

func TestParseNIMQueries(t *testing.T) {
	got := parseNIMQueries([]string{"10124001-10124005", "Al-Farabi", "13524", "Budi", "Santoso"})
	want := []nimSearchQuery{
		{isNIM: true, lower: 10124001, upper: 10124005},
		{isNIM: false, name: "Al-Farabi"},
		{isNIM: true, lower: 13524000, upper: 13524999},
		{isNIM: false, name: "Budi Santoso"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
