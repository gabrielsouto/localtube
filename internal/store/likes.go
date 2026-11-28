package store

// Likes: an account likes a video at most once (there is no dislike).

// Likes returns how many accounts like a video and whether userID (0 = visitor) is one of them.
func (s *Store) Likes(itemID, userID int64) (count int, liked bool, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(user_id = ?), 0) FROM likes WHERE item_id = ?`,
		userID, itemID).Scan(&count, &liked)
	return count, liked, err
}

// SetLike likes (on = true) or stops liking a video, and returns the new state.
func (s *Store) SetLike(itemID, userID int64, on bool) (count int, liked bool, err error) {
	if on {
		_, err = s.db.Exec(`INSERT INTO likes (user_id, item_id, created) VALUES (?, ?, ?)
			ON CONFLICT DO NOTHING`, userID, itemID, s.fmtTime(s.Now()))
	} else {
		_, err = s.db.Exec(`DELETE FROM likes WHERE user_id = ? AND item_id = ?`, userID, itemID)
	}
	if err != nil {
		return 0, false, err
	}
	return s.Likes(itemID, userID)
}
