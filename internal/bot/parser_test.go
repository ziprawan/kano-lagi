package bot

import (
	"errors"
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	prefixes := []string{"/", "!", "."}

	tests := []struct {
		name      string
		input     string
		wantOK    bool
		wantErr   error
		wantCmd   string
		wantArgs  []string
		wantNamed map[string][]string
		wantRaw   string
	}{
		{
			name:   "plain text ignored",
			input:  "1 + 1 = 2",
			wantOK: false,
		},
		{
			name:   "ellipsis ignored",
			input:  "...",
			wantOK: false,
		},
		{
			name:   "space after prefix ignored",
			input:  ". ping",
			wantOK: false,
		},
		{
			name:      "case insensitive command with named and positional args",
			input:     `.STK name="My Pack" Publisher`,
			wantOK:    true,
			wantCmd:   "stk",
			wantArgs:  []string{"Publisher"},
			wantNamed: map[string][]string{"name": {"My Pack"}},
			wantRaw:   `name="My Pack" Publisher`,
		},
		{
			name:      "mid-word apostrophe stays intact",
			input:     ".confess don't stop believing",
			wantOK:    true,
			wantCmd:   "confess",
			wantArgs:  []string{"don't", "stop", "believing"},
			wantNamed: map[string][]string{},
			wantRaw:   "don't stop believing",
		},
		{
			name:      "URL with query string stays positional",
			input:     ".redirect https://example.com/path?a=1&b=2",
			wantOK:    true,
			wantCmd:   "redirect",
			wantArgs:  []string{"https://example.com/path?a=1&b=2"},
			wantNamed: map[string][]string{},
			wantRaw:   "https://example.com/path?a=1&b=2",
		},
		{
			name:      "leading equals stays positional",
			input:     ".cmd =value",
			wantOK:    true,
			wantCmd:   "cmd",
			wantArgs:  []string{"=value"},
			wantNamed: map[string][]string{},
			wantRaw:   "=value",
		},
		{
			name:      "curly quotes normalized",
			input:     "!stk name=“Kano Pack” ‘Ajos’",
			wantOK:    true,
			wantCmd:   "stk",
			wantArgs:  []string{"Ajos"},
			wantNamed: map[string][]string{"name": {"Kano Pack"}},
			wantRaw:   "name=“Kano Pack” ‘Ajos’",
		},
		{
			name:      "unicode whitespace handled cleanly",
			input:     "/ping\u00a0halo",
			wantOK:    true,
			wantCmd:   "ping",
			wantArgs:  []string{"halo"},
			wantNamed: map[string][]string{},
			wantRaw:   "halo",
		},
		{
			name:      "raw args keeps cookie with equals",
			input:     ".six update session=abc=123",
			wantOK:    true,
			wantCmd:   "six",
			wantArgs:  []string{"update"},
			wantNamed: map[string][]string{"session": {"abc=123"}},
			wantRaw:   "update session=abc=123",
		},
		{
			name:    "unclosed quote returns ErrUnclosedQuote",
			input:   `.stk name="belum tutup`,
			wantOK:  true,
			wantCmd: "stk",
			wantErr: ErrUnclosedQuote,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := Parse(prefixes, tc.input)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if !ok {
				return
			}
			if got.Name != tc.wantCmd {
				t.Errorf("Name = %q, want %q", got.Name, tc.wantCmd)
			}
			if tc.wantErr != nil {
				return
			}
			if !reflect.DeepEqual(got.Args, tc.wantArgs) {
				t.Errorf("Args = %#v, want %#v", got.Args, tc.wantArgs)
			}
			if !reflect.DeepEqual(got.Named, tc.wantNamed) {
				t.Errorf("Named = %#v, want %#v", got.Named, tc.wantNamed)
			}
			if got.RawArgs != tc.wantRaw {
				t.Errorf("RawArgs = %q, want %q", got.RawArgs, tc.wantRaw)
			}
		})
	}
}
