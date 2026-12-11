package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/store"
)

func searchFTSMessagesTx(ctx context.Context, tx *sql.Tx, sessionID, query string, limit int) ([]*store.Message, error) {
	search := func(fromWhereOrder string, args ...any) ([]*store.Message, error) {
		rows, err := tx.QueryContext(ctx, "SELECT "+messageSelectColumnsAliasM+fromWhereOrder+" LIMIT ?", append(args, limit)...)
		if err != nil {
			return nil, err
		}
		return collectSearchMessages(rows, nil, nil, limit)
	}
	match := func(expr string) ([]*store.Message, error) {
		return search(` FROM messages_fts f JOIN messages m ON m.rowid=f.rowid
			WHERE f.text MATCH ? AND m.session_id=? ORDER BY rank`, expr, sessionID)
	}

	parts := historyQueryParts(query)
	hasShort := false
	for _, part := range parts {
		hasShort = hasShort || part.short()
	}
	if !hasShort {
		// Let SQLite handle valid native expressions, including relevance ranking.
		hits, err := match(query)
		if !isHistoryQuerySyntaxError(err) {
			return hits, err
		}
	}
	if len(parts) > 1 && historyBoolean(parts[len(parts)-1].raw) {
		parts = parts[:len(parts)-1]
	}
	words := make([]string, 0, len(parts))
	hasIndexed := false
	for i := range parts {
		part := &parts[i]
		if part.operand() {
			word := part.quoted()
			hasIndexed = hasIndexed || (!part.short() && part.literal != "")
			// A compound such as NEAR(...), or a phrase joined with '+', may
			// already be valid FTS. Let SQLite decide before quoting it.
			if !part.short() && part.raw != word && strings.ContainsAny(part.literal, `()+:{}"*^`) {
				var rowID int64
				err := tx.QueryRowContext(ctx, "SELECT rowid FROM messages_fts WHERE text MATCH ? AND rowid=0", part.raw).Scan(&rowID)
				switch {
				case err == nil || errors.Is(err, sql.ErrNoRows):
					word = part.raw
				case !isHistoryQuerySyntaxError(err):
					return nil, fmt.Errorf("check history search term: %w", err)
				}
			}
			part.fts = word
		}
		words = append(words, part.fts)
	}
	repaired := strings.Join(words, " ")
	const newest = "m.created_at DESC, m.rowid DESC"
	if hasShort {
		if where, args, ok := shortHistoryFilter(parts); ok {
			order := newest
			if hasIndexed {
				// Preserve the rank of indexed hits before filling the limit with
				// matches that only the short-literal predicates can find.
				order = `(SELECT rank FROM messages_fts WHERE rowid=m.rowid AND text MATCH ?) NULLS LAST, ` + newest
				args = append(args, repaired)
			}
			hits, err := search(" FROM messages m WHERE m.session_id=? AND ("+where+") ORDER BY "+order, append([]any{sessionID}, args...)...)
			if !isHistoryQuerySyntaxError(err) {
				return hits, err
			}
		}
	} else if repaired != query {
		hits, err := match(repaired)
		if !isHistoryQuerySyntaxError(err) {
			return hits, err
		}
	}
	// An unrecoverable expression can still be present verbatim in a message.
	// Keep its punctuation and operands together instead of widening the search.
	return search(" FROM messages m WHERE m.session_id=? AND instr(lower(m.text), lower(?))>0 ORDER BY "+newest, sessionID, query)
}

func isHistoryQuerySyntaxError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "fts5: syntax error") || msg == "unterminated string" ||
		strings.HasPrefix(msg, "no such column:") || strings.HasPrefix(msg, "unknown special query") ||
		strings.HasPrefix(msg, "expected integer, got ")
}

type historyQueryPart struct {
	raw, fts, literal string
	initial, prefix   bool
}

func (p historyQueryPart) short() bool {
	return p.literal != "" && utf8.RuneCountInString(p.literal) < 3
}

func historyBoolean(raw string) bool {
	return raw == "AND" || raw == "OR" || raw == "NOT"
}

func (p historyQueryPart) operand() bool {
	return !historyBoolean(p.raw) && p.raw != "(" && p.raw != ")"
}

func (p historyQueryPart) quoted() string {
	word := `"` + strings.ReplaceAll(p.literal, `"`, `""`) + `"`
	if p.initial {
		word = "^" + word
	}
	if p.prefix {
		word += "*"
	}
	return word
}

