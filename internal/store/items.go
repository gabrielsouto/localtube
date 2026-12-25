package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Item status.
const (
	StatusQueued     = "queued"
	StatusProcessing = "processing"
	StatusReady      = "ready"
	StatusFailed     = "failed"
	StatusLive       = "live"   // being broadcast now
	StatusEnding     = "ending" // the broadcast ended; its recording is being put together
)

// ErrNotFound means the item does not exist.
var ErrNotFound = errors.New("not found")

// Item is a video (or, in the future, a photo) in the library.
type Item struct {
	ID            int64
	UserID        int64 // channel (account) that owns the video; 0 = none yet
	Slug          string
	Kind          string
	Title         string
	Description   string
	Status        string
	Progress      float64
	Error         string
	OriginalName  string
	OriginalFile  string
	OriginalSize  int64
	OriginalCodec string
	IsHDR         bool
	Width         int
	Height        int
	FPS           float64
	Duration      float64
	CapturedAt    *time.Time
	WebFile       string
	WebSize       int64
	ThumbFile     string
	Encoder       string
	Views         int
	Deleted       *time.Time
	Created       time.Time
	Modified      time.Time
}

// IsReady tells whether the browser copy exists.
func (it *Item) IsReady() bool { return it.Status == StatusReady && it.WebFile != "" }

// IsPending tells whether the item is queued or converting.
func (it *Item) IsPending() bool {
	return it.Status == StatusQueued || it.Status == StatusProcessing || it.Status == StatusEnding
}

// IsLive tells whether the item is a live broadcast happening now.
func (it *Item) IsLive() bool { return it.Status == StatusLive }

// IsFailed tells whether the conversion failed.
func (it *Item) IsFailed() bool { return it.Status == StatusFailed }

// IsPortrait tells whether the video is vertical.
func (it *Item) IsPortrait() bool { return it.Width > 0 && it.Height > it.Width }

// DisplayDate is the date used for display and sorting: when it was recorded, or uploaded.
func (it *Item) DisplayDate() time.Time {
	if it.CapturedAt != nil {
		return *it.CapturedAt
	}
	return it.Created
}

// DurationText formats the duration as 1:05 or 1:02:03.
func (it *Item) DurationText() string {
	if it.Duration <= 0 {
		return ""
	}
	total := int(math.Round(it.Duration))
	h, m, s := total/3600, total%3600/60, total%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// QualityLabel is the original's quality label (4K, 1080p...).
func (it *Item) QualityLabel() string {
	if it.Width <= 0 || it.Height <= 0 {
		return ""
	}
	short := min(it.Width, it.Height)
	switch {
	case short >= 2160:
		return "4K"
	case short >= 1440:
		return "1440p"
	case short >= 1080:
		return "1080p"
	case short >= 720:
		return "720p"
	default:
		return fmt.Sprintf("%dp", short)
	}
}

const itemColumns = `id, slug, kind, title, description, status, progress, error, original_name,
	original_file, original_size, original_codec, is_hdr, width, height, fps, duration, captured_at,
	web_file, web_size, thumb_file, encoder, views, deleted, created, modified, user_id`

type scanner interface{ Scan(dest ...any) error }

func (s *Store) scanItem(row scanner) (*Item, error) {
	var it Item
	var captured, deleted sql.NullString
	var created, modified string
	var userID sql.NullInt64
	err := row.Scan(&it.ID, &it.Slug, &it.Kind, &it.Title, &it.Description, &it.Status, &it.Progress,
		&it.Error, &it.OriginalName, &it.OriginalFile, &it.OriginalSize, &it.OriginalCodec, &it.IsHDR,
		&it.Width, &it.Height, &it.FPS, &it.Duration, &captured, &it.WebFile, &it.WebSize, &it.ThumbFile,
		&it.Encoder, &it.Views, &deleted, &created, &modified, &userID)
	if err != nil {
		return nil, err
	}
	it.UserID = userID.Int64
	it.CapturedAt = s.parseNullTime(captured)
	it.Deleted = s.parseNullTime(deleted)
	it.Created = s.parseTime(created)
	it.Modified = s.parseTime(modified)
	return &it, nil
}

func (s *Store) queryItems(query string, args ...any) ([]*Item, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []*Item
	for rows.Next() {
		it, err := s.scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func (s *Store) queryItem(query string, args ...any) (*Item, error) {
	it, err := s.scanItem(s.db.QueryRow(query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return it, err
}

// orderLatest puts live broadcasts first, then the newest.
const orderLatest = ` ORDER BY status = 'live' DESC, COALESCE(captured_at, created) DESC, id DESC`

// ListFilter holds the home page filters.
type ListFilter struct {
	UserID int64  // only this channel (0 = every channel)
	Year   string // "2026"
	Filter string // "processing" | "hdr"
	Limit  int
	Offset int
}

// List lists the items that are not in the trash, newest first.
func (s *Store) List(f ListFilter) ([]*Item, error) {
	where, args := []string{"deleted IS NULL"}, []any{}
	if f.UserID > 0 {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}
	if f.Year != "" {
		where = append(where, "strftime('%Y', COALESCE(captured_at, created)) = ?")
		args = append(args, f.Year)
	}
	switch f.Filter {
	case "processing":
		where = append(where, "status IN ('queued', 'processing', 'failed')")
	case "hdr":
		where = append(where, "is_hdr = 1")
	}
	q := `SELECT ` + itemColumns + ` FROM media_items WHERE ` + strings.Join(where, " AND ") + orderLatest
	if f.Limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, f.Limit, f.Offset)
	}
	return s.queryItems(q, args...)
}

// Years are the years that have videos (for the filters).
func (s *Store) Years() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT strftime('%Y', COALESCE(captured_at, created)) AS y
		FROM media_items WHERE deleted IS NULL AND y IS NOT NULL ORDER BY y DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var years []string
	for rows.Next() {
		var y string
		if err := rows.Scan(&y); err != nil {
			return nil, err
		}
		years = append(years, y)
	}
	return years, rows.Err()
}

// CountPending counts the items queued or converting.
func (s *Store) CountPending() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM media_items
		WHERE deleted IS NULL AND status IN ('queued', 'processing')`).Scan(&n)
	return n, err
}

// HasHDR tells whether there is any HDR video outside the trash.
func (s *Store) HasHDR() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM media_items WHERE deleted IS NULL AND is_hdr = 1`).Scan(&n)
	return n > 0, err
}

