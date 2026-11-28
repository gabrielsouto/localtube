package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// User is an account. Every account is also a channel: its videos, name, @handle and pictures.
type User struct {
	ID           int64
	Handle       string // login name and @handle (letters, digits, . _ -)
	Name         string // channel name
	Bio          string // channel description
	PasswordHash string
	IsAdmin      bool
	UploadKey    string // key of this channel's iOS Shortcut
	AvatarFile   string // relative to the media folder ("" = initial on a colored circle)
	BannerFile   string
	Joined       time.Time
	Updated      time.Time
	Videos       int // videos outside the trash (filled by Users)
}

// Initial is the letter shown when there is no picture.
func (u *User) Initial() string {
	for _, r := range u.Name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

// Hue is a stable color (0-359) for the avatar without a picture.
func (u *User) Hue() int {
	h := 0
	for _, r := range u.Handle {
		h = (h*31 + int(r)) % 360
	}
	return h
}

// ErrHandleTaken means another account already uses the @handle.
var ErrHandleTaken = errors.New("handle taken")

const userColumns = `id, handle, name, bio, password_hash, is_admin, upload_key, avatar_file, banner_file, joined, updated`

func (s *Store) scanUser(row scanner) (*User, error) {
	var u User
	var joined, updated string
	if err := row.Scan(&u.ID, &u.Handle, &u.Name, &u.Bio, &u.PasswordHash, &u.IsAdmin, &u.UploadKey,
		&u.AvatarFile, &u.BannerFile, &joined, &updated); err != nil {
		return nil, err
	}
	u.Joined = s.parseTime(joined)
	u.Updated = s.parseTime(updated)
	return &u, nil
}

// cachedUsers loads every account once and keeps them until one changes.
func (s *Store) cachedUsers() (map[int64]*User, error) {
	s.usersMu.Lock()
	defer s.usersMu.Unlock()
	if s.users != nil {
		return s.users, nil
	}
	rows, err := s.db.Query(`SELECT ` + userColumns + ` FROM users`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]*User{}
	for rows.Next() {
		u, err := s.scanUser(rows)
		if err != nil {
			return nil, err
		}
		m[u.ID] = u
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.users = m
	return m, nil
}

func (s *Store) forgetUsers() {
	s.usersMu.Lock()
	s.users = nil
	s.usersMu.Unlock()
}

func copyUser(u *User) *User {
	if u == nil {
		return nil
	}
	c := *u
	return &c
}

// UserByID finds an account (from the cache). Returns ErrNotFound if it does not exist.
func (s *Store) UserByID(id int64) (*User, error) {
	m, err := s.cachedUsers()
	if err != nil {
		return nil, err
	}
	if u, ok := m[id]; ok {
		return copyUser(u), nil
	}
	return nil, ErrNotFound
}

// UserByHandle finds an account by its @handle (case-insensitive).
func (s *Store) UserByHandle(handle string) (*User, error) {
	m, err := s.cachedUsers()
	if err != nil {
		return nil, err
	}
	handle = strings.TrimPrefix(strings.TrimSpace(handle), "@")
	for _, u := range m {
		if strings.EqualFold(u.Handle, handle) {
			return copyUser(u), nil
		}
	}
	return nil, ErrNotFound
}

// UserByUploadKey finds the account of an iOS Shortcut key.
func (s *Store) UserByUploadKey(key string) (*User, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	m, err := s.cachedUsers()
	if err != nil {
		return nil, err
	}
	for _, u := range m {
		if u.UploadKey == key {
			return copyUser(u), nil
		}
	}
	return nil, ErrNotFound
}

// CountUsers counts the accounts.
func (s *Store) CountUsers() (int, error) {
	m, err := s.cachedUsers()
	return len(m), err
}

// FirstAdmin is the oldest administrator (owner of videos sent with the old global Shortcut key
// or imported without -channel). nil if there are no accounts.
func (s *Store) FirstAdmin() (*User, error) {
	u, err := s.scanUser(s.db.QueryRow(`SELECT ` + userColumns + ` FROM users WHERE is_admin = 1 ORDER BY id LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// Users lists every account with its video count, the oldest first.
func (s *Store) Users() ([]*User, error) {
	rows, err := s.db.Query(`SELECT ` + userColumns + `,
		(SELECT COUNT(*) FROM media_items m WHERE m.user_id = users.id AND m.deleted IS NULL)
		FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*User
	for rows.Next() {
		var u User
		var joined, updated string
		if err := rows.Scan(&u.ID, &u.Handle, &u.Name, &u.Bio, &u.PasswordHash, &u.IsAdmin, &u.UploadKey,
			&u.AvatarFile, &u.BannerFile, &joined, &updated, &u.Videos); err != nil {
			return nil, err
		}
		u.Joined, u.Updated = s.parseTime(joined), s.parseTime(updated)
		list = append(list, &u)
	}
	return list, rows.Err()
}

// CountVideos counts a channel's videos outside the trash.
func (s *Store) CountVideos(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM media_items WHERE user_id = ? AND deleted IS NULL`, userID).Scan(&n)
	return n, err
}

// CountOrphans counts the videos that have no channel yet (outside the trash).
func (s *Store) CountOrphans() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM media_items WHERE user_id IS NULL AND deleted IS NULL`).Scan(&n)
	return n, err
}

// NewKey makes a random key (iOS Shortcut keys, session tokens).
func NewKey(bytes int) string {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// CreateUser saves a new account. The first account becomes an administrator and receives the
// videos that have no channel yet (the library from before channels existed).
func (s *Store) CreateUser(u *User) (claimed int64, err error) {
	defer s.forgetUsers()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE handle = ?`, u.Handle).Scan(&n); err != nil {
		return 0, err
	}
	if n > 0 {
		return 0, ErrHandleTaken
	}
	var total int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&total); err != nil {
		return 0, err
	}
	first := total == 0
	if first {
		u.IsAdmin = true
	}
	if u.UploadKey == "" {
		u.UploadKey = NewKey(12)
	}
	now := s.Now()
	u.Joined, u.Updated = now, now
	res, err := tx.Exec(`INSERT INTO users (handle, name, bio, password_hash, is_admin, upload_key, avatar_file, banner_file, joined, updated)
		VALUES (?, ?, ?, ?, ?, ?, '', '', ?, ?)`,
		u.Handle, u.Name, u.Bio, u.PasswordHash, u.IsAdmin, u.UploadKey, s.fmtTime(now), s.fmtTime(now))
	if err != nil {
		return 0, err
	}
	if u.ID, err = res.LastInsertId(); err != nil {
		return 0, err
	}
	if first {
		res, err := tx.Exec(`UPDATE media_items SET user_id = ? WHERE user_id IS NULL`, u.ID)
		if err != nil {
			return 0, err
		}
		claimed, _ = res.RowsAffected()
		if _, err := tx.Exec(`UPDATE uploads SET user_id = ? WHERE user_id IS NULL OR user_id = 0`, u.ID); err != nil {
			return 0, err
		}
	}
	return claimed, tx.Commit()
}

// ClaimOrphans gives the videos without a channel to an account (e.g. sent with the old
// Shortcut key before any account existed).
func (s *Store) ClaimOrphans(userID int64) (int64, error) {
	res, err := s.db.Exec(`UPDATE media_items SET user_id = ? WHERE user_id IS NULL`, userID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

var userUpdatable = map[string]bool{
	"handle": true, "name": true, "bio": true, "password_hash": true, "is_admin": true,
	"upload_key": true, "avatar_file": true, "banner_file": true,
}

// UpdateUser changes only the given columns of an account.
func (s *Store) UpdateUser(id int64, f Fields) error {
	defer s.forgetUsers()
	sets, args := []string{"updated = ?"}, []any{s.fmtTime(s.Now())}
	for k, v := range f {
		if !userUpdatable[k] {
			return fmt.Errorf("column cannot be updated: %s", k)
		}
		sets = append(sets, k+" = ?")
		args = append(args, v)
	}
	if h, ok := f["handle"].(string); ok {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE handle = ? AND id != ?`, h, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrHandleTaken
		}
	}
	args = append(args, id)
	_, err := s.db.Exec(`UPDATE users SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	return err
}

// Sessions: the browser keeps a random token in a cookie; the database keeps only its hash.

// CreateSession records a session.
func (s *Store) CreateSession(tokenHash string, userID int64, expires time.Time) error {
	_, err := s.db.Exec(`INSERT INTO sessions (id, user_id, created, expires) VALUES (?, ?, ?, ?)`,
		tokenHash, userID, s.fmtTime(s.Now()), s.fmtTime(expires))
	return err
}

// SessionUser finds the account of a valid session.
func (s *Store) SessionUser(tokenHash string) (*User, error) {
	var userID int64
	err := s.db.QueryRow(`SELECT user_id FROM sessions WHERE id = ? AND expires > ?`, tokenHash, s.fmtTime(s.Now())).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.UserByID(userID)
}

// DeleteSession ends a session (sign out).
func (s *Store) DeleteSession(tokenHash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id = ?`, tokenHash)
	return err
}

// DeleteUserSessions signs an account out everywhere, except the session keep ("" = all).
func (s *Store) DeleteUserSessions(userID int64, keep string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ? AND id != ?`, userID, keep)
	return err
}

// DeleteExpiredSessions removes old sessions.
func (s *Store) DeleteExpiredSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE expires <= ?`, s.fmtTime(s.Now()))
	return err
}
