package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Keys of the built-in agents (issue #122, agents.builtin). Their name,
// role and prompt are defined in code (seed.BuiltinAgents) and cannot be
// changed; their model, effort, max tokens and chat switch can.
const (
	BuiltinCoder      = "coder"
	BuiltinSummarizer = "summarizer"
)

// ErrBuiltinAgent is returned when deleting a built-in agent (issue #122).
var ErrBuiltinAgent = errors.New("built-in agents cannot be deleted")

// Agent is a reusable Claude persona used by workflow steps.
type Agent struct {
	ID           int64
	Name         string
	Role         string
	Model        string
	Effort       string
	MaxTokens    int64
	SystemPrompt string
	ChatEnabled  bool // offered on the chat page (issue #37)
	// SkipBasePrompt sends SystemPrompt alone, without the implicit base
	// prompt (issue #44).
	SkipBasePrompt bool
	// BaseModules are the base prompt modules the agent receives
	// (comma-separated keys of prompt.Modules, issue #53).
	BaseModules string
	// Builtin is the key of a built-in agent (BuiltinCoder, ...; issue
	// #122), "" for an ordinary agent.
	Builtin   string
	CreatedAt time.Time
	UpdatedAt time.Time

	StepCount int // number of workflow steps using the agent (ListAgents only)
}

// IsBuiltin reports whether a is a built-in agent (issue #122).
func (a Agent) IsBuiltin() bool { return a.Builtin != "" }

const agentCols = `a.id, a.name, a.role, a.model, a.effort, a.max_tokens, a.system_prompt, a.chat_enabled, a.skip_base_prompt, a.base_modules, a.builtin, a.created_at, a.updated_at`

func scanAgent(sc interface{ Scan(...any) error }, extra ...any) (Agent, error) {
	var a Agent
	dest := append([]any{&a.ID, &a.Name, &a.Role, &a.Model, &a.Effort, &a.MaxTokens, &a.SystemPrompt, &a.ChatEnabled, &a.SkipBasePrompt, &a.BaseModules, &a.Builtin, &a.CreatedAt, &a.UpdatedAt}, extra...)
	return a, sc.Scan(dest...)
}

// ListAgents returns all agents ordered by name.
func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+agentCols+`,
		(SELECT COUNT(*) FROM workflow_steps ws WHERE ws.agent_id = a.id)
		FROM agents a ORDER BY a.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var n int
		a, err := scanAgent(rows, &n)
		if err != nil {
			return nil, err
		}
		a.StepCount = n
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAgent returns one agent.
func (s *Store) GetAgent(ctx context.Context, id int64) (Agent, error) {
	a, err := scanAgent(s.db.R.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a WHERE a.id = ?`, id))
	return a, mapErr(err)
}

// CreateAgent inserts a and returns its ID.
func (s *Store) CreateAgent(ctx context.Context, a Agent) (int64, error) {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO agents
		(name, role, model, effort, max_tokens, system_prompt, chat_enabled, skip_base_prompt, base_modules, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.Name, a.Role, a.Model, a.Effort, a.MaxTokens, a.SystemPrompt, boolInt(a.ChatEnabled), boolInt(a.SkipBasePrompt), baseModules(a.BaseModules), now, now)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

// UpdateAgent saves changes to an agent. A built-in agent keeps its name,
// role, prompt and base prompt settings (issue #122): only its model,
// effort, max tokens and chat switch are saved.
func (s *Store) UpdateAgent(ctx context.Context, a Agent) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE agents SET
		name = CASE WHEN builtin = '' THEN ? ELSE name END,
		role = CASE WHEN builtin = '' THEN ? ELSE role END,
		model = ?, effort = ?, max_tokens = ?,
		system_prompt = CASE WHEN builtin = '' THEN ? ELSE system_prompt END,
		chat_enabled = ?,
		skip_base_prompt = CASE WHEN builtin = '' THEN ? ELSE skip_base_prompt END,
		base_modules = CASE WHEN builtin = '' THEN ? ELSE base_modules END,
		updated_at = ? WHERE id = ?`,
		a.Name, a.Role, a.Model, a.Effort, a.MaxTokens, a.SystemPrompt, boolInt(a.ChatEnabled), boolInt(a.SkipBasePrompt), baseModules(a.BaseModules), s.now(), a.ID)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// ListChatAgents returns the agents offered on the chat page, by name.
func (s *Store) ListChatAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+agentCols+` FROM agents a WHERE a.chat_enabled = 1 ORDER BY a.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteAgent removes an agent. It fails with ErrInUse while workflow steps
// use it and with ErrBuiltinAgent for a built-in agent (issue #122).
func (s *Store) DeleteAgent(ctx context.Context, id int64) error {
	var builtin string
	if err := s.db.R.QueryRowContext(ctx, `SELECT builtin FROM agents WHERE id = ?`, id).Scan(&builtin); err != nil {
		return mapErr(err)
	}
	if builtin != "" {
		return ErrBuiltinAgent
	}
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM agents WHERE id = ? AND builtin = ''`, id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// BuiltinAgent returns the built-in agent with key (issue #122).
func (s *Store) BuiltinAgent(ctx context.Context, key string) (Agent, error) {
	a, err := scanAgent(s.db.R.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a WHERE a.builtin = ?`, key))
	return a, mapErr(err)
}

