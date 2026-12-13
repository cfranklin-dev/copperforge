package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// Ticket questions (issue #106): before a ticket trigger starts its
// workflow, an interpreter model call may ask the portal submitter for
// missing information. The questions are model output steered by untrusted
// ticket text; Copperforge validates them before storing them here and
// validates the answers against them.

// Question field types.
const (
	QuestionText     = "text"     // one line
	QuestionTextarea = "textarea" // several lines
	QuestionChoice   = "choice"   // one of Options
	QuestionYesNo    = "yesno"    // "yes" or "no"
)

// QuestionTypes lists the valid field types.
var QuestionTypes = []string{QuestionText, QuestionTextarea, QuestionChoice, QuestionYesNo}

// Ticket question states.
const (
	QuestionsPending  = "pending"  // waiting for the submitter's answers
	QuestionsAnswered = "answered" // answered; the workflow was started
	QuestionsSkipped  = "skipped"  // an administrator started the workflow without answers
	QuestionsNone     = "none"     // nothing was missing
	QuestionsFailed   = "failed"   // the interpreter failed; the workflow started as before
)

// QuestionField is one form field the interpreter asked for. ID is assigned
// by Copperforge (q1, q2, ...), never by the model.
type QuestionField struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Type     string   `json:"type"`
	Help     string   `json:"help,omitempty"`
	Options  []string `json:"options,omitempty"`
	Required bool     `json:"required,omitempty"`
}

// TicketQuestions is the interpreter's result for a ticket, with the token
// usage of the call that produced it.
type TicketQuestions struct {
	ID       int64
	TicketID int64
	// Round is 0 for the ticket itself and N for its Nth follow-up
	// (issue #190).
	Round      int
	State      string
	Intent     string // the interpreter's summary of the request; shown to administrators only
	Fields     []QuestionField
	Answers    map[string]string // by field ID
	CreatedAt  time.Time
	AnsweredAt *time.Time
	ModelUsage
}

// Pending reports whether the questions still wait for answers.
func (q TicketQuestions) Pending() bool { return q.State == QuestionsPending }

// Asked reports whether the submitter was asked anything.
func (q TicketQuestions) Asked() bool { return len(q.Fields) > 0 }

