// Package live runs broadcasts: it receives what a phone records, piece by piece, keeps it on
// disk, encodes it for viewers while it arrives and, at the end, turns it into a normal video.
//
// A broadcast is a library item from the start (status "live"), so its link, likes and comments
// stay the same when it becomes a recording.
//
// The phone records in "parts": it starts a new one when it changes camera, turns or comes back
// after losing the connection. Each piece says where in its part it goes, so sending one again
// is harmless. The recording on disk is the source of truth: if the encoder fails, or LocalTube
// restarts, nothing that arrived is lost.
package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gabrielsouto/localtube/internal/media"
	"github.com/gabrielsouto/localtube/internal/store"
)

const (
	// waitingAfter is how long without data until viewers are told that the phone is reconnecting.
	waitingAfter = 6 * time.Second
	viewerTTL    = 12 * time.Second
	thumbEvery   = 15 * time.Second
	// keepAfter is how long the pieces stay available after the end, for viewers a bit behind.
	keepAfter = time.Minute
)

// Errors of Write.
var (
	ErrEnded = errors.New("the broadcast has ended")
	// ErrPart asks the phone to start a new part: this one can't continue.
	ErrPart = errors.New("start a new part")
)

// Manager keeps the broadcasts that are on.
type Manager struct {
	Store      *store.Store
	Storage    *media.Storage
	Transcoder *media.Transcoder
	LogDir     string
	Log        *slog.Logger
	Notify     func()        // a recording was queued for conversion
	Reserve    int64         // disk space that must remain free
	Timeout    time.Duration // a broadcast that sends nothing for this long ends by itself

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu       sync.Mutex
	sessions map[int64]*Session
}

// Session is one broadcast.
type Session struct {
	m       *Manager
	id      int64
	slug    string
	userID  int64
	started time.Time
	dir     string

	encoding chan struct{} // closed when every part was encoded

	mu       sync.Mutex
	cond     *sync.Cond // the current part grew or ended
	part     int
	file     *os.File // nil = the current part can't continue
	size     int64
	parts    chan *part
	last     *part
	ended    bool
	lastData time.Time
	lastPic  time.Time
	viewers  map[string]time.Time
}

// part is a recording being encoded while it arrives. Its fields are guarded by Session.mu.
type part struct {
	path string
	size int64
	done bool
}

// Status is what the pages show about a broadcast.
type Status struct {
	Ready   bool // there is something to play
	Waiting bool // the phone stopped sending
	Viewers int
	Started time.Time
}

// Start prepares the manager and picks up the broadcasts that were on when LocalTube stopped.
func (m *Manager) Start() error {
	m.ctx, m.stop = context.WithCancel(context.Background())
	m.sessions = map[int64]*Session{}
	if m.Timeout == 0 {
		m.Timeout = 2 * time.Minute
	}
	items, err := m.Store.Lives()
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, it := range items {
		keep[it.Slug] = true
		s, err := m.open(it)
		if err != nil {
			return err
		}
		if it.Status == store.StatusEnding {
			m.End(it.ID)
		} else {
			m.Log.Info("live: waiting for the phone to come back", "slug", s.slug)
		}
	}
	// pieces left behind by broadcasts that already became videos
	entries, _ := os.ReadDir(m.Storage.LiveDir())
	for _, e := range entries {
		if e.IsDir() && !keep[e.Name()] {
			os.RemoveAll(filepath.Join(m.Storage.LiveDir(), e.Name()))
		}
	}
	m.wg.Add(1)
	go m.watch()
	return nil
}

// Close stops the encoders. Broadcasts stay "live" and continue if the phone comes back after
// a restart; otherwise they end by themselves.
func (m *Manager) Close() {
	m.stop()
	m.mu.Lock()
	for _, s := range m.sessions {
		s.mu.Lock()
		s.closePart()
		s.mu.Unlock()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Create starts a broadcast on a channel.
func (m *Manager) Create(userID int64, title string) (*store.Item, error) {
	slug, err := m.Store.NewSlug()
	if err != nil {
		return nil, err
	}
	now := m.Store.Now()
	it := &store.Item{Slug: slug, UserID: userID, Title: title, Status: store.StatusLive, CapturedAt: &now}
	if err := m.Store.Insert(it); err != nil {
		return nil, err
	}
	if _, err := m.open(it); err != nil {
		m.Store.Delete(it.ID)
		return nil, err
	}
	m.Log.Info("live: started", "slug", slug)
	return it, nil
}

func (m *Manager) open(it *store.Item) (*Session, error) {
	s := &Session{m: m, id: it.ID, slug: it.Slug, userID: it.UserID, started: it.DisplayDate(),
		dir: m.Dir(it.Slug), encoding: make(chan struct{}), parts: make(chan *part, 1000),
		lastData: time.Now(), viewers: map[string]time.Time{}}
	s.cond = sync.NewCond(&s.mu)
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	// after a restart, new data goes into the next part
	if recs := s.recordings(); len(recs) > 0 {
		fmt.Sscanf(filepath.Base(recs[len(recs)-1]), "part-%d.rec", &s.part)
	}
	m.mu.Lock()
	m.sessions[it.ID] = s
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(s.encoding)
		for {
			select {
			case <-m.ctx.Done():
				return
			case p, ok := <-s.parts:
				if !ok {
					return
				}
				s.encode(p)
			}
		}
	}()
	return s, nil
}

// Dir is the folder of a broadcast.
func (m *Manager) Dir(slug string) string { return filepath.Join(m.Storage.LiveDir(), slug) }

// Get finds a broadcast that is on (nil if it is not).
func (m *Manager) Get(itemID int64) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[itemID]
}

