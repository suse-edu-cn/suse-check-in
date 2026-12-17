package store

import (
	"errors"
	"testing"
	"time"

	"suse-checkin/internal/oaa"
)

func sessionUser() oaa.User {
	user := oaa.User{
		UserID:     42,
		StudentID:  "20240000",
		Username:   "tester",
		Name:       "测试用户",
		Email:      "tester@example.com",
		Department: "技术部",
		Role:       "会员",
		RoleLevel:  10,
	}
	user.Avatar.URL = "https://obj.example.com/avatar.png"
	return user
}

func TestStoreSessionLifecycle(t *testing.T) {
	st := newStore(t, t.TempDir())
	now := time.Now()
	if err := st.CreateSession("hash-1", 42, sessionUser(), now.Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	sess, err := st.GetSession("hash-1", now)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.OwnerID != 42 || sess.User.UserID != 42 || sess.User.Name != "测试用户" || sess.User.StudentID != "20240000" ||
		sess.User.RoleLevel != 10 || sess.User.Avatar.URL == "" {
		t.Fatalf("session = %+v", sess)
	}
	if !sess.ExpiresAt.After(now.Add(59*time.Minute)) || !sess.CreatedAt.After(now.Add(-time.Minute)) {
		t.Fatalf("session times = created %v, expires %v", sess.CreatedAt, sess.ExpiresAt)
	}

	// 过期后读不到，并且过期行会被顺手删掉
	if _, err := st.GetSession("hash-1", now.Add(2*time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session err = %v", err)
	}
	if _, err := st.GetSession("hash-1", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted expired session err = %v", err)
	}
	if _, err := st.GetSession("missing", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session err = %v", err)
	}
	if _, err := st.GetSession("", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty hash err = %v", err)
	}
}

func TestStoreSessionValidation(t *testing.T) {
	st := newStore(t, t.TempDir())
	now := time.Now()
	user := sessionUser()
	cases := []struct {
		name      string
		hash      string
		ownerID   uint64
		expiresAt time.Time
	}{
		{"empty hash", " ", 42, now.Add(time.Hour)},
		{"zero owner", "hash", 0, now.Add(time.Hour)},
		{"past expiry", "hash", 42, now.Add(-time.Second)},
		{"zero expiry", "hash", 42, time.Time{}},
	}
	for _, tc := range cases {
		if err := st.CreateSession(tc.hash, tc.ownerID, user, tc.expiresAt); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
	}
}

func TestStoreSessionDeleteAndPrune(t *testing.T) {
	st := newStore(t, t.TempDir())
	now := time.Now()
	if err := st.CreateSession("hash-a", 42, sessionUser(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteSession("hash-a"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := st.GetSession("hash-a", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session err = %v", err)
	}
	if err := st.DeleteSession("hash-a"); err != nil {
		t.Fatalf("idempotent DeleteSession: %v", err)
	}
	if err := st.DeleteSession(""); err != nil {
		t.Fatalf("empty DeleteSession: %v", err)
	}

	// 直接写入一条过期会话，下一次 CreateSession 应把它清掉
	if _, err := st.db.Exec(
		`INSERT INTO sessions (token_hash, owner_id, user_json, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		"hash-old", 42, `{}`, now.Add(-2*time.Hour).Unix(), now.Add(-time.Hour).Unix(),
	); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession("hash-b", 43, sessionUser(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("sessions count = %d, want 1 (expired row should be pruned)", count)
	}
	if _, err := st.GetSession("hash-b", now); err != nil {
		t.Fatalf("new session: %v", err)
	}
}
