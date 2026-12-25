// Package media handles video files: where they live, FFmpeg conversion and adding to the library.
package media

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Folders inside the media folder.
//
//	originals/  original file, untouched (e.g. an iPhone HEVC .MOV)
//	web/        H.264 copy that plays in any browser
//	thumbs/     thumbnails
//	channels/   channel pictures (avatar and banner)
//	.incoming/  uploads in progress (never served)
//	.live/      live broadcasts: what the phone sent and the pieces viewers play
const (
	Originals = "originals"
	Web       = "web"
	Thumbs    = "thumbs"
	Channels  = "channels"
	Incoming  = ".incoming"
	Live      = ".live"
)

// Storage resolves paths relative to the media folder.
type Storage struct {
	Base string
}

// Path is the absolute path of a relative file (e.g. "web/abc.mp4").
func (s *Storage) Path(rel string) (string, error) {
	rel = filepath.FromSlash(rel)
	if rel == "" || filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("invalid path: %q", rel)
	}
	return filepath.Join(s.Base, rel), nil
}

// MustPath is Path for paths built by the program itself.
func (s *Storage) MustPath(rel string) string {
	p, err := s.Path(rel)
	if err != nil {
		panic(err)
	}
	return p
}

// Size is the file size (0 if missing).
func (s *Storage) Size(rel string) int64 {
	p, err := s.Path(rel)
	if err != nil {
		return 0
	}
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

// Remove deletes a file, if it exists.
func (s *Storage) Remove(rel string) error {
	if rel == "" {
		return nil
	}
	p, err := s.Path(rel)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// EnsureDirs creates the folders if needed.
func (s *Storage) EnsureDirs() error {
	for _, d := range []string{Originals, Web, Thumbs, Channels, Incoming, Live} {
		if err := os.MkdirAll(filepath.Join(s.Base, d), 0o755); err != nil {
			return fmt.Errorf("could not create folder %s: %w", d, err)
		}
	}
	return nil
}

// IncomingDir is the folder of uploads in progress.
func (s *Storage) IncomingDir() string { return filepath.Join(s.Base, Incoming) }

// LiveDir is the folder of live broadcasts.
func (s *Storage) LiveDir() string { return filepath.Join(s.Base, Live) }

// DiskSpace returns the free and total space of the media folder's disk.
func (s *Storage) DiskSpace() (free, total int64, err error) {
	return diskSpace(s.Base)
}

// IsVideoName tells whether the file name has a video extension.
func IsVideoName(name string, exts []string) bool {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	for _, e := range exts {
		if e == ext {
			return true
		}
	}
	return false
}