// OfUser finds the broadcast a channel has on (nil if none).
func (m *Manager) OfUser(userID int64) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.userID == userID {
			return s
		}
	}
	return nil
}

// Slug is the link id of the broadcast.
func (s *Session) Slug() string { return s.slug }

// ItemID is the library item of the broadcast.
func (s *Session) ItemID() int64 { return s.id }

// NextPart is the number the phone must give to its next recording.
func (s *Session) NextPart() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.part + 1
}

// Status describes the broadcast now.
func (s *Session) Status() Status {
	_, err := os.Stat(filepath.Join(s.dir, media.LivePlaylist))
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{Ready: err == nil, Waiting: time.Since(s.lastData) > waitingAfter, Viewers: len(s.viewers), Started: s.started}
}

// Watching records that a viewer is still there.
func (s *Session) Watching(viewer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.viewers[viewer]; ok || len(s.viewers) < 1000 {
		s.viewers[viewer] = time.Now()
	}
}

// Write stores a piece of a part, starting at offset.
func (s *Session) Write(num int, offset int64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return ErrEnded
	}
	if s.m.ctx.Err() != nil {
		return errors.New("shutting down")
	}
	switch {
	case num > s.part && offset == 0:
		if err := s.openPart(num); err != nil {
			return err
		}
	case num != s.part || s.file == nil || offset > s.size:
		return ErrPart
	}
	s.lastData = time.Now()
	skip := s.size - offset
	if skip >= int64(len(data)) {
		return nil // sent again: it had already arrived
	}
	data = data[skip:]
	if _, err := s.file.WriteAt(data, s.size); err != nil {
		return err
	}
	s.size += int64(len(data))
	s.last.size = s.size
	s.cond.Broadcast()
	return nil
}

func (s *Session) openPart(num int) error {
	path := filepath.Join(s.dir, fmt.Sprintf("part-%06d.rec", num))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	p := &part{path: path}
	select {
	case s.parts <- p:
	default:
		f.Close()
		os.Remove(path)
		return errors.New("too many parts")
	}
	s.closePart()
	s.part, s.file, s.size, s.last = num, f, 0, p
	return nil
}

func (s *Session) closePart() {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	if s.last != nil {
		s.last.done = true
	}
	s.cond.Broadcast()
}

// recordings are the files of every part, in order.
func (s *Session) recordings() []string {
	files, _ := filepath.Glob(filepath.Join(s.dir, "part-*.rec"))
	var out []string
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.Size() > 0 {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// encode makes the HLS of a part, while it arrives. If the GPU fails, the CPU starts it over.
func (s *Session) encode(p *part) {
	encoder := s.m.Transcoder.LiveEncoder()
	err := s.runEncoder(p, encoder)
	if err != nil && encoder != "libx264" && s.m.ctx.Err() == nil {
		s.m.Log.Warn("live: Quick Sync failed, using libx264", "slug", s.slug, "err", err)
		err = s.runEncoder(p, "libx264")
	}
	if err != nil && s.m.ctx.Err() == nil {
		s.m.Log.Error("live: encoder failed (the recording is kept)", "slug", s.slug, "err", err)
	}
}

func (s *Session) runEncoder(p *part, encoder string) error {
	in, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer in.Close()
	logPath := filepath.Join(s.m.LogDir, "ffmpeg-live-"+s.slug+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := s.m.Transcoder.LiveCommand(s.m.ctx, s.dir, encoder)
	cmd.Stderr = logFile
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("could not start FFmpeg: %w", err)
	}
	go func() {
		defer stdin.Close()
		var pos int64
		for {
			s.mu.Lock()
			for p.size == pos && !p.done {
				s.cond.Wait()
			}
			end := p.size
			s.mu.Unlock()
			if end == pos {
				return
			}
			if _, err := io.Copy(stdin, io.NewSectionReader(in, pos, end-pos)); err != nil {
				return // FFmpeg exited
			}
			pos = end
		}
	}()
	if err := cmd.Wait(); err != nil {
		b, _ := os.ReadFile(logPath)
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(b[max(0, len(b)-600):])))
	}
	return nil
}

