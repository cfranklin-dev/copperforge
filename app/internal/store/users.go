package store

import (
	"context"
	"database/sql"
	"time"
)

// User is an account in the users table. By default it is a portal user who
// can submit tickets for the projects it is a member of (issue #30); with
// Admin set it is an administrator with full access (issue #86). The
// env-configured administrator has no row here.
type User struct {
	ID          int64
	Username    string
	DisplayName string
	Admin       bool
	CreatedAt   time.Time
	UpdatedAt   time.Time

	ProjectIDs []int64 // memberships; populated by GetUser and ListUsers
}

// Name returns the display name, or the username when none is set.
func (u User) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

const userCols = `id, username, display_name, is_admin, created_at, updated_at`

func scanUser(sc interface{ Scan(...any) error }) (User, error) {
	var u User
	err := sc.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Admin, &u.CreatedAt, &u.UpdatedAt)
	return u, err
}

// ListUsers returns all users ordered by username, with their memberships.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY username COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	members, err := s.memberships(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].ProjectIDs = members[out[i].ID]
	}
	return out, nil
}

func (s *Store) memberships(ctx context.Context) (map[int64][]int64, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT user_id, project_id FROM project_members ORDER BY project_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var uid, pid int64
		if err := rows.Scan(&uid, &pid); err != nil {
			return nil, err
		}
		out[uid] = append(out[uid], pid)
	}
	return out, rows.Err()
}

// GetUser returns one user with its project memberships.
func (s *Store) GetUser(ctx context.Context, id int64) (User, error) {
	u, err := scanUser(s.db.R.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if err != nil {
		return u, mapErr(err)
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT project_id FROM project_members WHERE user_id = ? ORDER BY project_id`, id)
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			return u, err
		}
		u.ProjectIDs = append(u.ProjectIDs, pid)
	}
	return u, rows.Err()
}

// UserLogin returns the user ID, bcrypt hash and administrator flag for a
// username (case-insensitive).
func (s *Store) UserLogin(ctx context.Context, username string) (id int64, hash string, admin bool, err error) {
	err = s.db.R.QueryRowContext(ctx, `SELECT id, password_hash, is_admin FROM users WHERE username = ?`, username).Scan(&id, &hash, &admin)
	return id, hash, admin, mapErr(err)
}

// CreateUser inserts a user with a bcrypt password hash and its memberships.
func (s *Store) CreateUser(ctx context.Context, u User, passwordHash string) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO users (username, display_name, is_admin, password_hash, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`, u.Username, u.DisplayName, u.Admin, passwordHash, now, now)
		if err != nil {
			return mapErr(err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return setMemberships(ctx, tx, id, u.ProjectIDs)
	})
	return id, err
}

// UpdateUser saves the username, display name, administrator flag and
// memberships. A non-empty passwordHash replaces the password. Changing the
// password or the administrator flag ends the user's sessions.
func (s *Store) UpdateUser(ctx context.Context, u User, passwordHash string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var wasAdmin bool
		if err := tx.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE id = ?`, u.ID).Scan(&wasAdmin); err != nil {
			return mapErr(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET username = ?, display_name = ?, is_admin = ?, updated_at = ? WHERE id = ?`,
			u.Username, u.DisplayName, u.Admin, s.now(), u.ID); err != nil {
			return mapErr(err)
		}
		if passwordHash != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, passwordHash, u.ID); err != nil {
				return err
			}
		}
		if passwordHash != "" || wasAdmin != u.Admin {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, u.ID); err != nil {
				return err
			}
		}
		return setMemberships(ctx, tx, u.ID, u.ProjectIDs)
	})
}

func setMemberships(ctx context.Context, tx *sql.Tx, userID int64, projectIDs []int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_members WHERE user_id = ?`, userID); err != nil {
		return err
	}
	for _, pid := range projectIDs {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO project_members (project_id, user_id) VALUES (?, ?)`, pid, userID); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

// DeleteUser removes a user; its sessions and memberships go with it, and
// its tickets and comments are kept without an owner.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// IsMember reports whether the user may use the portal for the project.
func (s *Store) IsMember(ctx context.Context, userID, projectID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_members WHERE user_id = ? AND project_id = ?`,
		userID, projectID).Scan(&n)
	return n > 0, err
}

// MemberProjects returns the projects a user is a member of, ordered by name.
func (s *Store) MemberProjects(ctx context.Context, userID int64) ([]Project, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+projectCols+` FROM projects p
		JOIN project_members m ON m.project_id = p.id WHERE m.user_id = ? ORDER BY p.name COLLATE NOCASE`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
