package service

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"mynexus/core-api/internal/auth"
	"mynexus/core-api/internal/models"
)

type TokenService struct {
	db           *sql.DB
	prefix       string
	lastUsedSync sync.Map // tokenID -> time.Time
}

func NewTokenService(db *sql.DB, prefix string) *TokenService {
	return &TokenService{db: db, prefix: prefix}
}

// Create generates a new API token and returns it once (raw). Only the hash
// is stored — see docs/系统设计文档.md §8.2.
func (s *TokenService) Create(userID, alias string) (raw string, token *models.APIToken, err error) {
	raw, hash, err := auth.GenerateAPIToken(s.prefix)
	if err != nil {
		return "", nil, err
	}

	suffix := raw
	if len(raw) > 4 {
		suffix = raw[len(raw)-4:]
	}

	token = &models.APIToken{
		ID: uuid.NewString(), UserID: userID, TokenHash: hash, TokenSuffix: suffix, Alias: alias,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	_, err = s.db.Exec(
		`INSERT INTO api_tokens (id, user_id, token_hash, token_suffix, alias, is_revoked, created_at) VALUES (?, ?, ?, ?, ?, 0, ?)`,
		token.ID, token.UserID, token.TokenHash, token.TokenSuffix, token.Alias, token.CreatedAt,
	)
	if err != nil {
		return "", nil, fmt.Errorf("insert api token: %w", err)
	}
	return raw, token, nil
}

func (s *TokenService) ListByUser(userID string) ([]models.APIToken, error) {
	rows, err := s.db.Query(
		`SELECT id, user_id, token_hash, token_suffix, alias, last_used_at, expires_at, is_revoked, created_at
		 FROM api_tokens WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list api tokens: %w", err)
	}
	defer rows.Close()

	var tokens []models.APIToken
	for rows.Next() {
		var t models.APIToken
		var revoked int
		var lastUsed, expires sql.NullString
		if err := rows.Scan(&t.ID, &t.UserID, &t.TokenHash, &t.TokenSuffix, &t.Alias, &lastUsed, &expires, &revoked, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan api token: %w", err)
		}
		t.LastUsedAt = lastUsed.String
		t.ExpiresAt = expires.String
		t.IsRevoked = revoked != 0
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

func (s *TokenService) Revoke(id string) error {
	_, err := s.db.Exec(`UPDATE api_tokens SET is_revoked = 1 WHERE id = ?`, id)
	return err
}

// Authenticate validates a raw token and returns its owning user_id, effective
// role, and alias (the latter used to label audit log entries as "token:<alias>"),
// or ok=false if unknown, revoked, expired, or owned by a disabled user.
// Touches last_used_at (throttled to at most once per minute per token).
func (s *TokenService) Authenticate(raw string) (userID, role, alias string, ok bool) {
	hash := auth.HashToken(raw)
	var id, uid, tokenAlias string
	var revoked int
	var expiresAt, userRole, userStatus sql.NullString
	err := s.db.QueryRow(
		`SELECT t.id, t.user_id, t.alias, t.is_revoked, t.expires_at, u.role, u.status
		 FROM api_tokens t
		 LEFT JOIN users u ON u.id = t.user_id
		 WHERE t.token_hash = ?`, hash,
	).Scan(&id, &uid, &tokenAlias, &revoked, &expiresAt, &userRole, &userStatus)
	if err != nil || revoked != 0 {
		return "", "", "", false
	}
	if userStatus.Valid && userStatus.String != models.StatusActive {
		return "", "", "", false
	}
	if expiresAt.Valid && strings.TrimSpace(expiresAt.String) != "" {
		exp, parseErr := parseFlexibleTime(expiresAt.String)
		if parseErr != nil || time.Now().After(exp) {
			return "", "", "", false
		}
	}

	effectiveRole := models.RoleAdmin
	if userRole.Valid && userRole.String != "" {
		effectiveRole = userRole.String
	}

	now := time.Now().UTC()
	shouldTouch := true
	if prev, loaded := s.lastUsedSync.Load(id); loaded {
		if prevTime, ok := prev.(time.Time); ok && now.Sub(prevTime) < time.Minute {
			shouldTouch = false
		}
	}
	if shouldTouch {
		s.lastUsedSync.Store(id, now)
		_, _ = s.db.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, now.Format(time.RFC3339), id)
	}
	return uid, effectiveRole, tokenAlias, true
}

func parseFlexibleTime(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", raw)
}