// Search looks in title, description, file name and channel name (all words, case-insensitive).
func (s *Store) Search(q string, limit int) ([]*Item, error) {
	where, args := []string{"deleted IS NULL"}, []any{}
	for _, term := range strings.Fields(q) {
		like := "%" + escapeLike(term) + "%"
		where = append(where, `(title LIKE ? ESCAPE '\' OR description LIKE ? ESCAPE '\' OR original_name LIKE ? ESCAPE '\'
			OR user_id IN (SELECT id FROM users WHERE name LIKE ? ESCAPE '\' OR handle LIKE ? ESCAPE '\'))`)
		args = append(args, like, like, like, like, like)
	}
	args = append(args, limit)
	return s.queryItems(`SELECT `+itemColumns+` FROM media_items WHERE `+strings.Join(where, " AND ")+orderLatest+` LIMIT ?`, args...)
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Lives lists the broadcasts that are on (or whose recording is not saved yet), oldest first.
func (s *Store) Lives() ([]*Item, error) {
	return s.queryItems(`SELECT ` + itemColumns + ` FROM media_items WHERE status IN ('live', 'ending') ORDER BY id`)
}

// Next are the ready videos (and live broadcasts) for the "Up next" list.
func (s *Store) Next(excludeID int64, limit int) ([]*Item, error) {
	return s.queryItems(`SELECT `+itemColumns+` FROM media_items
		WHERE deleted IS NULL AND status IN ('ready', 'live') AND id != ?`+orderLatest+` LIMIT ?`, excludeID, limit)
}

// ownerFilter limits a query to one channel's videos (userID 0 = every channel).
func ownerFilter(userID int64) (string, []any) {
	if userID <= 0 {
		return "", nil
	}
	return " AND user_id = ?", []any{userID}
}

// Trash lists the trash of a channel (0 = every channel), most recently deleted first.
func (s *Store) Trash(userID int64) ([]*Item, error) {
	cond, args := ownerFilter(userID)
	return s.queryItems(`SELECT `+itemColumns+` FROM media_items WHERE deleted IS NOT NULL`+cond+` ORDER BY deleted DESC, id DESC`, args...)
}

// Queue lists what is queued, converting or failed (upload page), of a channel (0 = every channel).
func (s *Store) Queue(userID int64) ([]*Item, error) {
	cond, args := ownerFilter(userID)
	return s.queryItems(`SELECT `+itemColumns+` FROM media_items
		WHERE deleted IS NULL AND status IN ('queued', 'processing', 'failed')`+cond+` ORDER BY id`, args...)
}

// BySlug finds an item by its link id.
func (s *Store) BySlug(slug string) (*Item, error) {
	return s.queryItem(`SELECT `+itemColumns+` FROM media_items WHERE slug = ?`, slug)
}

// ByID finds an item by id.
func (s *Store) ByID(id int64) (*Item, error) {
	return s.queryItem(`SELECT `+itemColumns+` FROM media_items WHERE id = ?`, id)
}

// BySlugs finds several items (progress polling).
func (s *Store) BySlugs(slugs []string) ([]*Item, error) {
	if len(slugs) == 0 {
		return nil, nil
	}
	args := make([]any, len(slugs))
	for i, v := range slugs {
		args[i] = v
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(slugs)), ",")
	return s.queryItems(`SELECT `+itemColumns+` FROM media_items WHERE slug IN (`+marks+`)`, args...)
}

