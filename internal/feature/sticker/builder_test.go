package sticker

import (
	"slices"
	"testing"
)

func TestAnimatedFFmpegArgs(t *testing.T) {
	args := animatedFFmpegArgs("/tmp/in.mp4", "/tmp/out.webp", "50")

	if slices.Contains(args, "-vsync") {
		t.Fatalf("animatedFFmpegArgs must not use removed -vsync flag: %v", args)
	}

	assertPair := func(flag, want string) {
		t.Helper()
		idx := slices.Index(args, flag)
		if idx < 0 || idx+1 >= len(args) {
			t.Fatalf("missing flag %q in %v", flag, args)
		}
		if args[idx+1] != want {
			t.Fatalf("flag %q = %q, want %q", flag, args[idx+1], want)
		}
	}

	assertPair("-i", "/tmp/in.mp4")
	assertPair("-c:v", "libwebp_anim")
	assertPair("-q:v", "50")
	assertPair("-loop", "0")
	assertPair("-fps_mode", "passthrough")
	assertPair("-pix_fmt", "yuva420p")

	if !slices.Contains(args, "-an") {
		t.Fatalf("expected -an flag in %v", args)
	}
	if args[len(args)-1] != "/tmp/out.webp" {
		t.Fatalf("last arg = %q, want /tmp/out.webp", args[len(args)-1])
	}
}
