package wordle

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"kano/assets"
)

// Crisp 980x1150 board (~4.5 MB RGBA in memory vs 18 MB previously) preserving
// the classic Wordle palette and 5x6 tile proportions.
const (
	boardWidth  = 980
	boardHeight = 1150
	boardMargin = 75
	tileSize    = 150
	tileGap     = 20
	borderPx    = 3
)

var (
	colorBorder = color.RGBA{211, 214, 218, 255}
	colorGray   = color.RGBA{120, 124, 126, 255}
	colorYellow = color.RGBA{201, 180, 88, 255}
	colorGreen  = color.RGBA{106, 170, 100, 255}

	parsedFontOnce sync.Once
	parsedFont     *opentype.Font
	parsedFontErr  error
)

func loadBoardFont() (*opentype.Font, error) {
	parsedFontOnce.Do(func() {
		parsedFont, parsedFontErr = opentype.Parse(assets.ComicReliefBold)
	})
	return parsedFont, parsedFontErr
}

// RenderBoard draws the 5x6 Wordle board for target and guesses (0..6 rows)
// and encodes the result as JPEG bytes.
func RenderBoard(target string, guesses []string) ([]byte, error) {
	fnt, err := loadBoardFont()
	if err != nil {
		return nil, fmt.Errorf("muat font wordle: %w", err)
	}

	face, err := opentype.NewFace(fnt, &opentype.FaceOptions{
		Size:    96,
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return nil, fmt.Errorf("buat font face wordle: %w", err)
	}
	defer face.Close()

	img := image.NewRGBA(image.Rect(0, 0, boardWidth, boardHeight))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)

	drawer := &font.Drawer{
		Dst:  img,
		Src:  image.White,
		Face: face,
	}
	metrics := face.Metrics()
	ascent := metrics.Ascent.Round()
	descent := metrics.Descent.Round()
	textHeight := ascent - descent

	curY := boardMargin
	for _, rawGuess := range guesses {
		guess := strings.ToUpper(rawGuess)
		tiles, ok := EvaluateTiles(target, guess)
		if !ok {
			return nil, fmt.Errorf("gagal mengevaluasi tebakan %q", guess)
		}

		curX := boardMargin
		for i, tc := range tiles {
			bg := tileBackground(tc)
			rect := image.Rect(curX, curY, curX+tileSize, curY+tileSize)
			draw.Draw(img, rect, image.NewUniform(bg), image.Point{}, draw.Src)

			ch := string(guess[i])
			adv := drawer.MeasureString(ch).Round()
			x := curX + (tileSize-adv)/2
			y := curY + (tileSize+textHeight)/2
			drawer.Dot = fixed.P(x, y)
			drawer.DrawString(ch)

			curX += tileSize + tileGap
		}
		curY += tileSize + tileGap
	}

	// Render remaining empty tile outlines.
	borderUniform := image.NewUniform(colorBorder)
	for range max(0, 6-len(guesses)) {
		curX := boardMargin
		for range 5 {
			draw.Draw(img, image.Rect(curX, curY, curX+tileSize, curY+borderPx), borderUniform, image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(curX, curY+tileSize-borderPx, curX+tileSize, curY+tileSize), borderUniform, image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(curX, curY, curX+borderPx, curY+tileSize), borderUniform, image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(curX+tileSize-borderPx, curY, curX+tileSize, curY+tileSize), borderUniform, image.Point{}, draw.Src)
			curX += tileSize + tileGap
		}
		curY += tileSize + tileGap
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, fmt.Errorf("encode JPEG wordle: %w", err)
	}
	return buf.Bytes(), nil
}

func tileBackground(tc TileColor) color.RGBA {
	switch tc {
	case TileGreen:
		return colorGreen
	case TileYellow:
		return colorYellow
	default:
		return colorGray
	}
}
