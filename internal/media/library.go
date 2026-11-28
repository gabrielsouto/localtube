package media

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/gabrielsouto/localtube/internal/store"
)

// Library adds items to and removes them from the library (uploads, Shortcut, import).
type Library struct {
	Store   *store.Store
	Storage *Storage
	// Notify is called when an item is queued (wakes the worker).
	Notify func()
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]`)

// AddFile stores the file as the original and queues the item for conversion.
// move=true moves the file (upload); false copies it (import). userID is the channel (0 = none yet).
func (l *Library) AddFile(src, originalName string, move bool, userID int64) (*store.Item, error) {
	if err := l.Storage.EnsureDirs(); err != nil {
		return nil, err
	}
	ext := nonAlnum.ReplaceAllString(strings.ToLower(strings.TrimPrefix(filepath.Ext(originalName), ".")), "")
	if ext == "" {
		ext = "bin"
	}
	slug, err := l.Store.NewSlug()
	if err != nil {
		return nil, err
	}
	rel := Originals + "/" + slug + "." + ext
	dest := l.Storage.MustPath(rel)

	if move {
		err = os.Rename(src, dest)
		if err != nil {
			// another disk/volume: copy and delete
			if err = copyFile(src, dest); err == nil {
				os.Remove(src)
			}
		}
	} else {
		err = copyFile(src, dest)
	}
	if err != nil {
		return nil, fmt.Errorf("could not store %s: %w", originalName, err)
	}
	st, err := os.Stat(dest)
	if err != nil {
		return nil, err
	}

	it := &store.Item{
		Slug:         slug,
		UserID:       userID,
		Kind:         "video",
		Title:        "", // automatic: recording date, or the file name (see the templates)
		Status:       store.StatusQueued,
		OriginalName: truncate(originalName, 255),
		OriginalFile: rel,
		OriginalSize: st.Size(),
	}
	if err := l.Store.Insert(it); err != nil {
		os.Remove(dest)
		return nil, err
	}
	if l.Notify != nil {
		l.Notify()
	}
	return it, nil
}

// Destroy permanently deletes the item and all its files.
func (l *Library) Destroy(it *store.Item) error {
	var errs []error
	for _, rel := range []string{it.OriginalFile, it.WebFile, it.ThumbFile, Web + "/" + it.Slug + ".mp4.part"} {
		if err := l.Storage.Remove(rel); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return l.Store.Delete(it.ID)
}

// DetectExtension identifies the container from its first bytes (the Shortcut may not send a name).
func DetectExtension(file string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 16)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if len(head) >= 12 {
		box := string(head[4:8])
		if box == "ftyp" {
			brand := string(head[8:12])
			switch {
			case brand == "qt  ":
				return "mov"
			case strings.HasPrefix(brand, "3g"):
				return "3gp"
			default:
				return "mp4"
			}
		}
		switch box {
		case "moov", "mdat", "wide", "free", "skip":
			return "mov"
		}
	}
	if bytes.HasPrefix(head, []byte{0x1A, 0x45, 0xDF, 0xA3}) {
		return "mkv"
	}
	return ""
}

// CleanName removes characters not allowed in file names and limits the length.
func CleanName(name string, max int) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', 0, '\r', '\n':
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	return truncate(name, max)
}

func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	if st, err := in.Stat(); err == nil {
		os.Chtimes(dst, st.ModTime(), st.ModTime())
	}
	return nil
}
