package store

import (
	"context"
	"strings"
	"time"
)

// SettingNotifyBaseURL is the public origin used for run links in
// notifications when AGENTFLOW_BASE_URL is unset (issue #91).
const SettingNotifyBaseURL = "notify_base_url"

// NotifyTarget is where run notifications go (issue #91): the global target
// (ProjectID 0) or a project's override. URL and Token are secrets: never
// render them.
type NotifyTarget struct {
	ProjectID int64
	Kind      string   // notify.KindWebhook, KindNtfy, KindGotify, or KindOff (overrides only)
	URL       string   // secret
	Token     string   // secret
	Events    []string // subscribed run events, such as "run.failed"
	UpdatedAt time.Time
}

// Wants reports whether the target subscribes to event.
func (t NotifyTarget) Wants(event string) bool {
	for _, e := range t.Events {
		if e == event {
			return true
		}
	}
	return false
}

func scanNotifyTarget(sc interface{ Scan(...any) error }) (NotifyTarget, error) {
	var t NotifyTarget
	var events string
	err := sc.Scan(&t.ProjectID, &t.Kind, &t.URL, &t.Token, &events, &t.UpdatedAt)
	for _, e := range strings.Split(events, ",") {
		if e = strings.TrimSpace(e); e != "" {
			t.Events = append(t.Events, e)
		}
	}
	return t, err
}

// GetNotifyTarget returns the global target (projectID 0) or a project's
// override, or ErrNotFound.
func (s *Store) GetNotifyTarget(ctx context.Context, projectID int64) (NotifyTarget, error) {
	t, err := scanNotifyTarget(s.db.R.QueryRowContext(ctx,
		`SELECT project_id, kind, url, token, events, updated_at FROM notification_targets WHERE project_id = ?`, projectID))
	return t, mapErr(err)
}

// SaveNotifyTarget creates or replaces a target.
func (s *Store) SaveNotifyTarget(ctx context.Context, t NotifyTarget) error {
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO notification_targets (project_id, kind, url, token, events, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id) DO UPDATE SET kind = excluded.kind, url = excluded.url, token = excluded.token,
			events = excluded.events, updated_at = excluded.updated_at`,
		t.ProjectID, t.Kind, t.URL, t.Token, strings.Join(t.Events, ","), s.now())
	return mapErr(err)
}

// DeleteNotifyTarget removes a target (a project then uses the global one).
func (s *Store) DeleteNotifyTarget(ctx context.Context, projectID int64) error {
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM notification_targets WHERE project_id = ?`, projectID)
	return err
}

// ResolveNotifyTarget returns the target for a project's runs: its override
// if it has one, else the global target. ok is false when nothing should be
// sent (no target, or the override is "off").
func (s *Store) ResolveNotifyTarget(ctx context.Context, projectID int64) (t NotifyTarget, ok bool, err error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT project_id, kind, url, token, events, updated_at FROM notification_targets
		WHERE project_id IN (?, 0) ORDER BY project_id DESC LIMIT 1`, projectID)
	if err != nil {
		return t, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return t, false, rows.Err()
	}
	if t, err = scanNotifyTarget(rows); err != nil {
		return t, false, err
	}
	return t, t.Kind != "off" && t.URL != "", nil
}
