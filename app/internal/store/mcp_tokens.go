package store

import (
	"context"
	"database/sql"
	"time"
)

// MCPToken is an access token for the MCP server (issue #174). It acts as
// the administrator who made it.
type MCPToken struct {
	ID         int64
	UserID     int64  // 0 = the built-in administrator
	Owner      string // the user's name ("" for the built-in administrator)
	OwnerAdmin bool   // the user is still an administrator (always true for the built-in one)
	Name       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

const mcpTokenSelect = `SELECT t.id, COALESCE(t.user_id, 0), COALESCE(NULLIF(u.display_name, ''), u.username, ''),
	t.user_id IS NULL OR COALESCE(u.is_admin, 0), t.name, t.created_at, t.last_used_at
	FROM mcp_tokens t LEFT JOIN users u ON u.id = t.user_id`

func scanMCPToken(sc interface{ Scan(...any) error }) (MCPToken, error) {
	var t MCPToken
	var used sql.NullTime
	err := sc.Scan(&t.ID, &t.UserID, &t.Owner, &t.OwnerAdmin, &t.Name, &t.CreatedAt, &used)
	t.LastUsedAt = nullTime(used)
	return t, err
}

// CreateMCPToken stores a token by its hash and returns its ID.
func (s *Store) CreateMCPToken(ctx context.Context, userID int64, name, hash string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO mcp_tokens (user_id, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		nullID(userID), name, hash, s.now())
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

// ListMCPTokens returns every token, newest first.
func (s *Store) ListMCPTokens(ctx context.Context) ([]MCPToken, error) {
	rows, err := s.db.R.QueryContext(ctx, mcpTokenSelect+` ORDER BY t.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPToken
	for rows.Next() {
		t, err := scanMCPToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MCPTokenByHash returns the token with hash, its owner's administrator
// flag as it is now, and notes the use (at most once a minute).
func (s *Store) MCPTokenByHash(ctx context.Context, hash string) (MCPToken, error) {
	t, err := scanMCPToken(s.db.R.QueryRowContext(ctx, mcpTokenSelect+` WHERE t.token_hash = ?`, hash))
	if err != nil {
		return t, mapErr(err)
	}
	if now := s.now(); t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) > time.Minute {
		if _, err := s.db.W.ExecContext(ctx, `UPDATE mcp_tokens SET last_used_at = ? WHERE id = ?`, now, t.ID); err != nil {
			return t, err
		}
	}
	return t, nil
}

// DeleteMCPToken revokes a token and returns what it was.
func (s *Store) DeleteMCPToken(ctx context.Context, id int64) (MCPToken, error) {
	t, err := scanMCPToken(s.db.R.QueryRowContext(ctx, mcpTokenSelect+` WHERE t.id = ?`, id))
	if err != nil {
		return t, mapErr(err)
	}
	_, err = s.db.W.ExecContext(ctx, `DELETE FROM mcp_tokens WHERE id = ?`, id)
	return t, err
}
