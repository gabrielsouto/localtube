package store

import (
	"database/sql"
	"errors"
	"time"
)

// Upload is a browser upload (tus protocol), in progress or finished.
type Upload struct {
	ID          string
	Filename    string
	Size        int64
	Mime        string
	MediaItemID int64
	UserID      int64 // channel the video goes to
	Completed   *time.Time
	Created     time.Time
}

func (s *Store) scanUpload(row scanner) (*Upload, error) {
	var u Upload
	var itemID, userID sql.NullInt64
	var completed sql.NullString
	var created string
	if err := row.Scan(&u.ID, &u.Filename, &u.Size, &u.Mime, &itemID, &completed, &created, &userID); err != nil {
		return nil, err
	}
	u.MediaItemID = itemID.Int64
	u.UserID = userID.Int64
	u.Completed = s.parseNullTime(completed)
	u.Created = s.parseTime(created)
	return &u, nil
}

const uploadColumns = `id, filename, size, mime, media_item_id, completed, created, user_id`

// CreateUpload records a new upload.
func (s *Store) CreateUpload(id, filename string, size int64, mime string, userID int64) error {
	now := s.fmtTime(s.Now())
	_, err := s.db.Exec(`INSERT INTO uploads (id, filename, size, mime, created, modified, user_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, filename, size, mime, now, now, userID)
	return err
}

// GetUpload finds an upload.
func (s *Store) GetUpload(id string) (*Upload, error) {
	u, err := s.scanUpload(s.db.QueryRow(`SELECT `+uploadColumns+` FROM uploads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// FindResumable looks for an unfinished upload of the same file (name and size) by the same
// channel to resume.
// iPhones export the video again on every selection and change the file date, so the same
// name and byte size is, in practice, the same video.
func (s *Store) FindResumable(filename string, size int64, userID int64) (*Upload, error) {
	u, err := s.scanUpload(s.db.QueryRow(`SELECT `+uploadColumns+` FROM uploads
		WHERE filename = ? AND size = ? AND completed IS NULL AND IFNULL(user_id, 0) = ? ORDER BY modified DESC LIMIT 1`, filename, size, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// CompleteUpload marks the upload as finished and links it to the created item.
func (s *Store) CompleteUpload(id string, itemID int64) error {
	now := s.fmtTime(s.Now())
	_, err := s.db.Exec(`UPDATE uploads SET completed = ?, media_item_id = ?, modified = ? WHERE id = ?`, now, itemID, now, id)
	return err
}

// TouchUpload records activity on the upload (when resuming).
func (s *Store) TouchUpload(id string) error {
	_, err := s.db.Exec(`UPDATE uploads SET modified = ? WHERE id = ?`, s.fmtTime(s.Now()), id)
	return err
}

// DeleteUpload removes an upload record.
func (s *Store) DeleteUpload(id string) error {
	_, err := s.db.Exec(`DELETE FROM uploads WHERE id = ?`, id)
	return err
}

// StaleUploads are uploads without activity since before.
func (s *Store) StaleUploads(before time.Time) ([]*Upload, error) {
	rows, err := s.db.Query(`SELECT `+uploadColumns+` FROM uploads WHERE modified < ?`, s.fmtTime(before))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*Upload
	for rows.Next() {
		u, err := s.scanUpload(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, u)
	}
	return list, rows.Err()
}