// AddTicketQuestions records the interpreter's result for a ticket's round.
// A round has at most one; a second wraps ErrConflict.
func (s *Store) AddTicketQuestions(ctx context.Context, q TicketQuestions) (int64, error) {
	fields, err := json.Marshal(q.Fields)
	if err != nil {
		return 0, err
	}
	if q.Fields == nil {
		fields = []byte("[]")
	}
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO ticket_questions
		(ticket_id, round, state, intent, fields, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		q.TicketID, q.Round, q.State, q.Intent, string(fields), q.Model, q.Input, q.CacheRead, q.CacheWrite, q.Output, s.now())
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

const ticketQuestionCols = `id, ticket_id, round, state, intent, fields, answers, model,
	input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at, answered_at`

func scanTicketQuestions(sc interface{ Scan(...any) error }) (TicketQuestions, error) {
	var q TicketQuestions
	var fields, answers string
	var answered sql.NullTime
	err := sc.Scan(&q.ID, &q.TicketID, &q.Round, &q.State, &q.Intent, &fields, &answers,
		&q.Model, &q.Input, &q.CacheRead, &q.CacheWrite, &q.Output, &q.CreatedAt, &answered)
	if err != nil {
		return q, mapErr(err)
	}
	q.AnsweredAt = nullTime(answered)
	if err := json.Unmarshal([]byte(fields), &q.Fields); err != nil {
		return q, fmt.Errorf("ticket %d questions: %w", q.TicketID, err)
	}
	if err := json.Unmarshal([]byte(answers), &q.Answers); err != nil {
		return q, fmt.Errorf("ticket %d answers: %w", q.TicketID, err)
	}
	return q, nil
}

// GetTicketQuestions returns a ticket's latest round of questions, or
// ErrNotFound.
func (s *Store) GetTicketQuestions(ctx context.Context, ticketID int64) (TicketQuestions, error) {
	return scanTicketQuestions(s.db.R.QueryRowContext(ctx, `SELECT `+ticketQuestionCols+`
		FROM ticket_questions WHERE ticket_id = ? ORDER BY round DESC LIMIT 1`, ticketID))
}

// ListTicketQuestions returns every round of a ticket's questions, oldest
// first.
func (s *Store) ListTicketQuestions(ctx context.Context, ticketID int64) ([]TicketQuestions, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+ticketQuestionCols+`
		FROM ticket_questions WHERE ticket_id = ? ORDER BY round`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TicketQuestions
	for rows.Next() {
		q, err := scanTicketQuestions(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// ResolveTicketQuestions moves a ticket's pending questions to state
// (QuestionsAnswered with the answers, or QuestionsSkipped). Only one caller
// wins: questions that are no longer pending wrap ErrConflict, so a double
// submit cannot start the workflow twice. No questions is ErrNotFound.
func (s *Store) ResolveTicketQuestions(ctx context.Context, ticketID int64, state string, answers map[string]string) error {
	if state != QuestionsAnswered && state != QuestionsSkipped {
		return fmt.Errorf("invalid ticket question state %q", state)
	}
	if answers == nil {
		answers = map[string]string{}
	}
	b, err := json.Marshal(answers)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE ticket_questions SET state = ?, answers = ?, answered_at = ?
			WHERE ticket_id = ? AND state = 'pending'`, state, string(b), now, ticketID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			var cur string
			err := tx.QueryRowContext(ctx, `SELECT state FROM ticket_questions WHERE ticket_id = ? ORDER BY round DESC LIMIT 1`, ticketID).Scan(&cur)
			if err != nil {
				return mapErr(err)
			}
			return fmt.Errorf("%w: ticket %d questions are %s", ErrConflict, ticketID, cur)
		}
		_, err = tx.ExecContext(ctx, `UPDATE tickets SET updated_at = ? WHERE id = ?`, now, ticketID)
		return err
	})
}

// ProjectInterpreterUsage totals the tokens of the ticket interpreter (issue
// #106), the scope checks and the drafted scope changes (issue #176) of a
// project per model. It is not run usage, so it is
// not part of the project's spend cap.
func (s *Store) ProjectInterpreterUsage(ctx context.Context, projectID int64) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT q.model, 0, SUM(q.input_tokens), SUM(q.cache_read_tokens), SUM(q.cache_write_tokens), SUM(q.output_tokens)
		FROM (SELECT t.project_id, tq.model, tq.input_tokens, tq.cache_read_tokens, tq.cache_write_tokens, tq.output_tokens
				FROM ticket_questions tq JOIN tickets t ON t.id = tq.ticket_id
			UNION ALL
			SELECT t.project_id, ts.model, ts.input_tokens, ts.cache_read_tokens, ts.cache_write_tokens, ts.output_tokens
				FROM ticket_scope ts JOIN tickets t ON t.id = ts.ticket_id
			UNION ALL
			SELECT project_id, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens FROM scope_changes) q
		WHERE q.project_id = ?
		GROUP BY q.model HAVING SUM(q.input_tokens + q.cache_read_tokens + q.cache_write_tokens + q.output_tokens) > 0
		ORDER BY q.model`, projectID)
	if err != nil {
		return nil, err
	}
	return scanUsage(rows)
}

// SetProjectTicketInterpreter turns the ticket interpreter on or off for a
// project (issue #106).
func (s *Store) SetProjectTicketInterpreter(ctx context.Context, id int64, on bool) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET ticket_interpreter = ?, updated_at = ? WHERE id = ?`,
		boolInt(on), s.now(), id)
	if err != nil {
		return err
	}
	return affected(res)
}
