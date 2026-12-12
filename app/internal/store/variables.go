package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Variable is a named input of a workflow. Each run snapshots a value for
// every variable (the default unless the run supplies one); prompts read it
// as {{.Vars.<name>}} and step conditions can test it.
type Variable struct {
	ID          int64
	WorkflowID  int64
	Position    int
	Name        string
	Default     string
	Description string
	Choices     []string // allowed values; empty = free text
}

// Limits for variables.
const (
	MaxVariableValue = 20000
	MaxVariables     = 50
)

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// ValidVariableName reports whether name can be used as {{.Vars.<name>}}.
func ValidVariableName(name string) bool { return variableName.MatchString(name) }

// ErrInvalidVariable is wrapped by errors about run variable values.
var ErrInvalidVariable = errors.New("invalid variable")

// Allows reports whether value is acceptable for the variable.
func (v Variable) Allows(value string) bool {
	if len(v.Choices) == 0 {
		return true
	}
	for _, c := range v.Choices {
		if c == value {
			return true
		}
	}
	return false
}

func joinChoices(c []string) string { return strings.Join(c, "\n") }

func splitChoices(s string) []string {
	var out []string
	for _, c := range strings.Split(s, "\n") {
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}
	return out
}

const variableSelect = `SELECT id, workflow_id, position, name, default_value, description, choices FROM workflow_variables`

func scanVariable(sc interface{ Scan(...any) error }) (Variable, error) {
	var v Variable
	var choices string
	err := sc.Scan(&v.ID, &v.WorkflowID, &v.Position, &v.Name, &v.Default, &v.Description, &choices)
	v.Choices = splitChoices(choices)
	return v, err
}

type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func listVariables(ctx context.Context, q querier, workflowID int64) ([]Variable, error) {
	rows, err := q.QueryContext(ctx, variableSelect+` WHERE workflow_id = ? ORDER BY position, id`, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Variable
	for rows.Next() {
		v, err := scanVariable(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ListVariables returns a workflow's variables in order.
func (s *Store) ListVariables(ctx context.Context, workflowID int64) ([]Variable, error) {
	return listVariables(ctx, s.db.R, workflowID)
}

// GetVariable returns one variable, scoped to its workflow.
func (s *Store) GetVariable(ctx context.Context, workflowID, id int64) (Variable, error) {
	v, err := scanVariable(s.db.R.QueryRowContext(ctx, variableSelect+` WHERE workflow_id = ? AND id = ?`, workflowID, id))
	return v, mapErr(err)
}

// CreateVariable appends a variable to the workflow.
func (s *Store) CreateVariable(ctx context.Context, v Variable) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var pos, n int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) + 1, COUNT(*) FROM workflow_variables WHERE workflow_id = ?`,
			v.WorkflowID).Scan(&pos, &n); err != nil {
			return err
		}
		if n >= MaxVariables {
			return fmt.Errorf("%w: a workflow can have at most %d variables", ErrInvalidVariable, MaxVariables)
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO workflow_variables
			(workflow_id, position, name, default_value, description, choices, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, v.WorkflowID, pos, v.Name, v.Default, v.Description, joinChoices(v.Choices), now, now)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return touchWorkflow(ctx, tx, v.WorkflowID, now)
	})
	if errors.Is(err, ErrInvalidVariable) {
		return 0, err
	}
	return id, mapErr(err)
}

// UpdateVariable saves a variable's fields (not its position).
func (s *Store) UpdateVariable(ctx context.Context, v Variable) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE workflow_variables SET name = ?, default_value = ?, description = ?, choices = ?, updated_at = ?
			WHERE id = ? AND workflow_id = ?`, v.Name, v.Default, v.Description, joinChoices(v.Choices), now, v.ID, v.WorkflowID)
		if err != nil {
			return err
		}
		if err := affected(res); err != nil {
			return err
		}
		return touchWorkflow(ctx, tx, v.WorkflowID, now)
	}))
}

// DeleteVariable removes a variable.
func (s *Store) DeleteVariable(ctx context.Context, workflowID, id int64) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM workflow_variables WHERE id = ? AND workflow_id = ?`, id, workflowID)
		if err != nil {
			return err
		}
		if err := affected(res); err != nil {
			return err
		}
		return touchWorkflow(ctx, tx, workflowID, s.now())
	}))
}

// ResolveVariables merges supplied values over the defaults. Unknown names,
// values outside a variable's choices and over-long values are errors
// wrapping ErrInvalidVariable.
func ResolveVariables(defs []Variable, supplied map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(defs))
	known := make(map[string]Variable, len(defs))
	for _, d := range defs {
		out[d.Name] = d.Default
		known[d.Name] = d
	}
	var unknown []string
	for name, val := range supplied {
		d, ok := known[name]
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		if len([]rune(val)) > MaxVariableValue {
			return nil, fmt.Errorf("%w: value of %s is too long (%d characters max)", ErrInvalidVariable, name, MaxVariableValue)
		}
		if !d.Allows(val) {
			return nil, fmt.Errorf("%w: %s must be one of %s", ErrInvalidVariable, name, strings.Join(d.Choices, ", "))
		}
		out[name] = val
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("%w: this workflow has no variable named %s", ErrInvalidVariable, strings.Join(unknown, ", "))
	}
	return out, nil
}
