package live

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
)

type env struct {
	*Manager
	t   *testing.T
	dir string
}

func newEnv(t *testing.T) *env {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	e := &env{t: t, dir: t.TempDir()}
	e.open()
	t.Cleanup(func() { e.Close(); e.Store.Close() })
	return e
}

// open starts LocalTube's live part, as the program does.
func (e *env) open() {
	st, err := store.Open(filepath.Join(e.dir, "test.db"), time.UTC)
	if err != nil {
		e.t.Fatal(err)
	}
	e.Manager = &Manager{Store: st, Storage: &media.Storage{Base: filepath.Join(e.dir, "media")}, LogDir: e.dir,
		Transcoder: &media.Transcoder{FFmpeg: "ffmpeg", FFprobe: "ffprobe", Encoder: "libx264", MaxShortSide: 1080, MaxFPS: 60, CRF: 22},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := e.Storage.EnsureDirs(); err != nil {
		e.t.Fatal(err)
	}
	if err := e.Start(); err != nil {
		e.t.Fatal(err)
	}
}

// recording is what Safari's MediaRecorder makes: fragmented MP4, H.264 + AAC.
func (e *env) recording(size string, seconds string) []byte {
	out := filepath.Join(e.dir, "rec-"+size+".mp4")
	b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=r=30:s="+size, "-f", "lavfi", "-i", "sine",
		"-t", seconds, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "60", "-c:a", "aac",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof", out).CombinedOutput()
	if err != nil {
		e.t.Fatalf("%v: %s", err, b)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		e.t.Fatal(err)
	}
	return data
}

// send writes a part in pieces, repeating each one as a phone does when the answer is lost.
func (e *env) send(s *Session, part int, data []byte) {
	e.t.Helper()
	const piece = 50_000
	for at := 0; at < len(data); at += piece {
		b := data[at:min(at+piece, len(data))]
		for range 2 {
			if err := s.Write(part, int64(at), b); err != nil {
				e.t.Fatalf("part %d at %d: %v", part, at, err)
			}
		}
	}
}

func (e *env) waitFor(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	e.t.Fatalf("timeout: %s", what)
}

func (e *env) playlist(slug string) string {
	b, _ := os.ReadFile(filepath.Join(e.Dir(slug), media.LivePlaylist))
	return string(b)
}

func (e *env) item(id int64) *store.Item {
	e.t.Helper()
	it, err := e.Store.ByID(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return it
}

func TestBroadcast(t *testing.T) {
	e := newEnv(t)
	it, err := e.Create(0, "Party")
	if err != nil {
		t.Fatal(err)
	}
	s := e.Get(it.ID)
	portrait := e.recording("360x640", "4")
	e.send(s, 1, portrait)
	// viewers get it while the phone is still recording this part
	e.waitFor("something to play", func() bool { return s.Status().Ready })
	if err := s.Write(1, int64(len(portrait))+10, []byte("x")); !errors.Is(err, ErrPart) {
		t.Errorf("a gap was accepted: %v", err)
	}
	// the phone turned
	e.send(s, 2, e.recording("640x360", "3"))
	e.waitFor("second part", func() bool { return strings.Contains(e.playlist(it.Slug), "#EXT-X-DISCONTINUITY\n") })

	// LocalTube restarts in the middle: the phone has to start another part, nothing is lost
	e.Close()
	e.Store.Close()
	e.open()
	s = e.Get(it.ID)
	if s == nil {
		t.Fatal("the broadcast did not survive the restart")
	}
	if err := s.Write(2, 0, []byte("x")); !errors.Is(err, ErrPart) {
		t.Errorf("continued a part from before the restart: %v", err)
	}
	if n := s.NextPart(); n != 3 {
		t.Errorf("next part is %d", n)
	}
	e.send(s, 3, e.recording("360x640", "3"))

	if !e.End(it.ID) {
		t.Fatal("nothing recorded")
	}
	if err := s.Write(3, 0, []byte("x")); !errors.Is(err, ErrEnded) {
		t.Errorf("wrote after the end: %v", err)
	}
	e.waitFor("recording", func() bool { return e.item(it.ID).Status == store.StatusQueued })
	if !strings.Contains(e.playlist(it.Slug), "#EXT-X-ENDLIST") {
		t.Error("players are not told that it ended")
	}
	got := e.item(it.ID)
	info, err := e.Transcoder.Probe(context.Background(), e.Storage.MustPath(got.OriginalFile), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 360 || info.Height != 640 || !info.HasAudio || info.Duration < 9.5 || info.Duration > 10.8 {
		t.Errorf("recording is %dx%d, %.1f s, audio %v", info.Width, info.Height, info.Duration, info.HasAudio)
	}
	if e.Get(it.ID) != nil || got.Title != "Party" || got.OriginalSize == 0 {
		t.Errorf("unexpected item: %+v", got)
	}
}

func TestSinglePartKeepsQuality(t *testing.T) {
	e := newEnv(t)
	it, _ := e.Create(0, "One")
	e.send(e.Get(it.ID), 1, e.recording("640x360", "3"))
	e.End(it.ID)
	e.waitFor("recording", func() bool { return e.item(it.ID).Status == store.StatusQueued })
	info, err := e.Transcoder.Probe(context.Background(), e.Storage.MustPath(e.item(it.ID).OriginalFile), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if p := e.Transcoder.PlanFor(info, "in", "out", "libx264"); p.Mode != "copy" || info.Duration < 2.9 {
		t.Errorf("plan %s, %.1f s", p.Mode, info.Duration)
	}
}

func TestNothingRecorded(t *testing.T) {
	e := newEnv(t)
	it, _ := e.Create(0, "Empty")
	if e.End(it.ID) {
		t.Error("says there is a recording")
	}
	if _, err := e.Store.ByID(it.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the item was kept: %v", err)
	}
}

func TestPhoneNeverComesBack(t *testing.T) {
	e := newEnv(t)
	it, _ := e.Create(0, "Lost")
	s := e.Get(it.ID)
	e.send(s, 1, e.recording("320x240", "2"))
	s.mu.Lock()
	s.lastData = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	e.waitFor("ended by itself", func() bool { return e.item(it.ID).Status == store.StatusQueued })
}
