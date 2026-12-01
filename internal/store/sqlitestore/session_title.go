package sqlitestore

import (
	"context"
	"database/sql"
	"strings"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/store"
)

const (
	provisionalTitleRunes    = 24
	finalTitleRunes          = 20
	titleQuoteChars          = "\"'`“”‘’「」《》"
	titleTrailingPunctuation = ".,:;!?。，：；！？…"
)

// Only the initial user turn owns the provisional title, including attachment-only input.
func startSessionTitleTx(ctx context.Context, tx *sql.Tx, msg *store.Message) error {
	title := provisionalTitleFromText(msg.Text)
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET title=?, pending_title_turn_id=?
        WHERE id=? AND title='' AND NOT EXISTS (SELECT 1 FROM messages WHERE session_id=? AND role='user')`,
		title, msg.TurnID, msg.SessionID, msg.SessionID)
	return notifySessionTitleTx(ctx, result, err, msg.SessionID, title)
}

func finishSessionTitleTx(ctx context.Context, tx *sql.Tx, msg *store.Message, title string) error {
	title = sanitizeTitle(title)
	if title == "" {
		return nil
	}
	if runes := []rune(title); len(runes) > finalTitleRunes {
		title = strings.TrimSpace(string(runes[:finalTitleRunes]))
	}
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET title=?, pending_title_turn_id='' WHERE id=? AND pending_title_turn_id=?`, title, msg.SessionID, msg.TurnID)
	return notifySessionTitleTx(ctx, result, err, msg.SessionID, title)
}

func notifySessionTitleTx(ctx context.Context, result sql.Result, err error, sessionID, title string) error {
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 || title == "" {
		return err
	}
	events := ctx.Value(transactionEventsKey{}).(*[]event.Event)
	*events = append(*events, event.Event{Kind: event.SessionTitled, SessionID: sessionID, Title: title})
	return nil
}

func sanitizeTitle(s string) string {
	s = firstLine(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	s = strings.Trim(s, titleQuoteChars)
	s = strings.TrimRight(s, titleTrailingPunctuation)
	return strings.TrimSpace(s)
}

func provisionalTitleFromText(text string) string {
	s := firstSentence(firstLine(strings.TrimSpace(text)))
	if s == "" {
		return ""
	}
	s = sanitizeTitle(strings.Join(strings.Fields(s), " "))
	return truncateRunesWithEllipsis(s, provisionalTitleRunes)
}

func firstLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if i := strings.IndexAny(s, "\n\r"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func firstSentence(s string) string {
	for i, r := range s {
		switch r {
		case '。', '！', '？', '.', '!', '?':
			if i > 0 {
				return strings.TrimSpace(s[:i])
			}
			return strings.TrimSpace(s)
		}
	}
	return strings.TrimSpace(s)
}

func truncateRunesWithEllipsis(s string, n int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= n {
		return string(runes)
	}
	return strings.TrimSpace(string(runes[:n])) + "…"
}
