package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/store"
)

func (s *Store) GetLocalAgentState(ctx context.Context, id, provider, accountID string) (*store.LocalAgentState, error) {
	var data []byte
	err := s.readDB.QueryRowContext(ctx, `SELECT state FROM local_agent_sessions WHERE session_id=? AND provider=? AND account_id=?`, id, provider, accountID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var state store.LocalAgentState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	state.Provider, state.AccountID = provider, accountID
	return &state, nil
}
func (s *Store) PutLocalAgentState(ctx context.Context, state *store.LocalAgentState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Legacy and assistant sessions can start without an explicit selection.
		// A finishing turn must never overwrite a later account choice.
		if state.Provider == "local_agent:codex" && state.AccountID != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET codex_account_id=? WHERE id=? AND codex_account_id=''", state.AccountID, state.SessionID); err != nil {
				return err
			}
		}
		// Keep every context owned by this chat, including contexts replaced
		// after a working-directory change. Archiving preserves ownership.
		if state.Provider == acp.Provider && state.AgentSessionID != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO agy_conversations(agent_session_id,session_id)
				VALUES(?,?) ON CONFLICT(agent_session_id) DO NOTHING`, state.AgentSessionID, state.SessionID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO local_agent_sessions(session_id,provider,account_id,state) VALUES(?,?,?,?) ON CONFLICT(session_id,provider,account_id) DO UPDATE SET state=excluded.state`, state.SessionID, state.Provider, state.AccountID, string(data))
		return err
	})
}

// A NULL owner means either a disposable conversation, or a chat whose
// permanent deletion committed. Archived chats still have an owner.
func (s *Store) QueueAgyCleanup(ctx context.Context, agentID string, after time.Time) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO agy_conversations(agent_session_id,cleanup_after) VALUES(?,?)
			ON CONFLICT(agent_session_id) DO UPDATE SET cleanup_after=excluded.cleanup_after WHERE session_id IS NULL`, agentID, unixMS(after))
		return err
	})
}

func (s *Store) ListAgyCleanup(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT agent_session_id FROM agy_conversations
		WHERE session_id IS NULL AND cleanup_after<=? ORDER BY cleanup_after,agent_session_id`, unixMS(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) FinishAgyCleanup(ctx context.Context, agentID string) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM agy_conversations WHERE agent_session_id=? AND session_id IS NULL`, agentID)
		return err
	})
}

func (s *Store) LookupSubmission(ctx context.Context, sessionID, clientID string) (*store.Turn, *store.QueuedInput, error) {
	turn, err := scanTurn(s.readDB.QueryRowContext(ctx, `SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM turns WHERE session_id=? AND client_message_id=?`, sessionID, clientID))
	if err == nil {
		return turn, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	queued, err := scanQueuedInput(s.readDB.QueryRowContext(ctx, `SELECT session_id,client_message_id,text,parts,status,provider,model,mode,model_config,turn_id,created_at,updated_at FROM queued_inputs WHERE session_id=? AND client_message_id=?`, sessionID, clientID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	return nil, queued, err
}

// Keep the notice with the canonical turn and publish it in the same commit.
func (s *Store) RecordLocalAgentContext(ctx context.Context, sessionID, turnID string, notice store.LocalAgentContext) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, turnID)
		if err != nil {
			return err
		}
		if turn.SessionID != sessionID {
			return store.ErrNotFound
		}
		if turn.Status != store.TurnRunning {
			return errors.New("local agent context requires a running turn")
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(turn.ModelConfig, &config); err != nil {
			return err
		}
		if config == nil {
			config = make(map[string]json.RawMessage)
		}
		payload, err := json.Marshal(notice)
		if err != nil {
			return err
		}
		config["localAgentContext"] = payload
		data, err := json.Marshal(config)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET model_config=? WHERE id=?`, string(data), turnID); err != nil {
			return err
		}
		return insertEventTx(ctx, tx, &event.Event{Kind: event.TurnLocalAgentContext, SessionID: sessionID, TurnID: turnID, Payload: payload})
	})
}

// HasAgentUsage includes archived conversations, secondary roles and sessions
// whose active model has since changed. No conversation data is rewritten.
func (s *Store) HasAgentUsage(ctx context.Context, provider string) (bool, error) {
	defer s.readLock()()
	var used bool
	err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM local_agent_sessions WHERE provider=?1)
 OR EXISTS(SELECT 1 FROM sessions WHERE provider=?1 OR json_extract(execution_model,'$.provider')=?1 OR json_extract(approval_model,'$.provider')=?1)
 OR EXISTS(SELECT 1 FROM turns WHERE provider=?1)
 OR EXISTS(SELECT 1 FROM queued_inputs WHERE provider=?1)`, provider).Scan(&used)
	return used, err
}
