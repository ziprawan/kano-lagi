// Package bot provides the command tokenizer, declarative command/reaction
// routing with middleware, and built-in help/ping commands.
package bot

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrUnclosedQuote is returned when a quoted argument has no matching closing quote.
var ErrUnclosedQuote = errors.New("tanda kutip tidak ditutup")

// ParsedCommand holds the parsed parts of a prefixed message.
type ParsedCommand struct {
	Prefix  string
	Name    string              // Lowercased command name (without prefix).
	Args    []string            // Positional arguments.
	Named   map[string][]string // key=value arguments (strict identifier keys only).
	RawArgs string              // Trimmed substring immediately following the command name.
}

// NamedFirst returns the first value for key, or "" if absent.
func (p ParsedCommand) NamedFirst(key string) string {
	vals := p.Named[strings.ToLower(key)]
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// Parse checks whether text begins with one of prefixes followed immediately
// by a command name (no leading whitespace between prefix and name).
//
// Tokenization rules:
//   - Quotes (", ', `, and curly quotes normalized) ONLY open a quoted span at
//     the start of a token or immediately after `key=`, so contractions like
//     `don't` remain intact.
//   - `key=value` is parsed as a named argument ONLY when key matches
//     ^[A-Za-z_][A-Za-z0-9_-]*$, so URLs like `https://example.com/?a=1` and
//     leading `=val` stay untouched as positional arguments.
//   - Unclosed quotes return (cmd, true, ErrUnclosedQuote) so the router can
//     surface the syntax error only when cmd.Name matches a real command.
func Parse(prefixes []string, text string) (ParsedCommand, bool, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ParsedCommand{}, false, nil
	}

	var usedPrefix string
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(trimmed, p) {
			usedPrefix = p
			break
		}
	}
	if usedPrefix == "" {
		return ParsedCommand{}, false, nil
	}

	rest := trimmed[len(usedPrefix):]
	if rest == "" {
		return ParsedCommand{}, false, nil
	}
	firstRune, _ := utf8.DecodeRuneInString(rest)
	// Reject ". hello" (space after prefix) and "..." (repeated punctuation).
	if unicode.IsSpace(firstRune) || isPrefixOnly(rest, prefixes) {
		return ParsedCommand{}, false, nil
	}

	// Extract command name up to the first Unicode whitespace.
	nameEnd := strings.IndexFunc(rest, unicode.IsSpace)
	var rawName, rawArgs string
	if nameEnd < 0 {
		rawName = rest
	} else {
		rawName = rest[:nameEnd]
		rawArgs = strings.TrimSpace(rest[nameEnd:])
	}

	cmd := ParsedCommand{
		Prefix:  usedPrefix,
		Name:    strings.ToLower(rawName),
		Args:    []string{},
		Named:   map[string][]string{},
		RawArgs: rawArgs,
	}
	if rawArgs == "" {
		return cmd, true, nil
	}

	if err := parseArgs(rawArgs, &cmd); err != nil {
		return cmd, true, err
	}
	return cmd, true, nil
}

func isPrefixOnly(s string, prefixes []string) bool {
	for _, r := range s {
		matched := false
		for _, p := range prefixes {
			if strings.ContainsRune(p, r) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func parseArgs(input string, cmd *ParsedCommand) error {
	i := 0
	n := len(input)

	for i < n {
		// Skip whitespace between tokens.
		for i < n {
			r, sz := utf8.DecodeRuneInString(input[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += sz
		}
		if i >= n {
			break
		}

		// Case 1: token starts with a quote -> positional quoted string.
		if q, sz, ok := matchOpenQuote(input[i:]); ok {
			val, next, err := readQuoted(input, i+sz, q)
			if err != nil {
				return err
			}
			cmd.Args = append(cmd.Args, val)
			i = next
			continue
		}

		// Case 2: scan until whitespace or '='.
		start := i
		eqIdx := -1
		for i < n {
			r, sz := utf8.DecodeRuneInString(input[i:])
			if unicode.IsSpace(r) {
				break
			}
			if r == '=' && eqIdx < 0 {
				eqIdx = i
				// If prefix before '=' is a valid named-arg key, stop scanning
				// here so the value after '=' can itself be quoted.
				if isValidKey(input[start:eqIdx]) {
					i += sz
					break
				}
			}
			i += sz
		}

		if eqIdx > start && isValidKey(input[start:eqIdx]) {
			key := strings.ToLower(input[start:eqIdx])
			var val string
			if i < n {
				if q, sz, ok := matchOpenQuote(input[i:]); ok {
					var err error
					val, i, err = readQuoted(input, i+sz, q)
					if err != nil {
						return err
					}
				} else {
					valStart := i
					for i < n {
						r, sz := utf8.DecodeRuneInString(input[i:])
						if unicode.IsSpace(r) {
							break
						}
						i += sz
					}
					val = input[valStart:i]
				}
			}
			cmd.Named[key] = append(cmd.Named[key], val)
			continue
		}

		// Positional token (may contain mid-word quotes like "don't" or URLs with '=').
		cmd.Args = append(cmd.Args, input[start:i])
	}

	return nil
}

func readQuoted(input string, start int, quote rune) (string, int, error) {
	var b strings.Builder
	i := start
	n := len(input)

	for i < n {
		r, sz := utf8.DecodeRuneInString(input[i:])
		if r == '\\' && i+sz < n {
			nextR, nextSz := utf8.DecodeRuneInString(input[i+sz:])
			if normalizeQuote(nextR) == quote || nextR == '\\' {
				b.WriteRune(nextR)
				i += sz + nextSz
				continue
			}
		}
		if normalizeQuote(r) == quote {
			return b.String(), i + sz, nil
		}
		b.WriteRune(r)
		i += sz
	}
	return "", n, ErrUnclosedQuote
}

func matchOpenQuote(s string) (rune, int, bool) {
	r, sz := utf8.DecodeRuneInString(s)
	norm := normalizeQuote(r)
	if norm == '"' || norm == '\'' || norm == '`' {
		return norm, sz, true
	}
	return 0, 0, false
}

func normalizeQuote(r rune) rune {
	switch r {
	case '“', '”', '„', '‟':
		return '"'
	case '‘', '’', '‚', '‛':
		return '\''
	default:
		return r
	}
}

func isValidKey(s string) bool {
	if s == "" {
		return false
	}
	for idx, r := range s {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if idx == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit && r != '-' {
			return false
		}
	}
	return true
}
