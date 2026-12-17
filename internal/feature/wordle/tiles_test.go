package wordle

import (
	"bufio"
	"bytes"
	"image/jpeg"
	"os"
	"strings"
	"testing"
)

func TestEvaluateTilesFixture(t *testing.T) {
	f, err := os.Open("tests.txt")
	if err != nil {
		t.Fatalf("buka tests.txt: %v", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineNo := 0
	count := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			t.Fatalf("baris %d tidak valid: %q", lineNo, line)
		}
		target, guess, expectedStr := parts[0], parts[1], parts[2]
		got, ok := EvaluateTiles(target, guess)
		if !ok {
			t.Fatalf("baris %d (%s vs %s): EvaluateTiles returned ok=false", lineNo, target, guess)
		}
		if len(got) != len(expectedStr) {
			t.Fatalf("baris %d: len=%d, want %d", lineNo, len(got), len(expectedStr))
		}
		for i := range len(expectedStr) {
			var want TileColor
			switch expectedStr[i] {
			case 'c':
				want = TileGreen
			case 'm':
				want = TileYellow
			case 'w':
				want = TileGray
			default:
				t.Fatalf("baris %d: kode warna tidak dikenal %q", lineNo, expectedStr[i])
			}
			if got[i] != want {
				t.Fatalf("baris %d (%s vs %s) tile #%d: got %d, want %d", lineNo, target, guess, i, got[i], want)
			}
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("baca tests.txt: %v", err)
	}
	if count == 0 {
		t.Fatal("tests.txt kosong")
	}
}

func TestEvaluateTilesCaseInsensitive(t *testing.T) {
	got, ok := EvaluateTiles("CRANE", "crane")
	if !ok {
		t.Fatal("expected ok=true")
	}
	for i, c := range got {
		if c != TileGreen {
			t.Fatalf("tile %d = %d, want TileGreen", i, c)
		}
	}
}

func TestRenderBoard(t *testing.T) {
	imgBytes, err := RenderBoard("CRANE", []string{"slate", "CRANE"})
	if err != nil {
		t.Fatalf("RenderBoard: %v", err)
	}
	img, err := jpeg.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != boardWidth || b.Dy() != boardHeight {
		t.Fatalf("dimensi = %dx%d, want %dx%d", b.Dx(), b.Dy(), boardWidth, boardHeight)
	}
}
