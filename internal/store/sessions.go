package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"suse-checkin/internal/oaa"
)

// Session 是 OIDC 登录后的服务端会话：库里只存令牌哈希与 OAA 用户资料快照。
type Session struct {
	OwnerID   uint64
	User      oaa.User
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CreateSession 保存新会话，并顺手清理已过期的会话行。
func (s *Store) CreateSession(tokenHash string, ownerID uint64, user oaa.User, expiresAt time.Time) error {
	tokenHash = strings.TrimSpace(tokenHash)
	now := time.Now()
	if tokenHash == "" || ownerID == 0 || !expiresAt.After(now) {
		return invalid("会话参数无效")
	}
	raw, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("编码会话用户: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("保存会话: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now.Unix()); err != nil {
		return fmt.Errorf("清理过期会话: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO sessions (token_hash, owner_id, user_json, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash, ownerID, string(raw), now.Unix(), expiresAt.Unix(),
	); err != nil {
		return fmt.Errorf("保存会话: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交会话: %w", err)
	}
	return nil
}

// GetSession 按令牌哈希读取会话；不存在或已过期返回 ErrNotFound。
func (s *Store) GetSession(tokenHash string, now time.Time) (Session, error) {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return Session{}, fmt.Errorf("%w: 会话", ErrNotFound)
	}
	var (
		sess      Session
		userJSON  string
		createdAt int64
		expiresAt int64
	)
	err := s.db.QueryRow(
		`SELECT owner_id, user_json, created_at, expires_at FROM sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&sess.OwnerID, &userJSON, &createdAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, fmt.Errorf("%w: 会话", ErrNotFound)
	}
	if err != nil {
		return Session{}, fmt.Errorf("读取会话: %w", err)
	}
	if expiresAt <= now.Unix() {
		_, _ = s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
		return Session{}, fmt.Errorf("%w: 会话已过期", ErrNotFound)
	}
	if err := json.Unmarshal([]byte(userJSON), &sess.User); err != nil {
		return Session{}, fmt.Errorf("解析会话用户: %w", err)
	}
	sess.User.UserID = sess.OwnerID
	sess.CreatedAt = time.Unix(createdAt, 0).UTC()
	sess.ExpiresAt = time.Unix(expiresAt, 0).UTC()
	return sess, nil
}

// DeleteSession 删除会话；会话不存在时也返回 nil，方便登出幂等。
func (s *Store) DeleteSession(tokenHash string) error {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return nil
	}
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("删除会话: %w", err)
	}
	return nil
}
