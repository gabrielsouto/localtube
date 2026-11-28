package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestChannels(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// a video from before channels existed
	old := &Item{Slug: "old", OriginalName: "IMG_1.MOV", OriginalFile: "originals/old.mov", OriginalSize: 10}
	if err := s.Insert(old); err != nil {
		t.Fatal(err)
	}

	ana := &User{Handle: "ana", Name: "Ana", PasswordHash: "x"}
	claimed, err := s.CreateUser(ana)
	if err != nil {
		t.Fatal(err)
	}
	if !ana.IsAdmin || claimed != 1 || ana.UploadKey == "" {
		t.Fatalf("first account: admin=%v claimed=%d key=%q", ana.IsAdmin, claimed, ana.UploadKey)
	}
	if it, _ := s.BySlug("old"); it.UserID != ana.ID {
		t.Fatalf("old video went to channel %d, want %d", it.UserID, ana.ID)
	}

	bob := &User{Handle: "bob", Name: "Bob", PasswordHash: "x"}
	if claimed, err := s.CreateUser(bob); err != nil || bob.IsAdmin || claimed != 0 {
		t.Fatalf("second account: err=%v admin=%v claimed=%d", err, bob.IsAdmin, claimed)
	}
	if _, err := s.CreateUser(&User{Handle: "ANA", Name: "Other", PasswordHash: "x"}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("duplicate handle (case-insensitive): %v", err)
	}
	if err := s.UpdateUser(bob.ID, Fields{"handle": "ana"}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("rename to a taken handle: %v", err)
	}

	if u, err := s.UserByHandle("@Bob"); err != nil || u.ID != bob.ID {
		t.Fatalf("UserByHandle: %v", err)
	}
	if u, err := s.UserByUploadKey(bob.UploadKey); err != nil || u.ID != bob.ID {
		t.Fatalf("UserByUploadKey: %v", err)
	}
	if a, _ := s.FirstAdmin(); a == nil || a.ID != ana.ID {
		t.Fatalf("FirstAdmin: %+v", a)
	}

	// each channel lists, deduplicates and trashes only its own videos
	mine := &Item{Slug: "bob1", UserID: bob.ID, OriginalName: "IMG_1.MOV", OriginalFile: "originals/bob1.mov", OriginalSize: 10}
	if err := s.Insert(mine); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List(ListFilter{UserID: bob.ID}); len(list) != 1 || list[0].Slug != "bob1" {
		t.Fatalf("channel list: %v", list)
	}
	if dup, _ := s.FindDuplicate("IMG_1.MOV", 10, bob.ID); dup == nil || dup.Slug != "bob1" {
		t.Fatalf("duplicate in Bob's channel: %v", dup)
	}
	if n, _ := s.CountVideos(ana.ID); n != 1 {
		t.Fatalf("Ana's videos: %d", n)
	}
	if found, _ := s.Search("bob", 10); len(found) != 1 {
		t.Fatalf("search by channel name: %d results", len(found))
	}

	// sessions
	exp := s.Now().Add(time.Hour)
	if err := s.CreateSession("h1", bob.ID, exp); err != nil {
		t.Fatal(err)
	}
	if u, err := s.SessionUser("h1"); err != nil || u.ID != bob.ID {
		t.Fatalf("SessionUser: %v", err)
	}
	if err := s.DeleteUserSessions(bob.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser("h1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session after sign-out everywhere: %v", err)
	}
}

func TestLikes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ana, bob := &User{Handle: "ana", Name: "Ana", PasswordHash: "x"}, &User{Handle: "bob", Name: "Bob", PasswordHash: "x"}
	s.CreateUser(ana)
	s.CreateUser(bob)
	it := &Item{Slug: "v1", UserID: ana.ID, OriginalName: "a.mov", OriginalFile: "originals/v1.mov"}
	if err := s.Insert(it); err != nil {
		t.Fatal(err)
	}
	s.SetLike(it.ID, ana.ID, true)
	s.SetLike(it.ID, ana.ID, true) // twice still counts once
	if n, liked, _ := s.SetLike(it.ID, bob.ID, true); n != 2 || !liked {
		t.Fatalf("after two likes: %d %v", n, liked)
	}
	if n, liked, _ := s.SetLike(it.ID, ana.ID, false); n != 1 || liked {
		t.Fatalf("after unlike: %d %v", n, liked)
	}
	if n, liked, _ := s.Likes(it.ID, 0); n != 1 || liked {
		t.Fatalf("visitor view: %d %v", n, liked)
	}
	if err := s.Delete(it.ID); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := s.Likes(it.ID, 0); n != 0 {
		t.Fatalf("likes left after deleting the video: %d", n)
	}
}

func TestComments(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ana, bob := &User{Handle: "ana", Name: "Ana", PasswordHash: "x"}, &User{Handle: "bob", Name: "Bob", PasswordHash: "x"}
	s.CreateUser(ana)
	s.CreateUser(bob)
	it := &Item{Slug: "v1", UserID: ana.ID, OriginalName: "a.mov", OriginalFile: "originals/v1.mov"}
	if err := s.Insert(it); err != nil {
		t.Fatal(err)
	}
	c1, _ := s.AddComment(it.ID, bob.ID, "first")
	c2, _ := s.AddComment(it.ID, ana.ID, "second")
	s.SetCommentLike(c1.ID, ana.ID, true)
	s.SetCommentLike(c1.ID, ana.ID, true)
	s.SetCommentLike(c1.ID, bob.ID, true)
	list, err := s.Comments(it.ID, ana.ID)
	if err != nil || len(list) != 2 || list[0].ID != c2.ID {
		t.Fatalf("comments (newest first): %v %v", list, err)
	}
	if list[1].Likes != 2 || !list[1].Liked || list[0].Liked {
		t.Fatalf("likes as seen by Ana: %+v %+v", list[1], list[0])
	}
	s.SetCommentLike(c1.ID, ana.ID, false)
	if c, _ := s.CommentByID(c1.ID, ana.ID); c.Likes != 1 || c.Liked {
		t.Fatalf("after unlike: %+v", c)
	}
	if err := s.DeleteComment(c2.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountComments(it.ID); n != 1 {
		t.Fatalf("after delete: %d", n)
	}
	if err := s.Delete(it.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountComments(it.ID); n != 0 {
		t.Fatalf("comments left after deleting the video: %d", n)
	}
}
