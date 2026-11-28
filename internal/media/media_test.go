package media

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTargetSize(t *testing.T) {
	cases := []struct{ w, h, max, ww, wh int }{
		{3840, 2160, 1080, 1920, 1080},
		{2160, 3840, 1080, 1080, 1920},
		{1920, 1080, 1080, 1920, 1080},
		{1280, 720, 1080, 1280, 720},
		{1442, 1081, 1080, 1440, 1080},
	}
	for _, c := range cases {
		if w, h := TargetSize(c.w, c.h, c.max); w != c.ww || h != c.wh {
			t.Errorf("TargetSize(%d,%d) = %dx%d, want %dx%d", c.w, c.h, w, h, c.ww, c.wh)
		}
	}
}

func TestCaptureDate(t *testing.T) {
	loc, _ := time.LoadLocation("America/Sao_Paulo")
	got := captureDate(loc, map[string]string{"com.apple.quicktime.creationdate": "2026-11-20T18:30:12-0300"}, nil)
	if got == nil || got.Format("2006-01-02 15:04") != "2026-11-20 18:30" {
		t.Fatalf("captureDate iPhone = %v", got)
	}
	got = captureDate(loc, map[string]string{"creation_time": "2026-11-20T21:30:12.000000Z"}, nil)
	if got == nil || got.Format("2006-01-02 15:04") != "2026-11-20 18:30" {
		t.Fatalf("captureDate UTC = %v", got)
	}
	if captureDate(loc, map[string]string{"creation_time": "1970-01-01T00:00:00.000000Z"}, nil) != nil {
		t.Fatal("a zero date should be ignored")
	}
}

func TestDetectExtension(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, b, 0o644)
		return p
	}
	if e := DetectExtension(write("a", []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00"))); e != "mov" {
		t.Errorf("mov: %q", e)
	}
	if e := DetectExtension(write("b", []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00"))); e != "mp4" {
		t.Errorf("mp4: %q", e)
	}
	if e := DetectExtension(write("c", []byte("\x1A\x45\xDF\xA3\x01\x00\x00\x00\x00\x00\x00\x00"))); e != "mkv" {
		t.Errorf("mkv: %q", e)
	}
	if e := DetectExtension(write("d", []byte("hello world, not a video"))); e != "" {
		t.Errorf("text: %q", e)
	}
}

func TestStoragePath(t *testing.T) {
	s := &Storage{Base: t.TempDir()}
	for _, bad := range []string{"../x", "/etc/passwd", "web/../../x", ""} {
		if _, err := s.Path(bad); err == nil {
			t.Errorf("Path(%q) should fail", bad)
		}
	}
	if _, err := s.Path("web/abc.mp4"); err != nil {
		t.Errorf("valid Path failed: %v", err)
	}
}
