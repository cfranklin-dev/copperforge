package store

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"
)

// Event is an entry in the activity log.
type Event struct {
	ID        int64
	RunID     *int64
	ProjectID int64 // 0 when not tied to a project
	Level     string
	Kind      string
	Message   string
	CreatedAt time.Time
	// Who acted (issue #96): ActorID is the user, 0 for the built-in
	// administrator; Actor is the name when the event was written, "" for
	// automatic events (engine, webhooks, schedules).
	ActorID int64
	Actor   string
}

// ActorKey identifies the event's actor for filtering (see EventFilter).
func (e Event) ActorKey() string { return actorKey(e.ActorID, e.Actor) }

func actorKey(id int64, name string) string {
	switch {
	case id > 0:
		return "user:" + strconv.FormatInt(id, 10)
	case name != "":
		return ActorBuiltinAdmin
	}
	return ActorSystem
}

// Actor filter keys besides "user:<id>".
const (
	ActorSystem       = "system"
	ActorBuiltinAdmin = "admin"
)

// BuiltinAdminName is the actor name of the env-configured administrator.
const BuiltinAdminName = "Administrator"

// Actor is the person behind a request: a user (UserID > 0) or the built-in
// administrator (UserID 0 with Name BuiltinAdminName).
type Actor struct {
	UserID int64
	Name   string
}

type actorCtxKey struct{}

// WithActor marks ctx as acting for a: events written with it name a. The
// web layer sets it from the session; contexts without it (workers,
// webhooks, schedules) write automatic events.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorCtxKey{}, a)
}

// ActorFrom returns the actor of ctx, if any.
func ActorFrom(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorCtxKey{}).(Actor)
	return a, ok && a.Name != ""
}

func actorArgs(ctx context.Context) (any, string) {
	a, ok := ActorFrom(ctx)
	if !ok {
		return nil, ""
	}
	return nullID(a.UserID), a.Name
}

// AddEvent records an activity-log entry. runID may be 0 for global events;
// a run's events are also linked to the run's project. The actor comes from
// ctx (WithActor).
func (s *Store) AddEvent(ctx context.Context, runID int64, level, kind, message string) error {
	var rid any
	if runID > 0 {
		rid = runID
	}
	aid, actor := actorArgs(ctx)
	_, err := s.db.W.ExecContext(ctx,
		`INSERT INTO events (run_id, project_id, level, kind, message, created_at, actor_id, actor) VALUES (?,
			(SELECT w.project_id FROM runs r JOIN workflows w ON w.id = r.workflow_id WHERE r.id = ?), ?, ?, ?, ?, ?, ?)`,
		rid, rid, level, kind, message, s.now(), aid, actor)
	return err
}

// AddProjectEvent records an activity-log entry about a project (shown in
// the global log and on the project's Logs tab). The actor comes from ctx.
func (s *Store) AddProjectEvent(ctx context.Context, projectID int64, level, kind, message string) error {
	aid, actor := actorArgs(ctx)
	_, err := s.db.W.ExecContext(ctx,
		`INSERT INTO events (project_id, level, kind, message, created_at, actor_id, actor) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		nullID(projectID), level, kind, message, s.now(), aid, actor)
	return err
}

// EventFilter narrows ListEvents.
type EventFilter struct {
	RunID     int64  // only this run's events
	ProjectID int64  // only this project's events
	BeforeID  int64  // events older than this ID (pagination)
	Level     string // info | warn | error
	// Actor: "" (everyone), ActorSystem (automatic events),
	// ActorBuiltinAdmin, or "user:<id>" (issue #96).
	Actor string
	Limit int
}

// EventActor is one actor that appears in the log, for the filter.
type EventActor struct {
	Key   string
	Label string
}

// EventActors lists the people who appear in the log (of one project when
// projectID > 0), the latest name per user, sorted by name.
func (s *Store) EventActors(ctx context.Context, projectID int64) ([]EventActor, error) {
	q := `SELECT COALESCE(actor_id, 0), actor FROM events WHERE id IN (
		SELECT MAX(id) FROM events WHERE actor != ''`
	args := []any{}
	if projectID > 0 {
		q += ` AND project_id = ?`
		args = append(args, projectID)
	}
	q += ` GROUP BY COALESCE(actor_id, 0)) ORDER BY actor COLLATE NOCASE`
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventActor
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		label := name
		if id == 0 {
			label = name + " (built-in)"
		}
		out = append(out, EventActor{Key: actorKey(id, name), Label: label})
	}
	return out, rows.Err()
}

// ListEvents returns the newest events first.
func (s *Store) ListEvents(ctx context.Context, f EventFilter) ([]Event, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, run_id, COALESCE(project_id, 0), level, kind, message, created_at, COALESCE(actor_id, 0), actor FROM events WHERE 1 = 1`
	args := []any{}
	if f.RunID > 0 {
		q += ` AND run_id = ?`
		args = append(args, f.RunID)
	}
	if f.ProjectID > 0 {
		q += ` AND project_id = ?`
		args = append(args, f.ProjectID)
	}
	if f.BeforeID > 0 {
		q += ` AND id < ?`
		args = append(args, f.BeforeID)
	}
	if f.Level != "" {
		q += ` AND level = ?`
		args = append(args, f.Level)
	}
	switch {
	case f.Actor == ActorSystem:
		q += ` AND actor = ''`
	case f.Actor == ActorBuiltinAdmin:
		q += ` AND actor_id IS NULL AND actor != ''`
	case strings.HasPrefix(f.Actor, "user:"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(f.Actor, "user:"), 10, 64)
		q += ` AND actor_id = ?`
		args = append(args, id)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var rid sql.NullInt64
		if err := rows.Scan(&e.ID, &rid, &e.ProjectID, &e.Level, &e.Kind, &e.Message, &e.CreatedAt, &e.ActorID, &e.Actor); err != nil {
			return nil, err
		}
		if rid.Valid {
			v := rid.Int64
			e.RunID = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneEvents keeps only the newest keep events.
func (s *Store) PruneEvents(ctx context.Context, keep int) error {
	_, err := s.db.W.ExecContext(ctx,
		`DELETE FROM events WHERE id <= (SELECT id FROM events ORDER BY id DESC LIMIT 1 OFFSET ?)`, keep)
	return err
}
