// Package assets embeds static runtime files (such as fonts) directly into
// the compiled binary so features never depend on the current working directory.
package assets

import _ "embed"

// ComicReliefBold is the TrueType font used to render the Wordle game board.
//
//go:embed fonts/ComicRelief-Bold.ttf
var ComicReliefBold []byte