// EnsureBuiltinAgent makes a (whose Builtin is set) exist with its name,
// role, prompt and base modules as defined in code (issue #122), on every
// start. A new row gets a's model, effort and max tokens; an existing one
// keeps the administrator's. An ordinary agent that already holds the name
// becomes the built-in agent, keeping its steps. It reports whether a row
// was created or changed.
func (s *Store) EnsureBuiltinAgent(ctx context.Context, a Agent) (bool, error) {
	if a.Builtin == "" {
		return false, errors.New("EnsureBuiltinAgent: no builtin key")
	}
	changed := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM agents WHERE builtin = ?`, a.Builtin).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT id FROM agents WHERE name = ? AND builtin = ''`, a.Name).Scan(&id)
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err := tx.ExecContext(ctx, `INSERT INTO agents
				(name, role, model, effort, max_tokens, system_prompt, base_modules, builtin, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				a.Name, a.Role, a.Model, a.Effort, a.MaxTokens, a.SystemPrompt, baseModules(a.BaseModules), a.Builtin, now, now)
			changed = err == nil
			return err
		case err != nil:
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE agents SET name = ?, role = ?, system_prompt = ?, base_modules = ?, skip_base_prompt = 0,
			builtin = ?, updated_at = ?
			WHERE id = ? AND NOT (name = ? AND role = ? AND system_prompt = ? AND base_modules = ? AND skip_base_prompt = 0 AND builtin = ?)`,
			a.Name, a.Role, a.SystemPrompt, baseModules(a.BaseModules), a.Builtin, now,
			id, a.Name, a.Role, a.SystemPrompt, baseModules(a.BaseModules), a.Builtin)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		return nil
	})
	return changed, mapErr(err)
}

// AgentRework says, for the one-time removal of the old agents (issue
// #122), which built-in agent takes over the workflow steps of each removed
// agent.
type AgentRework struct {
	Coder, Summarizer int64 // built-in agent IDs
	// ToSummarizer names (case-insensitively) the old agents whose steps
	// move to the Summarizer; every other agent's steps move to the Coder.
	ToSummarizer []string
}

// ReworkAgentsOnce removes every ordinary agent the first time it is called
// with flag (issue #122): their workflow steps move to the built-in agents
// as rw says (the internal Resolve and docs workflows are then given their
// built-in profiles by the workflow sync), chats that used them fall back to a model (the foreign key
// sets chats.agent_id NULL), and the agents are deleted. Runs are not
// affected: they execute from their snapshots. It returns how many agents
// were removed.
func (s *Store) ReworkAgentsOnce(ctx context.Context, flag string, rw AgentRework) (int, error) {
	removed := 0
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings WHERE key = ?`, flag).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if rw.Coder == 0 || rw.Summarizer == 0 {
			return errors.New("rework agents: built-in agents missing")
		}
		now := s.now()
		for _, name := range rw.ToSummarizer {
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps SET agent_id = ?
				WHERE agent_id IN (SELECT id FROM agents WHERE builtin = '' AND lower(name) = ?)`, rw.Summarizer, strings.ToLower(name)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps SET agent_id = ?
			WHERE agent_id IN (SELECT id FROM agents WHERE builtin = '')`, rw.Coder); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE builtin = ''`)
		if err != nil {
			return err
		}
		k, _ := res.RowsAffected()
		removed = int(k)
		_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, 'true', ?)`, flag, now)
		return err
	})
	return removed, err
}

// copyName returns the first of "<name> (copy)", "<name> (copy 2)", ... for
// which taken reports false, keeping the result within limit runes.
func copyName(name string, limit int, taken func(string) (bool, error)) (string, error) {
	for i := 1; i < 1000; i++ {
		suffix := " (copy)"
		if i > 1 {
			suffix = fmt.Sprintf(" (copy %d)", i)
		}
		base := []rune(name)
		if n := limit - len([]rune(suffix)); len(base) > n {
			base = base[:n]
		}
		candidate := string(base) + suffix
		t, err := taken(candidate)
		if err != nil {
			return "", err
		}
		if !t {
			return candidate, nil
		}
	}
	return "", ErrConflict
}

// CloneAgent copies an agent under an unused "<name> (copy)" name and
// returns the new agent's ID.
func (s *Store) CloneAgent(ctx context.Context, id int64) (int64, error) {
	var newID int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		a, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents a WHERE a.id = ?`, id))
		if err != nil {
			return err
		}
		name, err := copyName(a.Name, 100, func(n string) (bool, error) {
			var c int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE name = ?`, n).Scan(&c)
			return c > 0, err
		})
		if err != nil {
			return err
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO agents
			(name, role, model, effort, max_tokens, system_prompt, chat_enabled, skip_base_prompt, base_modules, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			name, a.Role, a.Model, a.Effort, a.MaxTokens, a.SystemPrompt, boolInt(a.ChatEnabled), boolInt(a.SkipBasePrompt), baseModules(a.BaseModules), now, now)
		if err != nil {
			return err
		}
		newID, err = res.LastInsertId()
		return err
	})
	return newID, mapErr(err)
}

// AllBaseModules is every base prompt module (prompt.AllModules), the
// default for agents that do not choose (issue #53).
const AllBaseModules = "core,app,copperforge"

// baseModules stores an unset module selection as every module. An agent
// that wants no modules at all opts out with SkipBasePrompt.
func baseModules(m string) string {
	if m == "" {
		return AllBaseModules
	}
	return m
}
