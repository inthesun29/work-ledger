package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
	"unicode/utf8"

	"work-ledger/internal/apperr"
	"work-ledger/internal/db"
	"work-ledger/internal/timeutil"
)

// Tokens 个人访问令牌（供 MCP 使用）。令牌只在生成时返回一次，数据库只保存 SHA-256 摘要。
// 令牌不参与备份恢复；删除用户时级联删除。
type Tokens struct{ *Core }

const (
	tokenPrefix      = "wlmcp_"
	maxTokensPerUser = 10
)

func hashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// List 某人的令牌（不含摘要）。
func (s *Tokens) List(userID int64) ([]Row, error) {
	return db.All(s.DB, "SELECT id, name, token_prefix, created_at, last_used_at FROM user_api_tokens WHERE user_id = ? ORDER BY id DESC", userID)
}

// Create 生成令牌，返回明文（只此一次）。
func (s *Tokens) Create(userID int64, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 50 {
		return "", apperr.Validation(map[string]string{"name": "令牌名称需为 1-50 个字。"})
	}
	n, err := db.Int(s.DB, "SELECT COUNT(*) FROM user_api_tokens WHERE user_id = ?", userID)
	if err != nil {
		return "", err
	}
	if n >= maxTokensPerUser {
		return "", apperr.New("每人最多 10 个令牌，请先吊销不再使用的令牌。")
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	plain := tokenPrefix + hex.EncodeToString(b)
	_, err = db.Insert(s.DB, "INSERT INTO user_api_tokens (user_id, name, token_hash, token_prefix, created_at) VALUES (?, ?, ?, ?, ?)",
		userID, name, hashToken(plain), plain[:len(tokenPrefix)+6], now())
	return plain, err
}

// Revoke 吊销（删除）本人的令牌。
func (s *Tokens) Revoke(userID, id int64) error {
	n, err := db.Exec(s.DB, "DELETE FROM user_api_tokens WHERE id = ? AND user_id = ?", id, userID)
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.NotFound("令牌不存在或已吊销。")
	}
	return nil
}

// Authenticate 校验令牌，返回所属的启用用户 id（0 表示无效）。顺带记录最后使用时间（每分钟最多写一次）。
func (s *Tokens) Authenticate(plain string) (int64, error) {
	plain = strings.TrimSpace(plain)
	if !strings.HasPrefix(plain, tokenPrefix) || len(plain) > 200 {
		return 0, nil
	}
	row, err := db.One(s.DB, `SELECT t.id, t.user_id, t.last_used_at FROM user_api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ? AND u.is_active = 1`, hashToken(plain))
	if err != nil || row == nil {
		return 0, err
	}
	nowStr := now()
	last := row.Str("last_used_at")
	if t, ok := parseLocal(last); !ok || timeutil.Now().Sub(t) > time.Minute {
		_, _ = db.Exec(s.DB, "UPDATE user_api_tokens SET last_used_at = ? WHERE id = ?", nowStr, row.Int("id"))
	}
	return row.Int("user_id"), nil
}

func parseLocal(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation(timeutil.DateTime, s, timeutil.Location())
	return t, err == nil
}