// FindDuplicate looks for the same file (name and size) in a channel, outside the trash.
func (s *Store) FindDuplicate(name string, size int64, userID int64) (*Item, error) {
	it, err := s.queryItem(`SELECT `+itemColumns+` FROM media_items
		WHERE original_name = ? AND original_size = ? AND deleted IS NULL AND IFNULL(user_id, 0) = ? LIMIT 1`, name, size, userID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return it, err
}

// NextQueued is the next item to convert.
func (s *Store) NextQueued() (*Item, error) {
	it, err := s.queryItem(`SELECT ` + itemColumns + ` FROM media_items
		WHERE status = 'queued' AND deleted IS NULL ORDER BY id LIMIT 1`)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return it, err
}

// NewSlug makes a short random link id (11 characters, like YouTube).
func (s *Store) NewSlug() (string, error) {
	for range 10 {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		slug := base64.RawURLEncoding.EncodeToString(b)
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM media_items WHERE slug = ?`, slug).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return slug, nil
		}
	}
	return "", errors.New("could not generate an id")
}

// Insert saves a new item (queued for conversion).
func (s *Store) Insert(it *Item) error {
	now := s.Now()
	it.Created, it.Modified = now, now
	if it.Kind == "" {
		it.Kind = "video"
	}
	if it.Status == "" {
		it.Status = StatusQueued
	}
	var captured any
	if it.CapturedAt != nil {
		captured = s.fmtTime(*it.CapturedAt)
	}
	var owner any
	if it.UserID > 0 {
		owner = it.UserID
	}
	res, err := s.db.Exec(`INSERT INTO media_items (slug, kind, title, description, status, progress,
		original_name, original_file, original_size, captured_at, created, modified, user_id)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?)`,
		it.Slug, it.Kind, it.Title, it.Description, it.Status, it.OriginalName, it.OriginalFile,
		it.OriginalSize, captured, s.fmtTime(now), s.fmtTime(now), owner)
	if err != nil {
		return err
	}
	it.ID, err = res.LastInsertId()
	return err
}

// Fields are columns to update. time.Time / *time.Time values become local-time text.
type Fields map[string]any

var updatable = map[string]bool{
	"title": true, "description": true, "status": true, "progress": true, "error": true,
	"original_codec": true, "is_hdr": true, "width": true, "height": true, "fps": true,
	"duration": true, "captured_at": true, "web_file": true, "web_size": true, "thumb_file": true,
	"encoder": true, "original_name": true, "original_file": true, "original_size": true, "deleted": true, "views": true,
}

// Update changes only the given columns (so a title edited during conversion is not overwritten).
func (s *Store) Update(id int64, f Fields) error {
	sets, args := []string{"modified = ?"}, []any{s.fmtTime(s.Now())}
	for k, v := range f {
		if !updatable[k] {
			return fmt.Errorf("column cannot be updated: %s", k)
		}
		switch t := v.(type) {
		case time.Time:
			v = s.fmtTime(t)
		case *time.Time:
			if t == nil {
				v = nil
			} else {
				v = s.fmtTime(*t)
			}
		}
		sets = append(sets, k+" = ?")
		args = append(args, v)
	}
	args = append(args, id)
	_, err := s.db.Exec(`UPDATE media_items SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	return err
}

// Requeue sends the item back to the conversion queue.
func (s *Store) Requeue(id int64) error {
	_, err := s.db.Exec(`UPDATE media_items SET status = 'queued', progress = 0, error = '', modified = ?
		WHERE id = ? AND status != 'processing'`, s.fmtTime(s.Now()), id)
	return err
}

// ResetProcessing requeues what was converting when the program stopped.
func (s *Store) ResetProcessing() error {
	_, err := s.db.Exec(`UPDATE media_items SET status = 'queued', progress = 0 WHERE status = 'processing'`)
	return err
}

// IncViews adds a view and returns the total.
func (s *Store) IncViews(id int64) (int, error) {
	var n int
	err := s.db.QueryRow(`UPDATE media_items SET views = views + 1 WHERE id = ? RETURNING views`, id).Scan(&n)
	return n, err
}

// Delete removes the item record (the caller deletes the files).
func (s *Store) Delete(id int64) error {
	_, err := s.db.Exec(`DELETE FROM media_items WHERE id = ?`, id)
	return err
}
