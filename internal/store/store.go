// Package store keeps the library in a SQLite file (no CGO, via modernc.org/sqlite).
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// TimeLayout is the date format in the database: local time, sortable as text.
const TimeLayout = "2006-01-02 15:04:05"

// Store is the database access.
type Store struct {
	db  *sql.DB
	loc *time.Location

	usersMu sync.Mutex
	users   map[int64]*User // cache of every account (a home has few); nil = reload
}

// Open opens (or creates) the database and applies pending migrations.
func Open(path string, loc *time.Location) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := path + "?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// In WAL mode reads don't block writes; busy_timeout covers concurrent writes
	// (e.g. the server and the "import" command at the same time).
	db.SetMaxOpenConns(4)
	if loc == nil {
		loc = time.Local
	}
	s := &Store{db: db, loc: loc}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the connection.
func (s *Store) DB() *sql.DB { return s.db }

// Now is the current time in the app's time zone.
func (s *Store) Now() time.Time { return time.Now().In(s.loc) }

// Location is the time zone used to store and show dates.
func (s *Store) Location() *time.Location { return s.loc }

func (s *Store) fmtTime(t time.Time) string { return t.In(s.loc).Format(TimeLayout) }

func (s *Store) parseTime(v string) time.Time {
	t, err := time.ParseInLocation(TimeLayout, v, s.loc)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *Store) parseNullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := s.parseTime(v.String)
	if t.IsZero() {
		return nil
	}
	return &t
}

var migrations = []string{
	// 1: library items and uploads in progress
	`CREATE TABLE media_items (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		slug TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL DEFAULT 'video',
		title TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'queued',
		progress REAL NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		original_name TEXT NOT NULL,
		original_file TEXT NOT NULL,
		original_size INTEGER NOT NULL DEFAULT 0,
		original_codec TEXT NOT NULL DEFAULT '',
		is_hdr INTEGER NOT NULL DEFAULT 0,
		width INTEGER NOT NULL DEFAULT 0,
		height INTEGER NOT NULL DEFAULT 0,
		fps REAL NOT NULL DEFAULT 0,
		duration REAL NOT NULL DEFAULT 0,
		captured_at TEXT,
		web_file TEXT NOT NULL DEFAULT '',
		web_size INTEGER NOT NULL DEFAULT 0,
		thumb_file TEXT NOT NULL DEFAULT '',
		encoder TEXT NOT NULL DEFAULT '',
		views INTEGER NOT NULL DEFAULT 0,
		deleted TEXT,
		created TEXT NOT NULL,
		modified TEXT NOT NULL
	);
	CREATE INDEX media_items_status ON media_items (status);
	CREATE INDEX media_items_deleted_captured ON media_items (deleted, captured_at);
	CREATE TABLE uploads (
		id TEXT PRIMARY KEY,
		filename TEXT NOT NULL,
		size INTEGER NOT NULL,
		mime TEXT NOT NULL DEFAULT '',
		media_item_id INTEGER,
		completed TEXT,
		created TEXT NOT NULL,
		modified TEXT NOT NULL
	);
	CREATE INDEX uploads_filename_size ON uploads (filename, size);
	CREATE TABLE settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);`,
	// 2: accounts, each one a channel that owns its videos
	`CREATE TABLE users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		handle TEXT NOT NULL UNIQUE COLLATE NOCASE,
		name TEXT NOT NULL,
		bio TEXT NOT NULL DEFAULT '',
		password_hash TEXT NOT NULL,
		is_admin INTEGER NOT NULL DEFAULT 0,
		upload_key TEXT NOT NULL UNIQUE,
		avatar_file TEXT NOT NULL DEFAULT '',
		banner_file TEXT NOT NULL DEFAULT '',
		joined TEXT NOT NULL,
		updated TEXT NOT NULL
	);
	CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		created TEXT NOT NULL,
		expires TEXT NOT NULL
	);
	CREATE INDEX sessions_user ON sessions (user_id);
	ALTER TABLE media_items ADD COLUMN user_id INTEGER REFERENCES users (id);
	CREATE INDEX media_items_user ON media_items (user_id, deleted);
	ALTER TABLE uploads ADD COLUMN user_id INTEGER;`,
	// 3: likes, one per account and video
	`CREATE TABLE likes (
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		item_id INTEGER NOT NULL REFERENCES media_items (id) ON DELETE CASCADE,
		created TEXT NOT NULL,
		PRIMARY KEY (user_id, item_id)
	) WITHOUT ROWID;
	CREATE INDEX likes_item ON likes (item_id);`,
	// 4: comments on videos, and likes on comments
	`CREATE TABLE comments (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		item_id INTEGER NOT NULL REFERENCES media_items (id) ON DELETE CASCADE,
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		body TEXT NOT NULL,
		created TEXT NOT NULL
	);
	CREATE INDEX comments_item ON comments (item_id, id);
	CREATE TABLE comment_likes (
		user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
		comment_id INTEGER NOT NULL REFERENCES comments (id) ON DELETE CASCADE,
		created TEXT NOT NULL,
		PRIMARY KEY (user_id, comment_id)
	) WITHOUT ROWID;
	CREATE INDEX comment_likes_comment ON comment_likes (comment_id);`,
}

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Setting reads a value stored in the database ("" if missing).
func (s *Store) Setting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetSetting stores a value in the database.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
