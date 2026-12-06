package sqlitestore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/teatak/pudding-core/internal/store"
)

func (s *Store) CreateSessionOnce(ctx context.Context, requestID string, session *store.Session) (*store.Session, error) {
	if requestID == "" {
		return nil, store.ErrInvalidSession
	}
	if err := store.NormalizeRootSession(session); err != nil {
		return nil, err
	}
	newID := store.RequestSessionID(requestID)
	legacyID := store.LegacyRequestSessionID(requestID)
	var out *store.Session
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionSelectColumnsAliasS+` FROM sessions s WHERE s.id=?`, newID))
		if errors.Is(err, sql.ErrNoRows) {
			out, err = scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionSelectColumnsAliasS+` FROM sessions s WHERE s.id=?`, legacyID))
		}
		if err == nil {
			if out.ArchivedAt != nil {
				return store.ErrNotFound
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// The existing primary key holds the durable creation identity. Its separate
		// namespace avoids collisions with random IDs via domain-separated digest.
		session.ID = newID
		if err := createSessionTx(ctx, tx, session); err != nil {
			return err
		}
		out, err = getSessionTx(ctx, tx, session.ID)
		return err
	})
	return out, err
}
