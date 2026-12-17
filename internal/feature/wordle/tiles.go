// Package wordle implements the daily 5-letter Wordle minigame, tile evaluator,
// board image renderer, and dictionary validation.
package wordle

import "strings"

// TileColor represents the Wordle feedback color for a single letter position.
type TileColor uint8

const (
	TileEmpty TileColor = iota
	TileGray
	TileYellow
	TileGreen
)

// EvaluateTiles computes standard two-pass Wordle colors (greens first, then
// remaining letter counts for yellows/grays). Both inputs are uppercased first.
func EvaluateTiles(target, guess string) ([]TileColor, bool) {
	t := strings.ToUpper(target)
	g := strings.ToUpper(guess)
	if len(t) == 0 || len(t) != len(g) {
		return nil, false
	}

	n := len(t)
	result := make([]TileColor, n)
	remaining := make(map[byte]int, n)
	for i := range n {
		remaining[t[i]]++
	}

	// Pass 1: mark exact matches green and decrement available counts.
	for i := range n {
		if t[i] == g[i] {
			result[i] = TileGreen
			remaining[t[i]]--
		}
	}

	// Pass 2: mark present-elsewhere letters yellow, others gray.
	for i := range n {
		if result[i] == TileGreen {
			continue
		}
		ch := g[i]
		if remaining[ch] > 0 {
			remaining[ch]--
			result[i] = TileYellow
		} else {
			result[i] = TileGray
		}
	}
	return result, true
}

var scrabblePoints = [26]int32{
	1, 3, 3, 2, 1, 4, 2, 4, 1, 8, 5, 1, 3,
	1, 1, 3, 10, 1, 1, 1, 1, 4, 4, 8, 4, 10,
}

// CalculateWordPoints returns the Scrabble-style letter score for an ASCII word.
func CalculateWordPoints(word string) int32 {
	var total int32
	for _, r := range strings.ToUpper(word) {
		if r >= 'A' && r <= 'Z' {
			total += scrabblePoints[r-'A']
		}
	}
	return total
}
