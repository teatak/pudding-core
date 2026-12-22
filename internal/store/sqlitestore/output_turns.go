package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/teatak/pudding-core/internal/store"
)

// Only index references. Attachment cleanup and undo/redo stay authoritative
// in messages and turn_file_change_states. Never scan pre-migration history.
func indexOutputTx(ctx context.Context, tx *sql.Tx, turnID, sessionID, messageID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO output_turns(turn_id,session_id) VALUES (?,?) ON CONFLICT(turn_id) DO NOTHING`, turnID, sessionID); err != nil {
		return err
	}
	if messageID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO output_messages(turn_id,message_id) VALUES (?,?)`, turnID, messageID)
	return err
}

// Avoid paging through ordinary web citations. Keep ambiguous Markdown
// for the same parser that handles links in the transcript.
func mayLinkFile(body string) bool {
	for {
		_, dest, found := strings.Cut(body, "](")
		if !found {
			return false
		}
		dest = strings.TrimPrefix(strings.TrimSpace(dest), "<")
		if !strings.HasPrefix(dest, "https://") && !strings.HasPrefix(dest, "http://") {
			return true
		}
		body = dest
	}
}

// A Studio result can include the entire document. Only revision identifiers
// are needed to recognize successful writes.
func outputRevision(content string) string {
	if !strings.Contains(content, `"revisionID"`) && !strings.Contains(content, `"revisionHash"`) {
		return ""
	}
	var revision struct {
		OK           *bool  `json:"ok,omitempty"`
		ItemID       string `json:"itemID,omitempty"`
		RevisionID   string `json:"revisionID,omitempty"`
		RevisionHash string `json:"revisionHash,omitempty"`
		Widget       *struct {
			ID string `json:"id"`
		} `json:"widget,omitempty"`
	}
	if json.Unmarshal([]byte(content), &revision) != nil || (revision.RevisionID == "" && revision.RevisionHash == "") {
		return ""
	}
	data, _ := json.Marshal(revision)
	return string(data)
}

// The UI applies the same Markdown and tool visibility rules as live output.
func outputParts(parts []store.ContentPart) []store.ContentPart {
	var result []store.ContentPart
	for _, p := range parts {
		switch p.Type {
		case store.ContentPartText:
			if !mayLinkFile(p.Text) {
				continue
			}
		case store.ContentPartToolResult:
			p.Content = outputRevision(p.Content)
			if p.Content == "" && len(p.Attachments) == 0 {
				continue
			}
			p = store.ContentPart{Type: p.Type, CallID: p.CallID, Name: p.Name, Ok: p.Ok, Content: p.Content, Attachments: p.Attachments}
		case store.ContentPartAttachment:
		default:
			continue
		}
		result = append(result, p)
	}
	return result
}

func (s *Store) ListOutputTurns(ctx context.Context, sessionID, before string, limit int) (*store.TurnPage, error) {
	page := &store.TurnPage{Turns: []*store.ConversationTurn{}}
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		query := `SELECT turn_id FROM output_turns WHERE session_id=?`
		args := []any{sessionID}
		if before != "" {
			query += ` AND seq < (SELECT seq FROM output_turns WHERE session_id=? AND turn_id=?)`
			args = append(args, sessionID, before)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY seq DESC LIMIT ?`, append(args, limit+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) > limit {
			page.HasMore = true
			ids = ids[:limit]
		}
		slices.Reverse(ids)
		changes, err := turnFileChangesForTurnsTx(ctx, tx, sessionID, ids)
		if err != nil {
			return err
		}
		states, err := turnFileChangeStatesForTurnsTx(ctx, tx, sessionID, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			turn, err := getTurnTx(ctx, tx, id)
			if err != nil {
				return err
			}
			messages, err := outputMessagesTx(ctx, tx, sessionID, id)
			if err != nil {
				return err
			}
			state := states[id]
			page.Turns = append(page.Turns, conversationTurnFromSQL(turn, messages, changes[id], state.state, state.revision))
		}
		return nil
	})
	return page, err
}

func outputMessagesTx(ctx context.Context, tx *sql.Tx, sessionID, turnID string) ([]*store.Message, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,session_id,turn_id,role,kind,'',parts,turn_index,'',client_message_id,interrupted,created_at
 FROM messages m WHERE session_id=? AND turn_id=?
 AND id IN (SELECT message_id FROM output_messages WHERE turn_id=?) ORDER BY turn_index,m.rowid`, sessionID, turnID, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []*store.Message
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msg.Parts = outputParts(msg.Parts)
		if len(msg.Parts) == 0 {
			continue
		}
		for i := range msg.Parts {
			part := &msg.Parts[i]
			if part.Type == store.ContentPartToolResult && part.Name == "" && part.CallID != "" {
				err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(parts,'$[0].name'),'') FROM messages
 WHERE turn_id=? AND kind='tool_use' AND json_extract(parts,'$[0].id')=? LIMIT 1`, turnID, part.CallID).Scan(&part.Name)
				if err != nil && err != sql.ErrNoRows {
					return nil, err
				}
			}
		}
		messages = append(messages, msg)
	}
	return messages, rows.Err()
}
