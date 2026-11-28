package store

import (
	"database/sql"
	"errors"
	"time"
)

// Comment is a comment on a video. Comments can be liked (there is no dislike).
type Comment struct {
	ID      int64
	ItemID  int64
	UserID  int64
	Body    string
	Created time.Time
	Likes   int  // how many accounts like it
	Liked   bool // the viewer likes it
}

// AddComment saves a comment.
func (s *Store) AddComment(itemID, userID int64, body string) (*Comment, error) {
	now := s.Now()
	res, err := s.db.Exec(`INSERT INTO comments (item_id, user_id, body, created) VALUES (?, ?, ?, ?)`,
		itemID, userID, body, s.fmtTime(now))
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	return &Comment{ID: id, ItemID: itemID, UserID: userID, Body: body, Created: now}, err
}

// Comments lists a video's comments, newest first, with likes as seen by viewerID (0 = visitor).
func (s *Store) Comments(itemID, viewerID int64) ([]*Comment, error) {
	rows, err := s.db.Query(`SELECT c.id, c.item_id, c.user_id, c.body, c.created,
		(SELECT COUNT(*) FROM comment_likes l WHERE l.comment_id = c.id),
		EXISTS (SELECT 1 FROM comment_likes l WHERE l.comment_id = c.id AND l.user_id = ?)
		FROM comments c WHERE c.item_id = ? ORDER BY c.id DESC`, viewerID, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*Comment
	for rows.Next() {
		c, err := s.scanComment(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) scanComment(row scanner) (*Comment, error) {
	var c Comment
	var created string
	if err := row.Scan(&c.ID, &c.ItemID, &c.UserID, &c.Body, &created, &c.Likes, &c.Liked); err != nil {
		return nil, err
	}
	c.Created = s.parseTime(created)
	return &c, nil
}

// CommentByID finds a comment with its likes as seen by viewerID.
func (s *Store) CommentByID(id, viewerID int64) (*Comment, error) {
	c, err := s.scanComment(s.db.QueryRow(`SELECT c.id, c.item_id, c.user_id, c.body, c.created,
		(SELECT COUNT(*) FROM comment_likes l WHERE l.comment_id = c.id),
		EXISTS (SELECT 1 FROM comment_likes l WHERE l.comment_id = c.id AND l.user_id = ?)
		FROM comments c WHERE c.id = ?`, viewerID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// CountComments counts a video's comments.
func (s *Store) CountComments(itemID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM comments WHERE item_id = ?`, itemID).Scan(&n)
	return n, err
}

// DeleteComment removes a comment (and its likes).
func (s *Store) DeleteComment(id int64) error {
	_, err := s.db.Exec(`DELETE FROM comments WHERE id = ?`, id)
	return err
}

// SetCommentLike likes (on = true) or stops liking a comment.
func (s *Store) SetCommentLike(commentID, userID int64, on bool) error {
	var err error
	if on {
		_, err = s.db.Exec(`INSERT INTO comment_likes (user_id, comment_id, created) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, userID, commentID, s.fmtTime(s.Now()))
	} else {
		_, err = s.db.Exec(`DELETE FROM comment_likes WHERE user_id = ? AND comment_id = ?`, userID, commentID)
	}
	return err
}