// messages_fts has one searchable column. Its positive filter applies equally
// to an indexed phrase, a short literal, or a parenthesized group.
var historyTextColumn = regexp.MustCompile(`(?i)^(text|"text"|\{\s*(text|"text")\s*\})\s*:\s*`)

func historyQueryParts(query string) []historyQueryPart {
	var parts []historyQueryPart
	for query = strings.TrimSpace(query); query != ""; {
		if col := historyTextColumn.FindString(query); col != "" && len(col) < len(query) {
			query = query[len(col):]
		}
		end := historyWordEnd(query)
		raw := query[:end]
		query = strings.TrimLeftFunc(query[end:], unicode.IsSpace)
		part := historyQueryPart{raw: raw, fts: raw}
		if part.operand() {
			word := raw
			if strings.HasPrefix(word, "^") && len(word) > 1 {
				word = strings.TrimSpace(word[1:])
				part.initial = true
			}
			if strings.HasSuffix(word, "*") && len(word) > 1 {
				word = strings.TrimSpace(word[:len(word)-1])
				part.prefix = true
			}
			if strings.HasPrefix(word, `"`) {
				word = strings.TrimPrefix(word, `"`)
				word = strings.TrimSuffix(word, `"`)
				word = strings.ReplaceAll(word, `""`, `"`)
			}
			part.literal = word
		}
		parts = append(parts, part)
	}
	return parts
}

// Keep quoted phrases, phrase operators, NEAR calls and parentheses inside
// paths (app/(auth)/page.tsx) together. Standalone parentheses group operands.
func historyWordEnd(s string) int {
	if s[0] == '(' || s[0] == ')' {
		return 1
	}
	quoted, depth := false, 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '"':
			quoted = !quoted
		case quoted:
		case r == '(':
			if historyBoolean(s[:i]) {
				return i
			}
			depth++
		case r == ')':
			if depth == 0 {
				return i
			}
			depth--
		case depth == 0 && unicode.IsSpace(r):
			head, tail := s[:i], strings.TrimLeftFunc(s[i:], unicode.IsSpace)
			joined := head == "^" || (head == "NEAR" && strings.HasPrefix(tail, "(")) ||
				strings.HasPrefix(tail, "+") || strings.HasPrefix(tail, "*") ||
				(strings.HasSuffix(head, "+") && !strings.HasSuffix(head, "++"))
			if tail == "" || !joined {
				return i
			}
			i = len(s) - len(tail)
			continue
		}
		i += size
	}
	return len(s)
}

// FTS5's trigram index has no entries for one- or two-character operands.
// Keep those predicates in the same Boolean expression as the indexed terms.
// Only fixed operators enter the SQL; every search term is bound as data.
func shortHistoryFilter(parts []historyQueryPart) (string, []any, bool) {
	var where strings.Builder
	var args []any
	depth, needOperand := 0, true
	for i := 0; i < len(parts); {
		part := parts[i]
		switch {
		case part.raw == "(" && needOperand:
			depth++
			where.WriteByte('(')
		case part.raw == ")" && !needOperand && depth > 0:
			depth--
			where.WriteByte(')')
		case historyBoolean(part.raw) && !needOperand:
			if part.raw == "NOT" {
				where.WriteString(" AND NOT ")
			} else {
				where.WriteString(" " + part.raw + " ")
			}
			needOperand = true
		case part.operand() && needOperand:
			// In FTS5 an implicit AND binds tighter than a binary NOT.
			where.WriteByte('(')
			for start := i; i < len(parts) && parts[i].operand(); i++ {
				if i != start {
					where.WriteString(" AND ")
				}
				p := parts[i]
				if !p.short() {
					where.WriteString("m.rowid IN (SELECT rowid FROM messages_fts WHERE text MATCH ?)")
					args = append(args, p.fts)
				} else {
					where.WriteString("instr(lower(m.text), lower(?))")
					if p.initial {
						where.WriteString("=1")
					} else {
						where.WriteString(">0")
					}
					args = append(args, p.literal)
				}
			}
			where.WriteByte(')')
			needOperand = false
			continue
		default:
			return "", nil, false
		}
		i++
	}
	return where.String(), args, depth == 0 && !needOperand
}