// End finishes a broadcast: its recording becomes a video of the channel, at the same link.
// It returns false if nothing was recorded (then the item is gone).
func (m *Manager) End(itemID int64) bool {
	s := m.Get(itemID)
	if s == nil {
		return true
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return true
	}
	s.ended = true
	s.closePart()
	close(s.parts)
	s.mu.Unlock()

	if len(s.recordings()) == 0 {
		m.Log.Info("live: ended without a recording", "slug", s.slug)
		if err := m.Store.Delete(s.id); err != nil {
			m.Log.Error("live: could not remove the item", "slug", s.slug, "err", err)
		}
		m.forget(s)
		os.RemoveAll(s.dir)
		return false
	}
	if err := m.Store.Update(s.id, store.Fields{"status": store.StatusEnding}); err != nil {
		m.Log.Error("live: could not update the item", "slug", s.slug, "err", err)
	}
	m.Log.Info("live: ended", "slug", s.slug)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		s.finish()
	}()
	return true
}

func (m *Manager) forget(s *Session) {
	m.mu.Lock()
	delete(m.sessions, s.id)
	m.mu.Unlock()
}

// finish waits for the encoder, tells players that nothing else comes and saves the recording.
func (s *Session) finish() {
	m := s.m
	select {
	case <-s.encoding:
	case <-m.ctx.Done():
		return // continues at the next start
	}
	if f, err := os.OpenFile(filepath.Join(s.dir, media.LivePlaylist), os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		f.WriteString("#EXT-X-ENDLIST\n")
		f.Close()
	}

	recs := s.recordings()
	rel := media.Originals + "/" + s.slug
	logFile := filepath.Join(m.LogDir, "ffmpeg-live-"+s.slug+".log")
	ext, err := m.Transcoder.JoinRecordings(m.ctx, recs, m.Storage.MustPath(rel), s.started, logFile)
	if m.ctx.Err() != nil {
		return
	}
	if err != nil {
		// give the conversion the longest recording as it came: it can often still read it, and
		// otherwise it reports what is wrong
		m.Log.Error("live: could not put the recording together", "slug", s.slug, "err", err)
		ext = ".mp4"
		if err := os.Rename(largest(recs), m.Storage.MustPath(rel+ext)); err != nil {
			m.Log.Error("live: could not move the recording", "slug", s.slug, "kept", s.dir, "err", err)
			m.forget(s)
			return // still "ending": tried again at the next start
		}
	}
	os.Remove(logFile)
	rel += ext
	err = m.Store.Update(s.id, store.Fields{
		"status": store.StatusQueued, "progress": 0, "original_file": rel, "original_name": "live-" + s.slug + ext,
		"original_size": m.Storage.Size(rel),
	})
	m.forget(s)
	if err != nil {
		m.Log.Error("live: could not update the item", "slug", s.slug, "err", err)
		return
	}
	if m.Notify != nil {
		m.Notify()
	}
	for _, f := range recs {
		os.Remove(f)
	}
	select {
	case <-time.After(keepAfter):
	case <-m.ctx.Done():
	}
	os.RemoveAll(s.dir)
}

// watch looks after the broadcasts: thumbnails, viewers who left, phones that never came back
// and a disk that is filling up.
func (m *Manager) watch() {
	defer m.wg.Done()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		free, _, diskErr := m.Storage.DiskSpace()
		m.mu.Lock()
		list := make([]*Session, 0, len(m.sessions))
		for _, s := range m.sessions {
			list = append(list, s)
		}
		m.mu.Unlock()
		for _, s := range list {
			s.mu.Lock()
			for id, at := range s.viewers {
				if time.Since(at) > viewerTTL {
					delete(s.viewers, id)
				}
			}
			ended, idle, pic := s.ended, time.Since(s.lastData), time.Since(s.lastPic) > thumbEvery
			s.mu.Unlock()
			switch {
			case ended:
			case idle > m.Timeout:
				m.Log.Info("live: the phone did not come back", "slug", s.slug)
				m.End(s.id)
			case diskErr == nil && free < m.Reserve:
				m.Log.Warn("live: ending, the disk is almost full", "slug", s.slug)
				m.End(s.id)
			case pic && idle < waitingAfter:
				s.thumbnail()
			}
		}
	}
}

func largest(files []string) string {
	best, size := "", int64(-1)
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.Size() > size {
			best, size = f, st.Size()
		}
	}
	return best
}

// thumbnail takes a picture from the newest piece.
func (s *Session) thumbnail() {
	b, err := os.ReadFile(filepath.Join(s.dir, media.LivePlaylist))
	if err != nil {
		return
	}
	piece := ""
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			piece = line
		}
	}
	if piece == "" {
		return
	}
	s.mu.Lock()
	s.lastPic = time.Now()
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(s.m.ctx, 20*time.Second)
	defer cancel()
	rel := media.Thumbs + "/" + s.slug + ".jpg"
	tmp := filepath.Join(s.dir, "thumb.jpg")
	if err := s.m.Transcoder.Thumbnail(ctx, filepath.Join(s.dir, filepath.Base(piece)), tmp, 0); err != nil {
		return
	}
	if os.Rename(tmp, s.m.Storage.MustPath(rel)) == nil {
		_ = s.m.Store.Update(s.id, store.Fields{"thumb_file": rel})
	}
}
