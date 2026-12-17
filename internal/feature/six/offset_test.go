package six

import "testing"

func TestParseOffset(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantOffset int
		wantAnchor bool
		wantErr    bool
	}{
		{name: "end anchor hours and minutes", input: "^1h30m", wantOffset: 90, wantAnchor: true},
		{name: "end anchor explicit plus", input: "^+1h15m", wantOffset: 75, wantAnchor: true},
		{name: "end anchor negative minutes", input: "^-20m", wantOffset: -20, wantAnchor: true},
		{name: "end anchor exact", input: "^", wantOffset: 0, wantAnchor: true},
		{name: "start anchor exact zero", input: "0", wantOffset: 0, wantAnchor: false},
		{name: "start anchor negative plain", input: "-10", wantOffset: -10, wantAnchor: false},
		{name: "start anchor negative minutes", input: "-30m", wantOffset: -30, wantAnchor: false},
		{name: "days hours minutes", input: "2d12h20m", wantOffset: 2*1440 + 12*60 + 20, wantAnchor: false},
		{name: "exact max boundary", input: "7d", wantOffset: MaxOffsetMinutes, wantAnchor: false},
		{name: "exact min boundary", input: "-7d", wantOffset: -MaxOffsetMinutes, wantAnchor: false},
		{name: "empty", input: "", wantOffset: 0, wantAnchor: false},
		{name: "bare plus rejected", input: "+", wantErr: true},
		{name: "bare minus rejected", input: "-", wantErr: true},
		{name: "anchor plus rejected", input: "^+", wantErr: true},
		{name: "anchor minus rejected", input: "^-", wantErr: true},
		{name: "trailing zero after unit rejected", input: "1h0", wantErr: true},
		{name: "trailing number after unit rejected", input: "1h30", wantErr: true},
		{name: "invalid unit order m before h", input: "10m1h", wantErr: true},
		{name: "duplicate unit", input: "1h2h", wantErr: true},
		{name: "invalid char", input: "10s", wantErr: true},
		{name: "exceeds max", input: "8d", wantErr: true},
		{name: "huge overflow rejected", input: "999999999999999999999m", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, anchor, err := ParseOffset(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseOffset(%q) expected error, got (%d, %v)", tc.input, got, anchor)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseOffset(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.wantOffset || anchor != tc.wantAnchor {
				t.Fatalf("ParseOffset(%q) = (%d, %v), want (%d, %v)", tc.input, got, anchor, tc.wantOffset, tc.wantAnchor)
			}
		})
	}
}
