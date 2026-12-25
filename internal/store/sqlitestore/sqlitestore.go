// Package sqlitestore implements store.Store with SQLite.
package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/searchtext"
	"github.com/teatak/pudding-core/internal/store"
)

type Store struct {
	db           *sql.DB
	readDB       *sql.DB
	mu           sync.Mutex
	publishEvent func(event.Event)
}

// SetEventPublisher installs the daemon's nonblocking event transport. It must
// not call back into Store: commit and delivery share the store's write lock.
func (s *Store) SetEventPublisher(publish func(event.Event)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publishEvent = publish
}

func Open(path string) (*Store, error) { return OpenWithHome(path, filepath.Dir(path)) }

// OpenWithHome locates migrated source packages in the same dev/release home as the daemon.
func OpenWithHome(path, sourceHome string) (*Store, error) {
	if err := searchtext.Prepare(); err != nil {
		return nil, fmt.Errorf("sqlite: prepare search tokenizer: %w", err)
	}
	if err := ensureDBFile(path); err != nil {
		return nil, err
	}
	// foreign_keys 是 per-connection PRAGMA,必须走 DSN:database/sql 重建连接时
	// Exec 过的 PRAGMA 不会带过去,级联删除会静默失效。
	dsn := path + "?_foreign_keys=on&_busy_timeout=5000"
	if path == ":memory:" {
		dsn = "file::memory:?_foreign_keys=on"
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: enable wal: %w", err)
	}
	if err := prepareSchemaWithHome(db, path, sourceHome); err != nil {
		_ = db.Close()
		return nil, err
	}
	// A process exit cannot establish whether a dispatched remote write committed.
	if _, err := db.Exec(`UPDATE widget_actions SET state='unknown' WHERE state='executing'`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := ensureHistorySearch(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if path == ":memory:" {
		s.readDB = db
		return s, nil
	}
	// WAL 模式下拆出只读连接池，使切会话时的并发只读请求不再与写事务共用单一互斥锁。
	readDB, err := sql.Open("sqlite3", path+"?_query_only=on&_busy_timeout=5000")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	readConns := min(max(runtime.NumCPU(), 2), 8)
	readDB.SetMaxOpenConns(readConns)
	readDB.SetMaxIdleConns(readConns)
	if err := readDB.Ping(); err != nil {
		_ = readDB.Close()
		_ = db.Close()
		return nil, err
	}
	s.readDB = readDB
	return s, nil
}

func projectNameFromDirs(dirs []string) string {
	if len(dirs) == 0 {
		return "Project"
	}
	name := filepath.Base(filepath.Clean(dirs[0]))
	if name == "." || name == string(filepath.Separator) || strings.TrimSpace(name) == "" {
		return dirs[0]
	}
	return name
}

func ensureDBFile(path string) error {
	if path == ":memory:" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("sqlite: create db file: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("sqlite: chmod db file: %w", err)
	}
	return nil
}

var _ store.Store = (*Store)(nil)

const messageSelectColumns = `id,session_id,turn_id,role,kind,text,parts,turn_index,metadata,client_message_id,interrupted,created_at`

const messageSelectColumnsAliasM = `m.id,m.session_id,m.turn_id,m.role,m.kind,m.text,m.parts,m.turn_index,m.metadata,m.client_message_id,m.interrupted,m.created_at`

const projectSelectColumns = `id,name,root_dirs,created_at,updated_at,last_activity_at`

const sessionSelectColumnsAliasS = `s.id,s.title,s.pending_title_turn_id,s.provider,s.model,s.reasoning_effort,s.reasoning_model_key,s.codex_account_id,s.execution_model,s.approval_model,s.approval_mode,s.active_mode,s.mode_lease,s.project_id,s.loaded_plugin_ids,s.pinned,s.pinned_order,s.created_at,s.updated_at,s.last_activity_at,s.archived_at,EXISTS(SELECT 1 FROM turns t WHERE t.session_id=s.id AND t.status='running')`

const sqlInBatchSize = 500

// forEachSQLInBatch 按固定上限分批构造 IN (...) 占位符与参数，避免触发 SQLite 参数上限。
func forEachSQLInBatch(ids []string, prefixArgs []any, fn func(placeholders string, args []any) error) error {
	for start := 0; start < len(ids); start += sqlInBatchSize {
		batch := ids[start:min(start+sqlInBatchSize, len(ids))]
		args := make([]any, 0, len(prefixArgs)+len(batch))
		args = append(args, prefixArgs...)
		for _, id := range batch {
			args = append(args, id)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		if err := fn(placeholders, args); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error {
	var readErr error
	if s.readDB != nil && s.readDB != s.db {
		readErr = s.readDB.Close()
	}
	return errors.Join(readErr, s.db.Close())
}

// readLock 仅在 :memory: 复用写连接时回退写锁；磁盘 WAL 模式无锁并发读。
func (s *Store) readLock() func() {
	if s.readDB == s.db {
		s.mu.Lock()
		return s.mu.Unlock
	}
	return func() {}
}

// readTx 在只读连接池开启一致性快照事务，避免与写事务争用互斥锁。
func (s *Store) readTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	defer s.readLock()()
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(ctx, tx)
}

func (s *Store) CreateProject(ctx context.Context, project *store.Project, requestIDs ...string) error {
	if err := store.NormalizeProject(project); err != nil {
		return err
	}
	key, hash, err := projectRequest("create", struct {
		Name     string
		Roots    []string
		Approval store.ApprovalMode
	}{project.Name, project.RootDirs, store.ApprovalAuto}, requestIDs)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if previous, err := replayProjectRequest(ctx, tx, key, hash); err != nil {
			return err
		} else if previous != nil {
			*project = *previous
			return nil
		}
		now := time.Now()
		project.CreatedAt, project.UpdatedAt, project.LastActivityAt = now, now, now
		_, err := tx.ExecContext(ctx,
			`INSERT INTO projects(`+projectSelectColumns+`) VALUES(?,?,?,?,?,?)`,
			project.ID, project.Name, encodeStringSlice(project.RootDirs), unixMS(now), unixMS(now), unixMS(now),
		)
		if err != nil {
			return err
		}
		return saveProjectRequest(ctx, tx, key, hash, project.ID)
	})
}

func (s *Store) GetProject(ctx context.Context, id string) (*store.Project, error) {
	defer s.readLock()()
	return s.getProjectDB(ctx, id)
}

func (s *Store) ListProjects(ctx context.Context) ([]*store.Project, error) {
	defer s.readLock()()
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+projectSelectColumns+` FROM projects
		ORDER BY last_activity_at DESC, created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*store.Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, project)
	}
	return out, rows.Err()
}

func (s *Store) UpdateProject(ctx context.Context, id string, upd store.ProjectUpdate) (*store.Project, error) {
	if err := store.NormalizeProjectUpdate(&upd); err != nil {
		return nil, err
	}
	var out *store.Project
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		project, err := getProjectTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if upd.Name != nil {
			project.Name = *upd.Name
		}
		if upd.RootDirs != nil {
			project.RootDirs = append([]string(nil), (*upd.RootDirs)...)
			if project.Name == "" {
				project.Name = projectNameFromDirs(project.RootDirs)
			}
		}
		project.UpdatedAt = time.Now()
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET name=?, root_dirs=?, updated_at=? WHERE id=?`,
			project.Name, encodeStringSlice(project.RootDirs), unixMS(project.UpdatedAt), id,
		); err != nil {
			return err
		}
		out = project
		return nil
	})
	return out, err
}

func (s *Store) MergeProjects(ctx context.Context, targetID, sourceID string, upd store.ProjectUpdate, options ...store.ProjectMergeOptions) (*store.Project, error) {
	if err := store.NormalizeProjectUpdate(&upd); err != nil {
		return nil, err
	}
	targetID = strings.TrimSpace(targetID)
	sourceID = strings.TrimSpace(sourceID)
	if targetID == "" || sourceID == "" || targetID == sourceID || upd.Name == nil || *upd.Name == "" || upd.RootDirs == nil {
		return nil, store.ErrInvalidProject
	}
	if len(options) > 1 {
		return nil, store.ErrInvalidProject
	}
	var option store.ProjectMergeOptions
	var keys []string
	if len(options) == 1 {
		option = options[0]
		if option.ClientRequestID != "" {
			keys = []string{option.ClientRequestID}
		}
	}
	// Existing merge receipts include a null approvalMode in their request hash.
	type receiptUpdate struct {
		store.ProjectUpdate
		LegacyApprovalMode *store.ApprovalMode `json:"approvalMode"`
	}
	key, hash, err := projectRequest("merge", struct {
		Target, Source     string
		Update             receiptUpdate
		TargetAt, SourceAt *time.Time
	}{targetID, sourceID, receiptUpdate{ProjectUpdate: upd}, option.ExpectedTargetUpdatedAt, option.ExpectedSourceUpdatedAt}, keys)
	if err != nil {
		return nil, err
	}
	var out *store.Project
	err = s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if previous, err := replayProjectRequest(ctx, tx, key, hash); err != nil {
			return err
		} else if previous != nil {
			out = previous
			return nil
		}
		target, err := getProjectTx(ctx, tx, targetID)
		if err != nil {
			return err
		}
		source, err := getProjectTx(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if (option.ExpectedTargetUpdatedAt != nil && option.ExpectedTargetUpdatedAt.UnixMilli() != target.UpdatedAt.UnixMilli()) || (option.ExpectedSourceUpdatedAt != nil && option.ExpectedSourceUpdatedAt.UnixMilli() != source.UpdatedAt.UnixMilli()) {
			return store.ErrProjectMergeConflict
		}
		if !store.SameProjectDirs(source.RootDirs, *upd.RootDirs) {
			return store.ErrProjectMergeConflict
		}
		if upd.Name != nil {
			target.Name = *upd.Name
		}
		target.RootDirs = append([]string(nil), (*upd.RootDirs)...)
		if target.Name == "" {
			target.Name = projectNameFromDirs(target.RootDirs)
		}
		target.UpdatedAt = time.Now()
		if source.LastActivityAt.After(target.LastActivityAt) {
			target.LastActivityAt = source.LastActivityAt
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET name=?, root_dirs=?, updated_at=?, last_activity_at=? WHERE id=?`,
			target.Name, encodeStringSlice(target.RootDirs), unixMS(target.UpdatedAt), unixMS(target.LastActivityAt), targetID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET project_id=?, updated_at=? WHERE project_id=?`, targetID, unixMS(target.UpdatedAt), sourceID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id=?`, sourceID); err != nil {
			return err
		}
		out = target
		return saveProjectRequest(ctx, tx, key, hash, target.ID)
	})
	return out, err
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET project_id='' WHERE project_id=?`, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id=?`, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return store.ErrNotFound
		}
		return nil
	})
}

func (s *Store) CreateSession(ctx context.Context, sess *store.Session) error {
	if err := store.NormalizeRootSession(sess); err != nil {
		return err
	}
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return createSessionTx(ctx, tx, sess)
	})
}

func createSessionTx(ctx context.Context, tx *sql.Tx, sess *store.Session) error {
	if sess.ProjectID != "" {
		if _, err := getProjectTx(ctx, tx, sess.ProjectID); err != nil {
			return err
		}
	}
	now := time.Now()
	sess.CreatedAt, sess.UpdatedAt, sess.LastActivityAt = now, now, now
	_, err := tx.ExecContext(ctx,
		`INSERT INTO sessions(id,title,provider,model,reasoning_effort,reasoning_model_key,codex_account_id,execution_model,approval_model,approval_mode,active_mode,mode_lease,project_id,loaded_plugin_ids,pinned,pinned_order,created_at,updated_at,last_activity_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		sess.ID, sess.Title, sess.Provider, sess.Model, sess.ReasoningEffort, sess.ReasoningModelKey, sess.CodexAccountID, encodeSessionModel(sess.ExecutionModel), encodeSessionModel(sess.ApprovalModel), sess.ApprovalMode, sess.ActiveMode, sess.ModeLease, sess.ProjectID, encodeStringList(sess.LoadedPluginIDs), boolInt(sess.Pinned), sess.PinnedOrder, unixMS(now), unixMS(now), unixMS(now),
	)
	if err != nil {
		return err
	}
	return advanceProjectActivityTx(ctx, tx, sess.ID)
}

func (s *Store) CloneSession(ctx context.Context, in store.CloneSessionInput) (*store.Session, error) {
	if err := store.NormalizeCloneSessionInput(&in); err != nil {
		return nil, err
	}
	var out *store.Session
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		source, err := getSessionTx(ctx, tx, in.SourceSessionID)
		if err != nil {
			return err
		}
		var targetExists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=?)`, in.TargetSessionID).Scan(&targetExists); err != nil {
			return err
		}
		if targetExists {
			return store.ErrInvalidSession
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT `+messageSelectColumns+` FROM messages
			 WHERE session_id=?
			 ORDER BY created_at ASC,rowid ASC`,
			in.SourceSessionID,
		)
		if err != nil {
			return err
		}
		messages := make([]*store.Message, 0)
		for rows.Next() {
			message, scanErr := scanMessage(rows)
			if scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			messages = append(messages, message)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		messages, ok := store.MessagesThroughBoundary(messages, in.ThroughMessageID)
		if !ok {
			return store.ErrNotFound
		}

		now := time.Now()
		target := *source
		target.ID = in.TargetSessionID
		target.ApprovalMode = store.ApprovalAuto
		target.ApprovalModel = nil
		target.Title = store.CloneSessionTitle(source.Title, in.TitleSuffix)
		target.PendingTitleTurnID = ""
		target.LoadedPluginIDs = append([]string(nil), source.LoadedPluginIDs...)
		target.CreatedAt = now
		target.UpdatedAt = now
		target.LastActivityAt = now
		target.Pinned = false
		target.PinnedOrder = 0
		target.ArchivedAt = nil
		target.Running = false
		target.BackgroundProcessCount = 0
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions(id,title,provider,model,reasoning_effort,reasoning_model_key,codex_account_id,execution_model,approval_model,approval_mode,active_mode,mode_lease,project_id,loaded_plugin_ids,pinned,pinned_order,created_at,updated_at,last_activity_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			target.ID, target.Title, target.Provider, target.Model, target.ReasoningEffort, target.ReasoningModelKey, target.CodexAccountID, encodeSessionModel(target.ExecutionModel), encodeSessionModel(target.ApprovalModel), target.ApprovalMode, target.ActiveMode, target.ModeLease, target.ProjectID, encodeStringList(target.LoadedPluginIDs), 0, 0, unixMS(now), unixMS(now), unixMS(now),
		); err != nil {
			return err
		}

		messageIDs := make(map[string]string, len(messages))
		for _, message := range messages {
			messageIDs[message.ID] = store.NewID("msg")
		}
		turnIDs := make(map[string]string)
		for _, sourceMessage := range messages {
			if sourceMessage.TurnID == "" {
				continue
			}
			if _, exists := turnIDs[sourceMessage.TurnID]; exists {
				continue
			}
			sourceTurn, err := scanTurn(tx.QueryRowContext(ctx,
				`SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM turns WHERE session_id=? AND id=?`,
				in.SourceSessionID, sourceMessage.TurnID,
			))
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			if err != nil {
				return err
			}
			newTurnID := store.NewID("turn")
			turnIDs[sourceTurn.ID] = newTurnID
			status := sourceTurn.Status
			if status == store.TurnRunning {
				status = store.TurnCancelled
			}
			clientMessageID := sourceTurn.ClientMessageID
			if strings.HasPrefix(clientMessageID, "compact:") {
				clientMessageID = "compact:" + newTurnID
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO turns(id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
				newTurnID, target.ID, clientMessageID, status, sourceTurn.Provider, sourceTurn.Model, sourceTurn.Mode, string(normalizeJSON(sourceTurn.ModelConfig)), sourceTurn.Error, unixMS(sourceTurn.CreatedAt), unixMS(sourceTurn.UpdatedAt), turnIDs[sourceTurn.RetryOfTurnID],
			); err != nil {
				return err
			}
		}
		for _, sourceMessage := range messages {
			message := *sourceMessage
			message.ID = messageIDs[sourceMessage.ID]
			message.SessionID = target.ID
			message.TurnID = turnIDs[sourceMessage.TurnID]
			message.Parts = store.ReplaceContentPartAttachments(sourceMessage.Parts, in.AttachmentReplacements)
			message.Metadata = store.RemapCompactMessageMetadata(sourceMessage.Metadata, messageIDs)
			message.ProviderState = store.CloneProviderState(sourceMessage.ProviderState)
			if err := insertMessageTx(ctx, tx, &message); err != nil {
				return err
			}
		}
		out = &target
		return advanceProjectActivityTx(ctx, tx, target.ID)
	})
	return out, err
}

func (s *Store) GetSession(ctx context.Context, id string) (*store.Session, error) {
	defer s.readLock()()
	return s.getSessionDB(ctx, id)
}

func (s *Store) ListSessions(ctx context.Context, options ...store.SessionListOptions) ([]*store.Session, error) {
	defer s.readLock()()

	resolved := store.ResolveSessionListOptions(options)
	where := "s.archived_at=0"
	order := "s.last_activity_at DESC, s.created_at DESC"
	switch resolved.Scope {
	case store.SessionListActive:
	case store.SessionListArchived:
		where = "s.archived_at>0"
		order = "s.archived_at DESC, s.last_activity_at DESC"
	case store.SessionListAll:
		where = "1=1"
	default:
		return nil, store.ErrInvalidSession
	}
	args := make([]any, 0, 2)
	if resolved.Scope != store.SessionListAll {
		where += " AND NOT EXISTS(SELECT 1 FROM session_children c WHERE c.child_session_id=s.id)"
		where += " AND NOT EXISTS(SELECT 1 FROM assistant_sessions a WHERE a.session_id=s.id)"
	}
	if resolved.Query != "" {
		where += " AND (instr(lower(s.title),lower(?))>0 OR instr(lower(coalesce(p.name,'')),lower(?))>0)"
		args = append(args, resolved.Query, resolved.Query)
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+sessionSelectColumnsAliasS+`
		FROM sessions s LEFT JOIN projects p ON p.id=s.project_id
		WHERE `+where+` ORDER BY `+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*store.Session, 0)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSession(ctx context.Context, id string, upd store.SessionUpdate) (*store.Session, error) {
	if err := store.NormalizeSessionUpdate(&upd); err != nil {
		return nil, err
	}
	var out *store.Session
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		sess, err := getSessionAnyTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if upd.ApprovalMode != nil || upd.ApprovalModel != nil {
			parentID, err := parentSessionIDTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if parentID != "" {
				return store.ErrInvalidSessionRelation
			}
			if upd.ApprovalMode != nil {
				sess.ApprovalMode = *upd.ApprovalMode
			}
			if upd.ApprovalModel != nil {
				sess.ApprovalModel = upd.ApprovalModel
			}
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET approval_mode=?, approval_model=? WHERE id IN (SELECT child_session_id FROM session_children WHERE parent_session_id=?)", sess.ApprovalMode, encodeSessionModel(sess.ApprovalModel), id); err != nil {
				return err
			}
		}
		if upd.Title != nil {
			sess.Title = *upd.Title
			sess.PendingTitleTurnID = ""
		}
		modelChanged := false
		if upd.Provider != nil {
			sess.Provider = *upd.Provider
			modelChanged = true
		}
		if upd.Model != nil {
			sess.Model = *upd.Model
			modelChanged = true
		}
		if modelChanged {
			if sess.Model == "" || sess.Provider == "" {
				return store.ErrInvalidSession
			}
			sess.ReasoningEffort = ""
			sess.ReasoningModelKey = ""
		}
		if upd.CodexAccountID != nil {
			sess.CodexAccountID = *upd.CodexAccountID
		}
		if upd.ExecutionModel != nil {
			sess.ExecutionModel = upd.ExecutionModel
		}
		if upd.ReasoningEffort != nil {
			sess.ReasoningEffort = *upd.ReasoningEffort
			sess.ReasoningModelKey = ""
			if sess.ReasoningEffort != "" {
				sess.ReasoningModelKey = sessionModelKey(sess.Provider, sess.Model)
			}
		}
		if upd.ActiveMode != nil {
			sess.ActiveMode = *upd.ActiveMode
		}
		if upd.ModeLease != nil {
			sess.ModeLease = *upd.ModeLease
		}
		if upd.ProjectID != nil {
			if *upd.ProjectID != "" {
				if _, err := getProjectTx(ctx, tx, *upd.ProjectID); err != nil {
					return err
				}
			}
			sess.ProjectID = *upd.ProjectID
		}
		if upd.DirectoryGrants != nil {
			if err := setSessionDirectoriesTx(ctx, tx, id, *upd.DirectoryGrants); err != nil {
				return err
			}
		}
		if upd.LoadedPluginIDs != nil {
			sess.LoadedPluginIDs = append([]string(nil), (*upd.LoadedPluginIDs)...)
		}
		if upd.Pinned != nil {
			sess.Pinned = *upd.Pinned
		}
		if upd.PinnedOrder != nil {
			sess.PinnedOrder = *upd.PinnedOrder
		}
		sess.UpdatedAt = time.Now()
		_, err = tx.ExecContext(ctx,
			`UPDATE sessions SET title=?, pending_title_turn_id=?, provider=?, model=?, reasoning_effort=?, reasoning_model_key=?, codex_account_id=?, execution_model=?, approval_model=?, approval_mode=?, active_mode=?, mode_lease=?, project_id=?, loaded_plugin_ids=?, pinned=?, pinned_order=?, updated_at=? WHERE id=?`,
			sess.Title, sess.PendingTitleTurnID, sess.Provider, sess.Model, sess.ReasoningEffort, sess.ReasoningModelKey, sess.CodexAccountID, encodeSessionModel(sess.ExecutionModel), encodeSessionModel(sess.ApprovalModel), sess.ApprovalMode, sess.ActiveMode, sess.ModeLease, sess.ProjectID, encodeStringList(sess.LoadedPluginIDs), boolInt(sess.Pinned), sess.PinnedOrder, unixMS(sess.UpdatedAt), id,
		)
		if err != nil {
			return err
		}
		out = sess
		if upd.ProjectID != nil {
			// Moving a session carries its activity, not the metadata edit time.
			return advanceProjectActivityTx(ctx, tx, sess.ID)
		}
		return nil
	})
	return out, err
}

func (s *Store) ArchiveSession(ctx context.Context, id string) (*store.Session, error) {
	var out *store.Session
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if parentID, err := parentSessionIDTx(ctx, tx, id); err != nil {
			return err
		} else if parentID != "" {
			return store.ErrInvalidSessionRelation
		}
		session, err := getSessionAnyTx(ctx, tx, id)
		if err != nil {
			return err
		}
		// Retry cleanup against the existing archive without refreshing its
		// timestamps or changing scheduled task revisions again.
		if session.ArchivedAt != nil {
			out = session
			return nil
		}
		if err := archiveSessionGroupTx(ctx, tx, id, time.Now()); err != nil {
			return err
		}
		out, err = getSessionAnyTx(ctx, tx, id)
		return err
	})
	return out, err
}

func (s *Store) PrepareSessionDeletion(ctx context.Context, id string) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionAnyTx(ctx, tx, id); err != nil {
			return err
		}
		return archiveSessionGroupTx(ctx, tx, id, time.Now())
	})
}

func archiveSessionGroupTx(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	if err := requireOrdinaryConversationTx(ctx, tx, id); err != nil {
		return err
	}
	return closeSessionAdmissionTx(ctx, tx, id, now)
}

func closeSessionAdmissionTx(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET archived_at=?,updated_at=?
		WHERE archived_at=0 AND (id=? OR id IN
		(SELECT child_session_id FROM session_children WHERE parent_session_id=?))`, unixMS(now), unixMS(now), id, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE queued_inputs SET status=?,updated_at=? WHERE (session_id=? OR session_id IN
		(SELECT child_session_id FROM session_children WHERE parent_session_id=?)) AND status IN (?,?)`,
		store.QueuedInputCancelled, unixMS(now), id, id, store.QueuedInputQueued, store.QueuedInputEditing,
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE scheduled_tasks SET enabled=0,revision=revision+1,updated_at=? WHERE session_id=? AND deleted=0`, unixMS(now), id)
	return err
}

func (s *Store) RestoreSession(ctx context.Context, id string) (*store.Session, error) {
	var out *store.Session
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if parentID, err := parentSessionIDTx(ctx, tx, id); err != nil {
			return err
		} else if parentID != "" {
			return store.ErrInvalidSessionRelation
		}
		now := time.Now()
		res, err := tx.ExecContext(ctx,
			`UPDATE sessions SET archived_at=0,updated_at=? WHERE id=? AND archived_at>0`,
			unixMS(now), id,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return store.ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET archived_at=0,updated_at=?
			WHERE id IN (SELECT child_session_id FROM session_children WHERE parent_session_id=?)`, unixMS(now), id); err != nil {
			return err
		}
		out, err = getSessionTx(ctx, tx, id)
		return err
	})
	return out, err
}

func (s *Store) ListExpiredArchivedSessionIDs(ctx context.Context, cutoff time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM sessions WHERE archived_at>0 AND archived_at<=?
		AND NOT EXISTS(SELECT 1 FROM session_children c WHERE c.child_session_id=sessions.id) ORDER BY archived_at ASC`,
		unixMS(cutoff),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	err := s.deleteSession(ctx, id)
	if err == nil || !recoverableHistorySearchError(err) {
		return err
	}
	if repairErr := s.repairHistorySearch(ctx); repairErr != nil {
		return fmt.Errorf("%w; repair history search: %v", err, repairErr)
	}
	return s.deleteSession(ctx, id)
}

func (s *Store) deleteSession(ctx context.Context, id string) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := requireOrdinaryConversationTx(ctx, tx, id); err != nil {
			return err
		}
		return deleteSessionTx(ctx, tx, id)
	})
}

// Shared by ordinary conversation deletion and the explicit assistant reset.
func deleteSessionTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM widget_page_pins WHERE scope=? OR scope IN (SELECT child_session_id FROM session_children WHERE parent_session_id=?)`, id, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM widget_pages WHERE scope=? OR scope IN (SELECT child_session_id FROM session_children WHERE parent_session_id=?)`, id, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id IN
			(SELECT child_session_id FROM session_children WHERE parent_session_id=?)`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *Store) HasComputerAppGrant(ctx context.Context, sessionID, appID string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	appID = strings.TrimSpace(appID)
	if sessionID == "" || appID == "" {
		return false, store.ErrInvalidComputerAppGrant
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM computer_app_grants WHERE session_id=? AND app_id=?)`,
		sessionID, appID,
	).Scan(&exists)
	return exists, err
}

func (s *Store) GrantComputerApp(ctx context.Context, sessionID, appID string) error {
	sessionID = strings.TrimSpace(sessionID)
	appID = strings.TrimSpace(appID)
	if sessionID == "" || appID == "" {
		return store.ErrInvalidComputerAppGrant
	}
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionAnyTx(ctx, tx, sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO computer_app_grants(session_id,app_id,created_at) VALUES(?,?,?) ON CONFLICT(session_id,app_id) DO NOTHING`,
			sessionID, appID, unixMS(time.Now()),
		)
		return err
	})
}

func (s *Store) BeginTurn(ctx context.Context, in store.BeginTurnInput) (*store.BeginTurnResult, error) {
	var out *store.BeginTurnResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, in.SessionID); err != nil {
			return err
		}

		existing, err := getTurnByClientMessageIDTx(ctx, tx, in.SessionID, in.ClientMessageID)
		if err == nil {
			msg, err := getUserMessageByClientMessageIDTx(ctx, tx, in.SessionID, in.ClientMessageID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			out = &store.BeginTurnResult{Duplicate: true, Turn: existing, UserMessage: msg}
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		if _, err := runningTurnTx(ctx, tx, in.SessionID); err == nil {
			return store.ErrTurnRunning
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		now := time.Now()
		mode := in.Mode
		if mode == "" {
			mode = store.ModeChat
		}
		mode = store.NormalizeAgentMode(mode)
		if mode == "" {
			mode = store.ModeChat
		}
		turn := &store.Turn{
			ID:              in.TurnID,
			SessionID:       in.SessionID,
			ClientMessageID: in.ClientMessageID,
			Status:          store.TurnRunning,
			Provider:        in.Provider,
			Model:           in.Model,
			Mode:            mode,
			ModelConfig:     normalizeJSON(in.ModelConfig),
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		msg := &store.Message{
			ID:              in.UserMessageID,
			SessionID:       in.SessionID,
			TurnID:          in.TurnID,
			Role:            store.RoleUser,
			Kind:            store.MessageKindText,
			Text:            in.UserText,
			Parts:           store.UserInputParts(in.UserText, in.UserParts),
			Metadata:        in.UserMetadata,
			TurnIndex:       0,
			ClientMessageID: in.ClientMessageID,
			CreatedAt:       now,
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO turns(id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			turn.ID, turn.SessionID, turn.ClientMessageID, turn.Status, turn.Provider, turn.Model, turn.Mode, string(turn.ModelConfig), turn.Error, unixMS(now), unixMS(now),
		); err != nil {
			return err
		}
		if err := startSessionTitleTx(ctx, tx, msg); err != nil {
			return err
		}
		if err := insertMessageTx(ctx, tx, msg); err != nil {
			return err
		}
		userParts, err := json.Marshal(msg.Parts)
		if err != nil {
			return err
		}
		ev := event.Event{
			Seq:             0,
			SessionID:       in.SessionID,
			Kind:            event.TurnStarted,
			TurnID:          in.TurnID,
			ClientMessageID: in.ClientMessageID,
			UserMessageID:   in.UserMessageID,
			Text:            in.UserText,
			Parts:           userParts,
			Payload:         in.UserMetadata,
		}
		if err := insertEventTx(ctx, tx, &ev); err != nil {
			return err
		}
		if err := touchSessionActivityTx(ctx, tx, in.SessionID, now); err != nil {
			return err
		}
		out = &store.BeginTurnResult{Turn: turn, UserMessage: msg, StartedEvent: &ev}
		return nil
	})
	return out, err
}

func (s *Store) BeginSystemTurn(ctx context.Context, in store.BeginSystemTurnInput) (*store.BeginSystemTurnResult, error) {
	var out *store.BeginSystemTurnResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, in.SessionID); err != nil {
			return err
		}

		existing, err := getTurnByClientMessageIDTx(ctx, tx, in.SessionID, in.ClientMessageID)
		if err == nil {
			if existing.RetryOfTurnID != in.RetryOfTurnID {
				return store.ErrInvalidRetry
			}
			out = &store.BeginSystemTurnResult{Duplicate: true, Turn: existing}
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		if _, err := runningTurnTx(ctx, tx, in.SessionID); err == nil {
			return store.ErrTurnRunning
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if in.RetryOfTurnID != "" {
			parent, err := getTurnTx(ctx, tx, in.RetryOfTurnID)
			if err != nil {
				return err
			}
			if parent.SessionID != in.SessionID {
				return store.ErrNotFound
			}
			var latest string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM turns WHERE session_id=? ORDER BY created_at DESC,rowid DESC LIMIT 1`, in.SessionID).Scan(&latest); err != nil {
				return err
			}
			var queued bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM queued_inputs WHERE session_id=? AND status IN ('queued','editing'))`, in.SessionID).Scan(&queued); err != nil {
				return err
			}
			if parent.Status != store.TurnFailed || latest != parent.ID || queued {
				return store.ErrInvalidRetry
			}
		}

		now := time.Now()
		mode := in.Mode
		if mode == "" {
			mode = store.ModeChat
		}
		mode = store.NormalizeAgentMode(mode)
		if mode == "" {
			mode = store.ModeChat
		}
		turn := &store.Turn{
			RetryOfTurnID:   in.RetryOfTurnID,
			ID:              in.TurnID,
			SessionID:       in.SessionID,
			ClientMessageID: in.ClientMessageID,
			Status:          store.TurnRunning,
			Provider:        in.Provider,
			Model:           in.Model,
			Mode:            mode,
			ModelConfig:     normalizeJSON(in.ModelConfig),
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		msg := &store.Message{
			ID:        in.SystemMessageID,
			SessionID: in.SessionID,
			TurnID:    in.TurnID,
			Role:      store.RoleSystem,
			Kind:      store.MessageKindText,
			Text:      in.Text,
			Parts:     store.TextPart(in.Text),
			TurnIndex: 0,
			CreatedAt: now,
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO turns(id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			turn.ID, turn.SessionID, turn.ClientMessageID, turn.Status, turn.Provider, turn.Model, turn.Mode, string(turn.ModelConfig), turn.Error, unixMS(now), unixMS(now), turn.RetryOfTurnID,
		); err != nil {
			return err
		}
		if err := insertMessageTx(ctx, tx, msg); err != nil {
			return err
		}
		ev := event.Event{
			RetryOfTurnID:   in.RetryOfTurnID,
			Seq:             0,
			SessionID:       in.SessionID,
			Kind:            event.TurnStarted,
			TurnID:          in.TurnID,
			ClientMessageID: in.ClientMessageID,
		}
		if err := insertEventTx(ctx, tx, &ev); err != nil {
			return err
		}
		if err := touchSessionActivityTx(ctx, tx, in.SessionID, now); err != nil {
			return err
		}
		out = &store.BeginSystemTurnResult{Turn: turn, SystemMessage: msg, StartedEvent: &ev}
		return nil
	})
	return out, err
}

func (s *Store) QueueInput(ctx context.Context, in store.QueueInputInput) (*store.QueueInputResult, error) {
	var out *store.QueueInputResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = queueInputTx(ctx, tx, in)
		return err
	})
	return out, err
}

func queueInputTx(ctx context.Context, tx *sql.Tx, in store.QueueInputInput) (*store.QueueInputResult, error) {
	if _, err := getSessionTx(ctx, tx, in.SessionID); err != nil {
		return nil, err
	}
	if existing, err := getTurnByClientMessageIDTx(ctx, tx, in.SessionID, in.ClientMessageID); err == nil {
		return &store.QueueInputResult{Duplicate: true, ExistingTurn: existing}, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if existing, err := getQueuedInputTx(ctx, tx, in.SessionID, in.ClientMessageID); err == nil {
		return &store.QueueInputResult{Duplicate: true, Input: existing}, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	now := time.Now()
	mode := in.Mode
	if mode == "" {
		mode = store.ModeChat
	}
	mode = store.NormalizeAgentMode(mode)
	if mode == "" {
		mode = store.ModeChat
	}
	input := &store.QueuedInput{
		SessionID:       in.SessionID,
		ClientMessageID: in.ClientMessageID,
		Text:            in.Text,
		Parts:           store.UserInputParts(in.Text, in.Parts),
		Status:          store.QueuedInputQueued,
		Provider:        in.Provider,
		Model:           in.Model,
		Mode:            mode,
		ModelConfig:     normalizeJSON(in.ModelConfig),
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO queued_inputs(session_id,client_message_id,text,parts,status,provider,model,mode,model_config,turn_id,created_at,updated_at,sort_order) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,(SELECT COALESCE(MAX(sort_order),0)+1 FROM queued_inputs WHERE session_id=?))`,
		input.SessionID, input.ClientMessageID, input.Text, encodeParts(input.Parts), input.Status, input.Provider, input.Model, input.Mode, string(input.ModelConfig), input.TurnID, unixMS(now), unixMS(now),
		input.SessionID,
	); err != nil {
		return nil, err
	}
	ev := event.Event{
		SessionID:       input.SessionID,
		Kind:            event.InputQueued,
		ClientMessageID: input.ClientMessageID,
		Text:            input.Text,
		Status:          string(input.Status),
	}
	if err := insertEventTx(ctx, tx, &ev); err != nil {
		return nil, err
	}
	if err := touchSessionActivityTx(ctx, tx, in.SessionID, now); err != nil {
		return nil, err
	}
	return &store.QueueInputResult{Input: input, QueuedEvent: &ev}, nil
}

func (s *Store) ListQueuedInputs(ctx context.Context, sessionID string) ([]*store.QueuedInput, error) {
	out := make([]*store.QueuedInput, 0)
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT session_id,client_message_id,text,parts,status,provider,model,mode,model_config,turn_id,created_at,updated_at
			FROM queued_inputs
			WHERE session_id=? AND status IN (?,?)
			ORDER BY sort_order ASC, rowid ASC`,
			sessionID, store.QueuedInputQueued, store.QueuedInputEditing,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			input, err := scanQueuedInput(rows)
			if err != nil {
				return err
			}
			out = append(out, input)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) HasQueuedInputs(ctx context.Context, sessionID string) (bool, error) {
	defer s.readLock()()
	var exists bool
	err := s.readDB.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM queued_inputs WHERE session_id=? AND status IN (?,?))`,
		sessionID, store.QueuedInputQueued, store.QueuedInputEditing,
	).Scan(&exists)
	return exists, err
}

func (s *Store) UpdateQueuedInput(ctx context.Context, in store.UpdateQueuedInputInput) (*store.UpdateQueuedInputResult, error) {
	var out *store.UpdateQueuedInputResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		input, err := getQueuedInputTx(ctx, tx, in.SessionID, in.ClientMessageID)
		if err != nil {
			return err
		}
		requeue := in.RequeueCancelled && input.Status == store.QueuedInputCancelled && in.Status != nil && *in.Status == store.QueuedInputQueued
		if input.Status != store.QueuedInputQueued && input.Status != store.QueuedInputEditing && !requeue {
			return store.ErrNotFound
		}
		if in.Text != nil {
			input.Text = *in.Text
		}
		if in.Status != nil {
			input.Status = *in.Status
		}
		if !validQueuedInputStatus(input.Status) || input.Status == store.QueuedInputPromoted {
			return store.ErrNotFound
		}
		input.UpdatedAt = time.Now()
		if in.Parts != nil {
			input.Parts = store.NormalizeContentParts(*in.Parts)
		}
		input.Parts = store.ReplaceUserInputText(input.Parts, input.Text)
		if _, err := tx.ExecContext(ctx,
			`UPDATE queued_inputs SET text=?, parts=?, status=?, updated_at=? WHERE session_id=? AND client_message_id=?`,
			input.Text, encodeParts(input.Parts), input.Status, unixMS(input.UpdatedAt), input.SessionID, input.ClientMessageID,
		); err != nil {
			return err
		}
		ev := event.Event{
			SessionID:       input.SessionID,
			Kind:            event.InputUpdated,
			ClientMessageID: input.ClientMessageID,
			Text:            input.Text,
			Status:          string(input.Status),
		}
		if err := insertEventTx(ctx, tx, &ev); err != nil {
			return err
		}
		out = &store.UpdateQueuedInputResult{Input: input, Event: &ev}
		return nil
	})
	return out, err
}

func (s *Store) SteerQueuedInput(ctx context.Context, in store.SteerQueuedInputInput) (*store.SteerQueuedInputResult, error) {
	var out *store.SteerQueuedInputResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, in.TurnID)
		if err != nil {
			return err
		}
		if turn.SessionID != in.SessionID || turn.Status != store.TurnRunning {
			return store.ErrNotFound
		}
		input, err := getQueuedInputTx(ctx, tx, in.SessionID, in.ClientMessageID)
		if err != nil {
			return err
		}
		existing, err := getUserMessageByClientMessageIDTx(ctx, tx, in.SessionID, in.ClientMessageID)
		if err == nil {
			if existing.TurnID != in.TurnID {
				return store.ErrNotFound
			}
			out = &store.SteerQueuedInputResult{
				Duplicate:   true,
				Input:       input,
				UserMessage: existing,
			}
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if input.Status == store.QueuedInputEditing {
			return store.ErrQueueBlocked
		}
		if input.Status != store.QueuedInputQueued {
			return store.ErrNotFound
		}

		maxIndex, _, err := turnOutputStatsTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		now := time.Now()
		parts := store.UserInputParts(input.Text, input.Parts)
		message := &store.Message{
			ID:              in.UserMessageID,
			SessionID:       in.SessionID,
			TurnID:          in.TurnID,
			Role:            store.RoleUser,
			Kind:            store.MessageKindText,
			Text:            store.TextFromParts(parts),
			Parts:           parts,
			TurnIndex:       maxIndex + 1,
			ClientMessageID: input.ClientMessageID,
			CreatedAt:       now,
		}
		if err := insertMessageTx(ctx, tx, message); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE queued_inputs SET status=?, turn_id=?, updated_at=? WHERE session_id=? AND client_message_id=?`,
			store.QueuedInputPromoted, in.TurnID, unixMS(now), in.SessionID, in.ClientMessageID,
		); err != nil {
			return err
		}
		input.Status = store.QueuedInputPromoted
		input.TurnID = in.TurnID
		input.UpdatedAt = now
		updatedEvent := event.Event{
			SessionID:       in.SessionID,
			Kind:            event.InputUpdated,
			ClientMessageID: input.ClientMessageID,
			Text:            input.Text,
			Status:          string(input.Status),
		}
		if err := insertEventTx(ctx, tx, &updatedEvent); err != nil {
			return err
		}
		userParts, err := json.Marshal(message.Parts)
		if err != nil {
			return err
		}
		steeredEvent := event.Event{
			SessionID:       in.SessionID,
			Kind:            event.InputSteered,
			TurnID:          in.TurnID,
			ClientMessageID: input.ClientMessageID,
			UserMessageID:   message.ID,
			Text:            message.Text,
			Parts:           userParts,
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET updated_at=? WHERE id=?`, unixMS(now), turn.ID); err != nil {
			return err
		}
		if err := touchSessionActivityTx(ctx, tx, turn.SessionID, now); err != nil {
			return err
		}
		out = &store.SteerQueuedInputResult{
			Input:        input,
			UserMessage:  message,
			UpdatedEvent: &updatedEvent,
			SteeredEvent: &steeredEvent,
		}
		return nil
	})
	return out, err
}

func (s *Store) PromoteNextQueuedInput(ctx context.Context, in store.PromoteQueuedInputInput) (*store.PromoteQueuedInputResult, error) {
	var out *store.PromoteQueuedInputResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, in.SessionID); err != nil {
			return err
		}
		if _, err := runningTurnTx(ctx, tx, in.SessionID); err == nil {
			return store.ErrTurnRunning
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		input, err := firstQueuedInputTx(ctx, tx, in.SessionID)
		if err != nil {
			return err
		}
		switch input.Status {
		case store.QueuedInputEditing:
			return store.ErrQueueBlocked
		case store.QueuedInputQueued:
			now := time.Now()
			turn := &store.Turn{
				ID:              in.TurnID,
				SessionID:       input.SessionID,
				ClientMessageID: input.ClientMessageID,
				Status:          store.TurnRunning,
				Provider:        input.Provider,
				Model:           input.Model,
				Mode:            input.Mode,
				ModelConfig:     normalizeJSON(input.ModelConfig),
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			msg := &store.Message{
				ID:              in.UserMessageID,
				SessionID:       input.SessionID,
				TurnID:          turn.ID,
				Role:            store.RoleUser,
				Kind:            store.MessageKindText,
				Text:            input.Text,
				Parts:           store.UserInputParts(input.Text, input.Parts),
				TurnIndex:       0,
				ClientMessageID: input.ClientMessageID,
				CreatedAt:       now,
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO turns(id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
				turn.ID, turn.SessionID, turn.ClientMessageID, turn.Status, turn.Provider, turn.Model, turn.Mode, string(turn.ModelConfig), turn.Error, unixMS(now), unixMS(now),
			); err != nil {
				return err
			}
			if err := startSessionTitleTx(ctx, tx, msg); err != nil {
				return err
			}
			if err := insertMessageTx(ctx, tx, msg); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE queued_inputs SET status=?, turn_id=?, updated_at=? WHERE session_id=? AND client_message_id=?`,
				store.QueuedInputPromoted, turn.ID, unixMS(now), input.SessionID, input.ClientMessageID,
			); err != nil {
				return err
			}
			input.Status = store.QueuedInputPromoted
			input.TurnID = turn.ID
			input.UpdatedAt = now
			userParts, err := json.Marshal(msg.Parts)
			if err != nil {
				return err
			}
			ev := event.Event{
				SessionID:       turn.SessionID,
				Kind:            event.TurnStarted,
				TurnID:          turn.ID,
				ClientMessageID: turn.ClientMessageID,
				UserMessageID:   msg.ID,
				Text:            input.Text,
				Parts:           userParts,
			}
			if err := insertEventTx(ctx, tx, &ev); err != nil {
				return err
			}
			if err := touchSessionActivityTx(ctx, tx, in.SessionID, now); err != nil {
				return err
			}
			out = &store.PromoteQueuedInputResult{Input: input, Turn: turn, UserMessage: msg, StartedEvent: &ev}
			return nil
		default:
			return store.ErrNotFound
		}
	})
	return out, err
}

func (s *Store) QueuedSessions(ctx context.Context) ([]string, error) {
	defer s.readLock()()
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT DISTINCT q.session_id
		 FROM queued_inputs q
		 JOIN sessions s ON s.id=q.session_id
		 WHERE q.status=? AND s.archived_at=0
		 ORDER BY q.session_id ASC`,
		store.QueuedInputQueued,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, err
		}
		out = append(out, sessionID)
	}
	return out, rows.Err()
}

func (s *Store) FinishTurn(ctx context.Context, in store.FinishTurnInput) (*store.FinishTurnResult, error) {
	var out *store.FinishTurnResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, in.TurnID)
		if err != nil {
			return err
		}
		if turn.Status != store.TurnRunning {
			return store.ErrNotFound
		}
		if in.Status != store.TurnCompleted && in.Status != store.TurnFailed && in.Status != store.TurnCancelled {
			return store.ErrNotFound
		}

		now := time.Now()
		mode := turn.Mode
		if in.Mode != "" {
			if normalized := store.NormalizeAgentMode(in.Mode); normalized != "" {
				mode = normalized
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE turns SET status=?, mode=?, error=?, updated_at=? WHERE id=?`,
			in.Status, mode, in.Error, unixMS(now), in.TurnID,
		); err != nil {
			return err
		}

		res := &store.FinishTurnResult{}
		ev := event.Event{
			SessionID:   turn.SessionID,
			TurnID:      turn.ID,
			Interrupted: in.Interrupted,
			Error:       in.Error,
		}
		switch in.Status {
		case store.TurnCompleted:
			ev.Kind = event.TurnCompleted
		case store.TurnFailed:
			ev.Kind = event.TurnFailed
		case store.TurnCancelled:
			ev.Kind = event.TurnCancelled
		}
		maxIndex, firstOutputID, err := turnOutputStatsTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		segments := store.FinishAssistantOutputSegments(in)
		if firstOutputID != "" && len(in.AssistantParts) == 0 {
			segments = nil
		}
		messages, err := appendTurnOutputSegmentsTx(ctx, tx, turn, maxIndex, segments, in.Interrupted, now, false)
		if err != nil {
			return err
		}
		if firstOutputID != "" {
			ev.AssistantMessageID = firstOutputID
		}
		for i, msg := range messages {
			if ev.AssistantMessageID == "" && i == 0 {
				ev.AssistantMessageID = msg.ID
			}
			if i == 0 {
				res.AssistantMessage = msg
			}
			res.AssistantMessages = append(res.AssistantMessages, msg)
		}
		if err := insertTurnFileChangesTx(ctx, tx, turn, in.FileChanges, now); err != nil {
			return err
		}
		if err := insertEventTx(ctx, tx, &ev); err != nil {
			return err
		}
		parentID, err := parentSessionIDTx(ctx, tx, turn.SessionID)
		if err != nil {
			return err
		}
		if parentID != "" {
			changed := event.Event{SessionID: parentID, Kind: event.CollaborationChanged}
			if err := insertEventTx(ctx, tx, &changed); err != nil {
				return err
			}
			res.CollaborationEvent = &changed
		}
		res.FinalEvent = &ev
		out = res
		return nil
	})
	return out, err
}

func (s *Store) AppendTurnOutput(ctx context.Context, in store.AppendTurnOutputInput) (*store.AppendTurnOutputResult, error) {
	var out *store.AppendTurnOutputResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, in.TurnID)
		if err != nil {
			return err
		}
		if turn.Status != store.TurnRunning {
			return store.ErrNotFound
		}
		segments := store.AssistantOutputSegments(in.Parts)
		state := store.CloneProviderState(in.ProviderState)
		segments = store.EnsureProviderStateAssistantSegment(segments, state)
		if len(segments) == 0 && !store.ValidProviderState(state) {
			out = &store.AppendTurnOutputResult{}
			return nil
		}
		now := time.Now()
		maxIndex, _, err := turnOutputStatsTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		messages, err := appendTurnOutputSegmentsTx(ctx, tx, turn, maxIndex, segments, in.Interrupted, now, in.Execution)
		if err != nil {
			return err
		}
		if store.ValidProviderState(state) {
			target := lastAssistantMessage(messages)
			if target == nil {
				target, err = latestAssistantMessageForTurnTx(ctx, tx, turn.SessionID, turn.ID)
				if err != nil {
					return err
				}
			}
			if target != nil {
				target.ProviderState = state
				if _, err := tx.ExecContext(ctx,
					`UPDATE messages SET metadata=? WHERE id=?`,
					string(store.EncodeMessageMetadataForStorage(target.Metadata, state)),
					target.ID,
				); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET updated_at=? WHERE id=?`, unixMS(now), turn.ID); err != nil {
			return err
		}
		out = &store.AppendTurnOutputResult{Messages: messages}
		return nil
	})
	return out, err
}

func (s *Store) UpdateTurnToolCall(ctx context.Context, turnID string, update store.ContentPart) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, turnID)
		if err != nil {
			return err
		}
		if turn.Status != store.TurnRunning {
			return store.ErrNotFound
		}
		// AssistantOutputSegments persists each tool use as its own message.
		var id, raw string
		if err := tx.QueryRowContext(ctx, `SELECT id,parts FROM messages WHERE turn_id=? AND kind=? AND json_extract(parts,'$[0].id')=?`,
			turnID, store.MessageKindToolUse, update.CallID).Scan(&id, &raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			return err
		}
		parts := decodeParts(raw)
		parts[0].Name = update.Name
		parts[0].ToolKind = update.ToolKind
		parts[0].Args = append(json.RawMessage(nil), update.Args...)
		_, err = tx.ExecContext(ctx, `UPDATE messages SET text=?, parts=? WHERE id=?`, store.MessageTextFromParts(parts), encodeParts(parts), id)
		return err
	})
}

func (s *Store) AppendTurnSteer(ctx context.Context, in store.AppendTurnSteerInput) (*store.AppendTurnSteerResult, error) {
	var out *store.AppendTurnSteerResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, in.TurnID)
		if err != nil {
			return err
		}
		if turn.SessionID != in.SessionID || turn.Status != store.TurnRunning {
			return store.ErrNotFound
		}
		existing, err := getUserMessageByClientMessageIDTx(ctx, tx, in.SessionID, in.ClientMessageID)
		if err == nil {
			if existing.TurnID != in.TurnID {
				return store.ErrNotFound
			}
			out = &store.AppendTurnSteerResult{Duplicate: true, UserMessage: existing}
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		maxIndex, _, err := turnOutputStatsTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		now := time.Now()
		parts := store.UserInputParts(in.UserText, in.UserParts)
		message := &store.Message{
			ID:              in.UserMessageID,
			SessionID:       in.SessionID,
			TurnID:          in.TurnID,
			Role:            store.RoleUser,
			Kind:            store.MessageKindText,
			Text:            store.TextFromParts(parts),
			Parts:           parts,
			TurnIndex:       maxIndex + 1,
			ClientMessageID: in.ClientMessageID,
			CreatedAt:       now,
		}
		if err := insertMessageTx(ctx, tx, message); err != nil {
			return err
		}
		userParts, err := json.Marshal(message.Parts)
		if err != nil {
			return err
		}
		ev := event.Event{
			SessionID:       in.SessionID,
			Kind:            event.InputSteered,
			TurnID:          in.TurnID,
			ClientMessageID: in.ClientMessageID,
			UserMessageID:   in.UserMessageID,
			Text:            message.Text,
			Parts:           userParts,
		}
		if _, err := tx.ExecContext(ctx, `UPDATE turns SET updated_at=? WHERE id=?`, unixMS(now), turn.ID); err != nil {
			return err
		}
		if err := touchSessionActivityTx(ctx, tx, turn.SessionID, now); err != nil {
			return err
		}
		out = &store.AppendTurnSteerResult{UserMessage: message, Event: &ev}
		return nil
	})
	return out, err
}

func (s *Store) ApplyTurnSteers(ctx context.Context, in store.ApplyTurnSteersInput) error {
	if len(in.MessageIDs) == 0 {
		return nil
	}
	if len(in.Events) != len(in.MessageIDs) {
		return store.ErrNotFound
	}
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		turn, err := getTurnTx(ctx, tx, in.TurnID)
		if err != nil {
			return err
		}
		if turn.Status != store.TurnRunning {
			return store.ErrNotFound
		}
		for _, ev := range in.Events {
			if ev == nil || ev.Kind != event.InputSteered || ev.SessionID != turn.SessionID || ev.TurnID != turn.ID {
				return store.ErrNotFound
			}
		}
		maxIndex, _, err := turnOutputStatsTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		now := unixMS(time.Now())
		var maxCreated int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(created_at),0) FROM messages WHERE session_id=? AND turn_id=?`,
			turn.SessionID, turn.ID,
		).Scan(&maxCreated); err != nil {
			return err
		}
		if now <= maxCreated {
			now = maxCreated + 1
		}
		for i, messageID := range in.MessageIDs {
			result, err := tx.ExecContext(ctx,
				`UPDATE messages SET turn_index=?, created_at=? WHERE id=? AND session_id=? AND turn_id=? AND role=?`,
				maxIndex+i+1, now, messageID, turn.SessionID, turn.ID, store.RoleUser,
			)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return store.ErrNotFound
			}
		}
		if err := refreshTurnPromptPreviewTx(ctx, tx, turn.SessionID, turn.ID); err != nil {
			return err
		}
		for _, ev := range in.Events {
			if err := insertEventTx(ctx, tx, ev); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) AppendCompactSummary(ctx context.Context, in store.AppendCompactSummaryInput) (*store.AppendCompactSummaryResult, error) {
	var out *store.AppendCompactSummaryResult
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, in.SessionID); err != nil {
			return err
		}
		var owner *store.Turn
		if running, err := runningTurnTx(ctx, tx, in.SessionID); err == nil {
			if running.ID != in.RunningTurnID || in.TurnID != running.ID {
				return store.ErrTurnRunning
			}
			owner = running
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		} else if in.RunningTurnID != "" {
			return store.ErrHistoryChanged
		}
		var lastID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id=? ORDER BY created_at DESC,rowid DESC LIMIT 1`, in.SessionID).Scan(&lastID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if lastID != in.ExpectedLastMessageID {
			return store.ErrHistoryChanged
		}
		now := time.Now()
		mode := in.Mode
		if mode == "" {
			mode = store.ModeChat
		}
		mode = store.NormalizeAgentMode(mode)
		if mode == "" {
			mode = store.ModeChat
		}
		turn := &store.Turn{
			ID:              in.TurnID,
			SessionID:       in.SessionID,
			ClientMessageID: in.ClientMessageID,
			Status:          store.TurnCompleted,
			Provider:        in.Provider,
			Model:           in.Model,
			Mode:            mode,
			ModelConfig:     normalizeJSON(in.ModelConfig),
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		index := 1
		kind := event.TurnCompleted
		if owner != nil {
			turn = owner
			maxIndex, _, err := turnOutputStatsTx(ctx, tx, turn.SessionID, turn.ID)
			if err != nil {
				return err
			}
			index = maxIndex + 1
			kind = event.TurnCompacted
		}

		msg := &store.Message{
			ID:        in.MessageID,
			SessionID: in.SessionID,
			TurnID:    in.TurnID,
			Role:      store.RoleSummary,
			Kind:      store.MessageKindSummary,
			Text:      in.Text,
			Parts:     store.TextPart(in.Text),
			TurnIndex: index,
			Metadata:  normalizeJSON(in.Metadata),
			CreatedAt: now,
		}
		if owner == nil {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO turns(id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
				turn.ID, turn.SessionID, turn.ClientMessageID, turn.Status, turn.Provider, turn.Model, turn.Mode, string(turn.ModelConfig), turn.Error, unixMS(now), unixMS(now),
			); err != nil {
				return err
			}
		} else {
			turn.UpdatedAt = now
			if _, err := tx.ExecContext(ctx, `UPDATE turns SET updated_at=? WHERE id=?`, unixMS(now), turn.ID); err != nil {
				return err
			}
		}
		if err := insertMessageTx(ctx, tx, msg); err != nil {
			return err
		}
		// The old request describes the context before this new summary boundary.
		if _, err := tx.ExecContext(ctx, `UPDATE session_usage SET context_usage_invalidated=1 WHERE session_id=?`, in.SessionID); err != nil {
			return err
		}
		ev := event.Event{
			SessionID:          in.SessionID,
			Kind:               kind,
			TurnID:             in.TurnID,
			AssistantMessageID: in.MessageID,
		}
		if err := insertEventTx(ctx, tx, &ev); err != nil {
			return err
		}
		if err := touchSessionActivityTx(ctx, tx, in.SessionID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_context_cooling WHERE session_id=?`, in.SessionID); err != nil {
			return err
		}
		if in.ImageThroughID != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO session_context_cooling(session_id,through_turn_id,summary_message_id,image_through_id) VALUES(?,'',?,?)`, in.SessionID, in.MessageID, in.ImageThroughID); err != nil {
				return err
			}
		}
		out = &store.AppendCompactSummaryResult{Turn: turn, Message: msg, Event: &ev}
		return nil
	})
	return out, err
}

func (s *Store) RecordUsage(ctx context.Context, in store.UsageRecordInput) (*store.UsageHourlyStat, error) {
	when := in.OccurredAt
	if when.IsZero() {
		when = time.Now()
	}
	hour := when.UTC().Truncate(time.Hour)
	now := time.Now()
	requestCount := in.RequestCount
	if requestCount <= 0 {
		requestCount = 1
	}
	inputUncached := clampNonNegative(in.InputUncachedTokens)
	inputCached := clampNonNegative(in.InputCachedTokens)
	cacheCreation := clampNonNegative(in.CacheCreationTokens)
	outputContent := clampNonNegative(in.OutputContentTokens)
	outputReasoning := clampNonNegative(in.OutputReasoningTokens)
	model := in.Model

	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO usage(
				hour_start_at,model,request_count,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,
				output_content_tokens,output_reasoning_tokens,updated_at
			) VALUES(?,?,?,?,?,?,?,?,?)
			ON CONFLICT(hour_start_at,model) DO UPDATE SET
				request_count=request_count+excluded.request_count,
				input_uncached_tokens=input_uncached_tokens+excluded.input_uncached_tokens,
				input_cached_tokens=input_cached_tokens+excluded.input_cached_tokens,
				cache_creation_tokens=cache_creation_tokens+excluded.cache_creation_tokens,
				output_content_tokens=output_content_tokens+excluded.output_content_tokens,
				output_reasoning_tokens=output_reasoning_tokens+excluded.output_reasoning_tokens,
				updated_at=excluded.updated_at`,
			unixMS(hour), model, requestCount, inputUncached, inputCached, cacheCreation,
			outputContent, outputReasoning, unixMS(now),
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.usageHourlyStat(ctx, hour, model)
}

func (s *Store) UsageHourlyStats(ctx context.Context, from, to time.Time) ([]*store.UsageHourlyStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from = from.UTC().Truncate(time.Hour)
	var rows *sql.Rows
	var err error
	if to.IsZero() {
		rows, err = s.db.QueryContext(ctx,
			`SELECT hour_start_at,model,request_count,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,
				output_content_tokens,output_reasoning_tokens,updated_at
			FROM usage
			WHERE hour_start_at>=?
			ORDER BY hour_start_at ASC, model ASC`,
			unixMS(from),
		)
	} else {
		to = to.UTC().Truncate(time.Hour)
		rows, err = s.db.QueryContext(ctx,
			`SELECT hour_start_at,model,request_count,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,
				output_content_tokens,output_reasoning_tokens,updated_at
			FROM usage
			WHERE hour_start_at>=? AND hour_start_at<?
			ORDER BY hour_start_at ASC, model ASC`,
			unixMS(from), unixMS(to),
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*store.UsageHourlyStat, 0)
	for rows.Next() {
		stat, err := scanUsageHourlyStat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, stat)
	}
	return out, rows.Err()
}

func (s *Store) usageHourlyStat(ctx context.Context, hour time.Time, model string) (*store.UsageHourlyStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanUsageHourlyStat(s.db.QueryRowContext(ctx,
		`SELECT hour_start_at,model,request_count,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,
			output_content_tokens,output_reasoning_tokens,updated_at
		FROM usage
		WHERE hour_start_at=? AND model=?`,
		unixMS(hour.UTC().Truncate(time.Hour)), model,
	))
}

func (s *Store) RecordSessionUsage(ctx context.Context, sessionID string, in store.UsageRecordInput) (*store.SessionUsageStat, error) {
	now := time.Now()
	requestCount := in.RequestCount
	if requestCount <= 0 {
		requestCount = 1
	}
	inputUncached := clampNonNegative(in.InputUncachedTokens)
	inputCached := clampNonNegative(in.InputCachedTokens)
	cacheCreation := clampNonNegative(in.CacheCreationTokens)
	outputContent := clampNonNegative(in.OutputContentTokens)
	outputReasoning := clampNonNegative(in.OutputReasoningTokens)

	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO session_usage(
				session_id,request_count,
				cumulative_input_uncached_tokens,cumulative_input_cached_tokens,cumulative_cache_creation_tokens,
				cumulative_output_content_tokens,cumulative_output_reasoning_tokens,updated_at
			) VALUES(?,?,?,?,?,?,?,?)
			ON CONFLICT(session_id) DO UPDATE SET
				request_count=request_count+excluded.request_count,
				cumulative_input_uncached_tokens=cumulative_input_uncached_tokens+excluded.cumulative_input_uncached_tokens,
				cumulative_input_cached_tokens=cumulative_input_cached_tokens+excluded.cumulative_input_cached_tokens,
				cumulative_cache_creation_tokens=cumulative_cache_creation_tokens+excluded.cumulative_cache_creation_tokens,
				cumulative_output_content_tokens=cumulative_output_content_tokens+excluded.cumulative_output_content_tokens,
				cumulative_output_reasoning_tokens=cumulative_output_reasoning_tokens+excluded.cumulative_output_reasoning_tokens,
				updated_at=excluded.updated_at`,
			sessionID, requestCount,
			inputUncached, inputCached, cacheCreation,
			outputContent, outputReasoning, unixMS(now),
		)
		if err != nil {
			return err
		}
		if !in.AccountingOnly {
			_, err = tx.ExecContext(ctx, `UPDATE session_usage SET
				last_provider=?,last_model=?,last_estimated_input_tokens=?,
				last_input_uncached_tokens=?,last_input_cached_tokens=?,last_cache_creation_tokens=?,
				last_output_content_tokens=?,last_output_reasoning_tokens=?,context_usage_invalidated=0
				WHERE session_id=?`,
				strings.TrimSpace(in.Provider), strings.TrimSpace(in.Model), clampNonNegative(in.EstimatedInputTokens),
				inputUncached, inputCached, cacheCreation, outputContent, outputReasoning, sessionID)
		}
		if err != nil || in.TurnID == "" {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO turn_usage(
			turn_id,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,output_content_tokens,output_reasoning_tokens
		) VALUES(?,?,?,?,?,?) ON CONFLICT(turn_id) DO UPDATE SET
			input_uncached_tokens=input_uncached_tokens+excluded.input_uncached_tokens,
			input_cached_tokens=input_cached_tokens+excluded.input_cached_tokens,
			cache_creation_tokens=cache_creation_tokens+excluded.cache_creation_tokens,
			output_content_tokens=output_content_tokens+excluded.output_content_tokens,
			output_reasoning_tokens=output_reasoning_tokens+excluded.output_reasoning_tokens`,
			in.TurnID, inputUncached, inputCached, cacheCreation, outputContent, outputReasoning)
		if err != nil || in.TurnRole == "" {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO turn_role_usage(
			turn_id,role,provider,model,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,output_content_tokens,output_reasoning_tokens
		) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(turn_id,role) DO UPDATE SET
			input_uncached_tokens=coalesce(input_uncached_tokens,0)+excluded.input_uncached_tokens,
			input_cached_tokens=coalesce(input_cached_tokens,0)+excluded.input_cached_tokens,
			cache_creation_tokens=coalesce(cache_creation_tokens,0)+excluded.cache_creation_tokens,
			output_content_tokens=coalesce(output_content_tokens,0)+excluded.output_content_tokens,
			output_reasoning_tokens=coalesce(output_reasoning_tokens,0)+excluded.output_reasoning_tokens`,
			in.TurnID, in.TurnRole, in.Provider, in.Model, inputUncached, inputCached, cacheCreation, outputContent, outputReasoning)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.SessionUsage(ctx, sessionID)
}

func (s *Store) MarkTurnHandoff(ctx context.Context, turnID, executorProvider, executorModel string) error {
	return s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// The turn stores the planner selection frozen at admission. An identity
		// can exist before its first report, leaving all five counts NULL.
		_, err := tx.ExecContext(ctx, `INSERT INTO turn_role_usage(turn_id,role,provider,model)
			SELECT id,?,provider,model FROM turns WHERE id=?
			UNION ALL SELECT ?,?,?,?
			ON CONFLICT(turn_id,role) DO NOTHING`,
			store.TurnUsagePlanner, turnID, turnID, store.TurnUsageExecutor, executorProvider, executorModel)
		return err
	})
}

func (s *Store) SessionUsage(ctx context.Context, sessionID string) (*store.SessionUsageStat, error) {
	var stat *store.SessionUsageStat
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		var err error
		stat, err = sessionUsageTx(ctx, tx, sessionID)
		if errors.Is(err, sql.ErrNoRows) {
			stat = &store.SessionUsageStat{SessionID: sessionID}
		} else if err != nil {
			return err
		}
		// Pick the conversation turn before inspecting its usage. A standalone
		// compaction has no user/system input, and a finished turn with no
		// report must not inherit the preceding turn's cost.
		var turnID string
		var hasUsage, handedOff bool
		var usage store.TurnTokenUsage
		err = tx.QueryRowContext(ctx, `SELECT t.id,u.turn_id IS NOT NULL,
			EXISTS(SELECT 1 FROM turn_role_usage r WHERE r.turn_id=t.id AND r.role='executor'),
			coalesce(u.input_uncached_tokens,0),coalesce(u.input_cached_tokens,0),coalesce(u.cache_creation_tokens,0),
			coalesce(u.output_content_tokens,0),coalesce(u.output_reasoning_tokens,0)
			FROM turns t LEFT JOIN turn_usage u ON u.turn_id=t.id
			WHERE t.session_id=? AND t.status!='running'
				AND EXISTS(SELECT 1 FROM messages m WHERE m.session_id=t.session_id AND m.turn_id=t.id AND m.role IN ('user','system'))
			ORDER BY t.created_at DESC,t.rowid DESC LIMIT 1`, sessionID).Scan(
			&turnID, &hasUsage, &handedOff, &usage.InputUncachedTokens, &usage.InputCachedTokens, &usage.CacheCreationTokens,
			&usage.OutputContentTokens, &usage.OutputReasoningTokens)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if hasUsage {
			stat.LastTurnUsage = &usage
		}
		if handedOff {
			stat.LastTurnRoleUsage, err = turnRoleUsageTx(ctx, tx, turnID, usage)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return stat, nil
}

func turnRoleUsageTx(ctx context.Context, tx *sql.Tx, turnID string, unassigned store.TurnTokenUsage) ([]store.TurnRoleUsage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT role,provider,model,input_uncached_tokens IS NOT NULL,
		coalesce(input_uncached_tokens,0),coalesce(input_cached_tokens,0),coalesce(cache_creation_tokens,0),
		coalesce(output_content_tokens,0),coalesce(output_reasoning_tokens,0)
		FROM turn_role_usage WHERE turn_id=? ORDER BY role='executor'`, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TurnRoleUsage
	for rows.Next() {
		var role store.TurnRoleUsage
		var tokens store.TurnTokenUsage
		var reported bool
		if err := rows.Scan(&role.Role, &role.Provider, &role.Model, &reported,
			&tokens.InputUncachedTokens, &tokens.InputCachedTokens, &tokens.CacheCreationTokens,
			&tokens.OutputContentTokens, &tokens.OutputReasoningTokens); err != nil {
			return nil, err
		}
		if reported {
			role.Tokens = &tokens
		}
		out = append(out, role)
		// Role counts are written in the same transaction as the turn total.
		// The difference is the exact reported usage without a role.
		unassigned.InputUncachedTokens -= tokens.InputUncachedTokens
		unassigned.InputCachedTokens -= tokens.InputCachedTokens
		unassigned.CacheCreationTokens -= tokens.CacheCreationTokens
		unassigned.OutputContentTokens -= tokens.OutputContentTokens
		unassigned.OutputReasoningTokens -= tokens.OutputReasoningTokens
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if unassigned != (store.TurnTokenUsage{}) {
		out = append(out, store.TurnRoleUsage{Role: store.TurnUsageOther, Tokens: &unassigned})
	}
	return out, nil
}

func (s *Store) RunningTurn(ctx context.Context, sessionID string) (*store.Turn, error) {
	var turn *store.Turn
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		turn, err = runningTurnTx(ctx, tx, sessionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return turn, nil
}

func (s *Store) RunningTurns(ctx context.Context) ([]*store.Turn, error) {
	defer s.readLock()()
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id
		FROM turns WHERE status=?`, store.TurnRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]*store.Turn, 0)
	for rows.Next() {
		turn, err := scanTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, turn)
	}
	return out, rows.Err()
}

func (s *Store) ListMessages(ctx context.Context, sessionID string, limit int) ([]*store.Message, error) {
	page, err := s.ListMessagesPage(ctx, sessionID, "", limit)
	if err != nil {
		return nil, err
	}
	return page.Messages, nil
}

func (s *Store) ListMessagesPage(ctx context.Context, sessionID string, beforeMessageID string, limit int) (*store.MessagePage, error) {
	var page *store.MessagePage
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}

		// rowid 作次级排序键:同毫秒落库的跨 turn 消息顺序必须按写入顺序确定。
		// turn_index 只在同一 turn 内排序(messagesForTurnTx)使用。
		query := `SELECT ` + messageSelectColumns + ` FROM messages WHERE session_id=? ORDER BY created_at ASC, rowid ASC`
		args := []any{sessionID}
		if beforeMessageID != "" {
			var beforeCreated int64
			var beforeRowID int64
			err := tx.QueryRowContext(ctx,
				`SELECT created_at,rowid FROM messages WHERE session_id=? AND id=?`,
				sessionID, beforeMessageID,
			).Scan(&beforeCreated, &beforeRowID)
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			if err != nil {
				return err
			}
			query = `SELECT ` + messageSelectColumns + `
				FROM messages
				WHERE session_id=? AND (created_at < ? OR (created_at=? AND rowid < ?))
				ORDER BY created_at ASC, rowid ASC`
			args = []any{sessionID, beforeCreated, beforeCreated, beforeRowID}
		}
		fetchLimit := limit
		if fetchLimit > 0 {
			fetchLimit++
			if beforeMessageID == "" {
				query = `SELECT ` + messageSelectColumns + ` FROM (
					SELECT rowid AS rid, * FROM messages WHERE session_id=? ORDER BY created_at DESC, rowid DESC LIMIT ?
				) ORDER BY created_at ASC, rid ASC`
				args = []any{sessionID, fetchLimit}
			} else {
				query = `SELECT ` + messageSelectColumns + ` FROM (
					SELECT rowid AS rid, * FROM messages
					WHERE session_id=? AND (created_at < ? OR (created_at=? AND rowid < ?))
					ORDER BY created_at DESC, rowid DESC LIMIT ?
				) ORDER BY created_at ASC, rid ASC`
				args = append(args, fetchLimit)
			}
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		out := make([]*store.Message, 0)
		for rows.Next() {
			msg, err := scanMessage(rows)
			if err != nil {
				return err
			}
			out = append(out, msg)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		hasMore := false
		if limit > 0 && len(out) > limit {
			hasMore = true
			out = out[1:]
		}
		page = &store.MessagePage{Messages: out, HasMore: hasMore}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (s *Store) GetMessage(ctx context.Context, sessionID string, messageID string) (*store.Message, error) {
	sessionID = strings.TrimSpace(sessionID)
	messageID = strings.TrimSpace(messageID)
	if sessionID == "" || messageID == "" {
		return nil, store.ErrNotFound
	}
	var msg *store.Message
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		var err error
		msg, err = scanMessage(tx.QueryRowContext(ctx,
			`SELECT `+messageSelectColumns+`
			FROM messages WHERE session_id=? AND id=?`,
			sessionID, messageID,
		))
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return msg, nil
}

func (s *Store) SearchMessages(ctx context.Context, in store.MessageSearchInput) ([]*store.Message, error) {
	if !in.Literal && !in.Exact && !historySearchAvailable() {
		return nil, store.ErrHistorySearchUnavailable
	}
	sessionID := strings.TrimSpace(in.SessionID)
	query := strings.TrimSpace(in.Query)
	if sessionID == "" {
		return nil, store.ErrInvalidSession
	}
	if query == "" {
		return nil, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := getSessionAnyTx(ctx, tx, sessionID); err != nil {
		return nil, err
	}
	if in.Exact {
		visibleClause := ""
		args := []any{sessionID, query}
		if in.VisibleTranscriptOnly {
			visibleClause = ` AND m.role IN (?, ?) AND m.kind IN (?, ?)`
			args = append(args, store.RoleUser, store.RoleAssistant, store.MessageKindText, store.MessageKindSummary)
		}
		limitClause := " LIMIT ?"
		if in.NoLimit {
			limitClause = ""
		} else {
			args = append(args, limit)
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT `+messageSelectColumnsAliasM+`
			FROM messages m
			WHERE m.session_id=? AND instr(lower(m.text), lower(?)) > 0`+visibleClause+`
			ORDER BY m.created_at DESC, m.rowid DESC`+limitClause,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("sqlite: search exact messages: %w", err)
		}
		if in.NoLimit {
			limit = 0
		}
		return collectSearchMessages(rows, nil, nil, limit)
	}
	if in.Literal {
		return searchLiteralMessagesTx(ctx, tx, sessionID, query, limit)
	}

	hits, err := searchFTSMessagesTx(ctx, tx, sessionID, query, limit)
	if err != nil {
		return nil, fmt.Errorf("sqlite: search messages: %w", err)
	}
	return hits, nil
}

func searchLiteralMessagesTx(ctx context.Context, tx *sql.Tx, sessionID, query string, limit int) ([]*store.Message, error) {
	out := make([]*store.Message, 0, limit)
	seen := make(map[string]struct{}, limit)
	queryTerms := searchtext.QueryTerms(query)
	termsIndexAvailable := historySearchAvailable() && len(queryTerms) > 0

	searchTerms := func(terms []string, operator string) error {
		if !termsIndexAvailable || len(terms) == 0 || len(out) >= limit {
			return nil
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT `+messageSelectColumnsAliasM+`
			FROM messages_terms_fts
			JOIN messages m ON m.rowid = messages_terms_fts.rowid
			WHERE messages_terms_fts MATCH ? AND m.session_id=?
			ORDER BY bm25(messages_terms_fts), m.created_at DESC, m.rowid DESC
			LIMIT ?`,
			ftsTermsExpression(terms, operator), sessionID, limit-len(out),
		)
		if err != nil {
			if recoverableHistorySearchError(err) {
				termsIndexAvailable = false
				return nil
			}
			return fmt.Errorf("sqlite: search message terms: %w", err)
		}
		out, err = collectSearchMessages(rows, out, seen, limit)
		return err
	}

	literalTerms := strings.Fields(query)
	clauses := make([]string, 0, len(literalTerms))
	args := make([]any, 0, len(literalTerms)+2)
	args = append(args, sessionID)
	for _, term := range literalTerms {
		clauses = append(clauses, `instr(lower(m.text), lower(?)) > 0`)
		args = append(args, term)
	}
	args = append(args, limit-len(out))
	rows, err := tx.QueryContext(ctx,
		`SELECT `+messageSelectColumnsAliasM+`
		FROM messages m
		WHERE m.session_id=? AND `+strings.Join(clauses, " AND ")+`
		ORDER BY m.created_at DESC, m.rowid DESC
		LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("sqlite: search literal messages: %w", err)
	}
	out, err = collectSearchMessages(rows, out, seen, limit)
	if err != nil {
		return nil, err
	}
	if err := searchTerms(queryTerms, "AND"); err != nil {
		return nil, err
	}
	if !termsIndexAvailable && len(queryTerms) > 0 && len(out) < limit {
		tokenClauses := make([]string, 0, len(queryTerms))
		tokenArgs := make([]any, 0, len(queryTerms)+2)
		tokenArgs = append(tokenArgs, sessionID)
		for _, term := range queryTerms {
			tokenClauses = append(tokenClauses, `instr(' ' || coalesce(m.search_tokens, '') || ' ', ' ' || ? || ' ') > 0`)
			tokenArgs = append(tokenArgs, term)
		}
		tokenArgs = append(tokenArgs, limit-len(out))
		rows, err := tx.QueryContext(ctx,
			`SELECT `+messageSelectColumnsAliasM+`
			FROM messages m
			WHERE m.session_id=? AND `+strings.Join(tokenClauses, " AND ")+`
			ORDER BY m.created_at DESC, m.rowid DESC
			LIMIT ?`,
			tokenArgs...,
		)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan message search terms: %w", err)
		}
		out, err = collectSearchMessages(rows, out, seen, limit)
		if err != nil {
			return nil, err
		}
	}

	if len(out) < limit {
		if err := searchTerms(significantSearchTerms(queryTerms), "OR"); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func collectSearchMessages(rows *sql.Rows, out []*store.Message, seen map[string]struct{}, limit int) ([]*store.Message, error) {
	defer rows.Close()
	if seen == nil {
		seen = make(map[string]struct{}, max(0, limit))
	}
	for rows.Next() && (limit <= 0 || len(out) < limit) {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[msg.ID]; ok {
			continue
		}
		seen[msg.ID] = struct{}{}
		out = append(out, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func ftsTermsExpression(terms []string, operator string) string {
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		quoted = append(quoted, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
	}
	return strings.Join(quoted, " "+operator+" ")
}

func significantSearchTerms(terms []string) []string {
	out := make([]string, 0, len(terms))
	for _, term := range terms {
		if len([]rune(term)) > 1 {
			out = append(out, term)
		}
	}
	if len(out) == 0 {
		return terms
	}
	return out
}

func (s *Store) RemoveAttachmentsByOrigin(ctx context.Context, sessionID, origin string) (*store.AttachmentCleanupResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	origin = strings.TrimSpace(origin)
	out := &store.AttachmentCleanupResult{}
	err := s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		if origin == "" {
			return nil
		}
		messageUpdates, err := cleanupMessageAttachmentParts(ctx, tx, sessionID, origin, out)
		if err != nil {
			return err
		}
		for _, update := range messageUpdates {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET parts=? WHERE id=?`, encodeParts(update.parts), update.id); err != nil {
				return err
			}
		}
		queuedUpdates, err := cleanupQueuedAttachmentParts(ctx, tx, sessionID, origin, out)
		if err != nil {
			return err
		}
		for _, update := range queuedUpdates {
			if _, err := tx.ExecContext(ctx, `UPDATE queued_inputs SET parts=? WHERE session_id=? AND client_message_id=?`, encodeParts(update.parts), update.sessionID, update.clientMessageID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

type messagePartsUpdate struct {
	id    string
	parts []store.ContentPart
}

type queuedPartsUpdate struct {
	sessionID       string
	clientMessageID string
	parts           []store.ContentPart
}

func cleanupMessageAttachmentParts(ctx context.Context, tx *sql.Tx, sessionID, origin string, out *store.AttachmentCleanupResult) ([]messagePartsUpdate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,parts FROM messages WHERE session_id=? AND parts LIKE ?`, sessionID, "%\"origin\":\""+origin+"\"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	updates := make([]messagePartsUpdate, 0)
	for rows.Next() {
		var id, rawParts string
		if err := rows.Scan(&id, &rawParts); err != nil {
			return nil, err
		}
		next, removed, changed := store.RemoveAttachmentPartsByOrigin(decodeParts(rawParts), origin)
		if !changed {
			continue
		}
		updates = append(updates, messagePartsUpdate{id: id, parts: next})
		out.MessageCount++
		for _, item := range removed {
			out.Attachments = append(out.Attachments, store.AttachmentCleanupItem{SessionID: sessionID, Attachment: item})
		}
	}
	return updates, rows.Err()
}

func cleanupQueuedAttachmentParts(ctx context.Context, tx *sql.Tx, sessionID, origin string, out *store.AttachmentCleanupResult) ([]queuedPartsUpdate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT client_message_id,parts FROM queued_inputs WHERE session_id=? AND parts LIKE ?`, sessionID, "%\"origin\":\""+origin+"\"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	updates := make([]queuedPartsUpdate, 0)
	for rows.Next() {
		var clientMessageID, rawParts string
		if err := rows.Scan(&clientMessageID, &rawParts); err != nil {
			return nil, err
		}
		next, removed, changed := store.RemoveAttachmentPartsByOrigin(decodeParts(rawParts), origin)
		if !changed {
			continue
		}
		updates = append(updates, queuedPartsUpdate{sessionID: sessionID, clientMessageID: clientMessageID, parts: next})
		out.QueuedInputCount++
		for _, item := range removed {
			out.Attachments = append(out.Attachments, store.AttachmentCleanupItem{SessionID: sessionID, Attachment: item})
		}
	}
	return updates, rows.Err()
}

func (s *Store) ListTurnsPage(ctx context.Context, sessionID string, beforeTurnID string, limit int) (*store.TurnPage, error) {
	var page *store.TurnPage
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}

		query := `SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM turns WHERE session_id=? ORDER BY created_at ASC, rowid ASC`
		args := []any{sessionID}
		if beforeTurnID != "" {
			var beforeCreated int64
			var beforeRowID int64
			err := tx.QueryRowContext(ctx,
				`SELECT created_at,rowid FROM turns WHERE session_id=? AND id=?`,
				sessionID, beforeTurnID,
			).Scan(&beforeCreated, &beforeRowID)
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			if err != nil {
				return err
			}
			query = `SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id
				FROM turns
				WHERE session_id=? AND (created_at < ? OR (created_at=? AND rowid < ?))
				ORDER BY created_at ASC, rowid ASC`
			args = []any{sessionID, beforeCreated, beforeCreated, beforeRowID}
		}
		fetchLimit := limit
		if fetchLimit > 0 {
			fetchLimit++
			if beforeTurnID == "" {
				query = `SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM (
					SELECT rowid AS rid, * FROM turns WHERE session_id=? ORDER BY created_at DESC, rowid DESC LIMIT ?
				) ORDER BY created_at ASC, rid ASC`
				args = []any{sessionID, fetchLimit}
			} else {
				query = `SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM (
					SELECT rowid AS rid, * FROM turns
					WHERE session_id=? AND (created_at < ? OR (created_at=? AND rowid < ?))
					ORDER BY created_at DESC, rowid DESC LIMIT ?
				) ORDER BY created_at ASC, rid ASC`
				args = append(args, fetchLimit)
			}
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		turns := make([]*store.Turn, 0)
		for rows.Next() {
			turn, err := scanTurn(rows)
			if err != nil {
				return err
			}
			turns = append(turns, turn)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		hasMore := false
		if limit > 0 && len(turns) > limit {
			hasMore = true
			turns = turns[1:]
		}
		// Never split a retry chain across pages: its original user message owns
		// the stable transcript row, including after reconnect/restart.
		for len(turns) > 0 && turns[0].RetryOfTurnID != "" {
			parent, err := getTurnTx(ctx, tx, turns[0].RetryOfTurnID)
			if err != nil {
				return err
			}
			turns = append([]*store.Turn{parent}, turns...)
		}
		if len(turns) > 0 {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM turns t, turns first
				WHERE first.id=? AND t.session_id=?
				AND (t.created_at < first.created_at OR (t.created_at=first.created_at AND t.rowid < first.rowid))
			)`, turns[0].ID, sessionID).Scan(&hasMore); err != nil {
				return err
			}
		}
		out := make([]*store.ConversationTurn, 0, len(turns))
		if len(turns) == 0 {
			page = &store.TurnPage{Turns: out, HasMore: hasMore}
			return nil
		}
		turnIDs := make([]string, 0, len(turns))
		for _, turn := range turns {
			turnIDs = append(turnIDs, turn.ID)
		}
		messagesByTurn, err := messagesForTurnsTx(ctx, tx, turns[0].SessionID, turnIDs)
		if err != nil {
			return err
		}
		fileChangesByTurn, err := turnFileChangesForTurnsTx(ctx, tx, turns[0].SessionID, turnIDs)
		if err != nil {
			return err
		}
		fileChangeStatesByTurn, err := turnFileChangeStatesForTurnsTx(ctx, tx, turns[0].SessionID, turnIDs)
		if err != nil {
			return err
		}
		for _, turn := range turns {
			messages := messagesByTurn[turn.ID]
			if messages == nil {
				messages = []*store.Message{}
			}
			fileChanges := fileChangesByTurn[turn.ID]
			if fileChanges == nil {
				fileChanges = []*store.TurnFileChange{}
			}
			stateSnapshot := fileChangeStatesByTurn[turn.ID]
			out = append(out, conversationTurnFromSQL(turn, messages, fileChanges, stateSnapshot.state, stateSnapshot.revision))
		}
		page = &store.TurnPage{Turns: out, HasMore: hasMore}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (s *Store) GetConversationTurn(ctx context.Context, sessionID string, turnID string) (*store.ConversationTurn, error) {
	var out *store.ConversationTurn
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}
		row := tx.QueryRowContext(ctx,
			`SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM turns WHERE session_id=? AND id=?`,
			sessionID, turnID,
		)
		turn, err := scanTurn(row)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		messages, err := messagesForTurnTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		fileChanges, err := turnFileChangesForTurnTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		fileChangeState, fileChangeRevision, err := turnFileChangeStateForTurnTx(ctx, tx, turn.SessionID, turn.ID)
		if err != nil {
			return err
		}
		out = conversationTurnFromSQL(turn, messages, fileChanges, fileChangeState, fileChangeRevision)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) EventsAfter(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]event.Event, error) {
	out := make([]event.Event, 0)
	err := s.readTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := getSessionTx(ctx, tx, sessionID); err != nil {
			return err
		}

		query := `SELECT payload FROM events WHERE session_id=? AND seq>? ORDER BY seq ASC`
		args := []any{sessionID, afterSeq}
		if limit > 0 {
			query += ` LIMIT ?`
			args = append(args, limit)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var payload string
			if err := rows.Scan(&payload); err != nil {
				return err
			}
			var ev event.Event
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				return err
			}
			out = append(out, ev)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) LatestSeq(ctx context.Context, sessionID string) (int64, error) {
	defer s.readLock()()
	if _, err := s.getSessionDB(ctx, sessionID); err != nil {
		return 0, err
	}
	var seq int64
	if err := s.readDB.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq),0) FROM events WHERE session_id=?`, sessionID,
	).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// getSessionDB 是 getSessionTx 的免事务版本,服务只读单查。
func (s *Store) getSessionDB(ctx context.Context, id string) (*store.Session, error) {
	sess, err := scanSession(s.readDB.QueryRowContext(ctx,
		`SELECT `+sessionSelectColumnsAliasS+` FROM sessions s WHERE s.id=? AND s.archived_at=0`, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return sess, err
}

func (s *Store) getProjectDB(ctx context.Context, id string) (*store.Project, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+projectSelectColumns+` FROM projects WHERE id=?`, id)
	project, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return project, nil
}

type transactionEventsKey struct{}

func (s *Store) tx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var events []event.Event
	ctx = context.WithValue(ctx, transactionEventsKey{}, &events)
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Keep allocation, commit and nonblocking delivery under the same lock.
	// Callers can do follow-up work after returning without reordering seq.
	if s.publishEvent != nil {
		for _, ev := range events {
			s.publishEvent(ev)
		}
	}
	return nil
}

func getSessionTx(ctx context.Context, tx *sql.Tx, id string) (*store.Session, error) {
	sess, err := scanSession(tx.QueryRowContext(ctx,
		`SELECT `+sessionSelectColumnsAliasS+` FROM sessions s WHERE s.id=? AND s.archived_at=0`, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return sess, err
}

func getSessionAnyTx(ctx context.Context, tx *sql.Tx, id string) (*store.Session, error) {
	sess, err := scanSession(tx.QueryRowContext(ctx,
		`SELECT `+sessionSelectColumnsAliasS+` FROM sessions s WHERE s.id=?`, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return sess, err
}

// Session activity and the project's high-water mark commit together.
func touchSessionActivityTx(ctx context.Context, tx *sql.Tx, sessionID string, at time.Time) error {
	// Reusing an archived child makes its new activity visible again.
	if err := restoreSubtaskTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at=? WHERE id=?`, unixMS(at), sessionID); err != nil {
		return err
	}
	return advanceProjectActivityTx(ctx, tx, sessionID)
}

func advanceProjectActivityTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE projects SET last_activity_at=MAX(last_activity_at,
		(SELECT last_activity_at FROM sessions WHERE id=?))
		WHERE id=(SELECT project_id FROM sessions WHERE id=?)`, sessionID, sessionID)
	return err
}

func getProjectTx(ctx context.Context, tx *sql.Tx, id string) (*store.Project, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+projectSelectColumns+` FROM projects WHERE id=?`, id)
	project, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return project, nil
}

func getTurnTx(ctx context.Context, tx *sql.Tx, id string) (*store.Turn, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id FROM turns WHERE id=?`, id,
	)
	turn, err := scanTurn(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return turn, nil
}

func getTurnByClientMessageIDTx(ctx context.Context, tx *sql.Tx, sessionID, clientMessageID string) (*store.Turn, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id
		FROM turns WHERE session_id=? AND client_message_id=?`,
		sessionID, clientMessageID,
	)
	turn, err := scanTurn(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return turn, nil
}

func runningTurnTx(ctx context.Context, tx *sql.Tx, sessionID string) (*store.Turn, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id,session_id,client_message_id,status,provider,model,mode,model_config,error,created_at,updated_at,retry_of_turn_id
		FROM turns WHERE session_id=? AND status=?`,
		sessionID, store.TurnRunning,
	)
	turn, err := scanTurn(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return turn, nil
}

func getUserMessageByClientMessageIDTx(ctx context.Context, tx *sql.Tx, sessionID, clientMessageID string) (*store.Message, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+messageSelectColumns+`
		FROM messages WHERE session_id=? AND role=? AND client_message_id=?`,
		sessionID, store.RoleUser, clientMessageID,
	)
	msg, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return msg, err
}

func getQueuedInputTx(ctx context.Context, tx *sql.Tx, sessionID, clientMessageID string) (*store.QueuedInput, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT session_id,client_message_id,text,parts,status,provider,model,mode,model_config,turn_id,created_at,updated_at
		FROM queued_inputs WHERE session_id=? AND client_message_id=?`,
		sessionID, clientMessageID,
	)
	input, err := scanQueuedInput(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return input, err
}

func firstQueuedInputTx(ctx context.Context, tx *sql.Tx, sessionID string) (*store.QueuedInput, error) {
	// Only active queue entries participate; cancelled entries remain cancelled
	// instead of being marked promoted without a canonical user message.
	row := tx.QueryRowContext(ctx,
		`SELECT session_id,client_message_id,text,parts,status,provider,model,mode,model_config,turn_id,created_at,updated_at
		FROM queued_inputs
		WHERE session_id=? AND status IN (?,?)
		ORDER BY sort_order ASC, rowid ASC
		LIMIT 1`,
		sessionID, store.QueuedInputQueued, store.QueuedInputEditing,
	)
	input, err := scanQueuedInput(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return input, err
}

// Old turn-bound receipts used index zero. For those rows, recover their
// insertion order among messages recorded in the same millisecond.
const turnMessageOrder = `m.created_at, CASE WHEN m.turn_index=0 AND m.kind='collaboration_result' THEN
	(SELECT COALESCE(MAX(p.turn_index),0) FROM messages p
	 WHERE p.session_id=m.session_id AND p.turn_id=m.turn_id AND p.rowid<m.rowid)
	ELSE m.turn_index END, m.rowid`

// messagesForTurnsTx 按 turn_id 批量读取消息，减少分页查询往返次数。
func messagesForTurnsTx(ctx context.Context, tx *sql.Tx, sessionID string, turnIDs []string) (map[string][]*store.Message, error) {
	out := make(map[string][]*store.Message, len(turnIDs))
	if len(turnIDs) == 0 {
		return out, nil
	}
	err := forEachSQLInBatch(turnIDs, []any{sessionID}, func(placeholders string, args []any) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+messageSelectColumns+`
			FROM messages m WHERE session_id=? AND turn_id IN (`+placeholders+`) ORDER BY `+turnMessageOrder,
			args...,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			msg, err := scanMessage(rows)
			if err != nil {
				return err
			}
			out[msg.TurnID] = append(out[msg.TurnID], msg)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return rows.Close()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func messagesForTurnTx(ctx context.Context, tx *sql.Tx, sessionID, turnID string) ([]*store.Message, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+messageSelectColumns+`
		FROM messages m WHERE session_id=? AND turn_id=? ORDER BY `+turnMessageOrder,
		sessionID, turnID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*store.Message, 0, 2)
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

func conversationTurnFromSQL(turn *store.Turn, messages []*store.Message, fileChanges []*store.TurnFileChange, fileChangeState store.TurnFileChangeState, fileChangeRevision int64) *store.ConversationTurn {
	visibleMessages := make([]*store.Message, 0, len(messages))
	for _, message := range messages {
		if !store.IsProtocolOnlyMessage(message) {
			visibleMessages = append(visibleMessages, message)
		}
	}
	return &store.ConversationTurn{
		LocalAgentContext:  turn.LocalAgentContext,
		RetryOfTurnID:      turn.RetryOfTurnID,
		ID:                 turn.ID,
		SessionID:          turn.SessionID,
		ClientMessageID:    turn.ClientMessageID,
		Status:             turn.Status,
		Provider:           turn.Provider,
		Model:              turn.Model,
		Mode:               turn.Mode,
		Error:              turn.Error,
		CreatedAt:          turn.CreatedAt,
		UpdatedAt:          turn.UpdatedAt,
		Messages:           visibleMessages,
		FileChanges:        fileChanges,
		FileChangeState:    fileChangeState,
		FileChangeRevision: fileChangeRevision,
	}
}

func insertEventTx(ctx context.Context, tx *sql.Tx, ev *event.Event) error {
	if !ev.Persistent() {
		return nil
	}
	events, ok := ctx.Value(transactionEventsKey{}).(*[]event.Event)
	if !ok {
		return errors.New("persisted event requires a store transaction")
	}
	var seq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq),0)+1 FROM events WHERE session_id=?`, ev.SessionID,
	).Scan(&seq); err != nil {
		return err
	}
	ev.Seq = seq
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events(session_id,seq,kind,turn_id,payload,created_at) VALUES(?,?,?,?,?,?)`,
		ev.SessionID, ev.Seq, ev.Kind, ev.TurnID, string(payload), unixMS(time.Now()),
	); err != nil {
		return err
	}
	if ev.Seq > store.EventsRetainPerSession {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM events WHERE session_id=? AND seq<=?`,
			ev.SessionID, ev.Seq-store.EventsRetainPerSession,
		); err != nil {
			return err
		}
	}
	// Use exactly the serialized event written to SQLite, independent of
	// subsequent mutations to the caller's returned event or its slices.
	var committed event.Event
	if err := json.Unmarshal(payload, &committed); err != nil {
		return err
	}
	*events = append(*events, committed)
	return nil
}

type messageScanner interface {
	Scan(dest ...any) error
}

func encodeSessionModel(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func scanSession(row messageScanner) (*store.Session, error) {
	var execution, approval string
	var sess store.Session
	var created, updated, lastActivity, archived int64
	var loadedPluginIDs string
	if err := row.Scan(
		&sess.ID,
		&sess.Title,
		&sess.PendingTitleTurnID,
		&sess.Provider,
		&sess.Model,
		&sess.ReasoningEffort,
		&sess.ReasoningModelKey,
		&sess.CodexAccountID,
		&execution,
		&approval,
		&sess.ApprovalMode,
		&sess.ActiveMode,
		&sess.ModeLease,
		&sess.ProjectID,
		&loadedPluginIDs,
		&sess.Pinned,
		&sess.PinnedOrder,
		&created,
		&updated,
		&lastActivity,
		&archived,
		&sess.Running,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(execution), &sess.ExecutionModel); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(approval), &sess.ApprovalModel); err != nil {
		return nil, err
	}
	if err := decodeStringList(loadedPluginIDs, &sess.LoadedPluginIDs); err != nil {
		return nil, err
	}
	sess.ActiveMode = store.NormalizeAgentMode(sess.ActiveMode)
	if sess.ActiveMode == "" {
		sess.ActiveMode = store.ModeChat
	}
	sess.CreatedAt = timeFromMS(created)
	sess.UpdatedAt = timeFromMS(updated)
	sess.LastActivityAt = timeFromMS(lastActivity)
	if archived > 0 {
		archivedAt := timeFromMS(archived)
		sess.ArchivedAt = &archivedAt
	}
	return &sess, nil
}

func scanProject(row messageScanner) (*store.Project, error) {
	var project store.Project
	var rootDirs string
	var created, updated, lastActivity int64
	if err := row.Scan(&project.ID, &project.Name, &rootDirs, &created, &updated, &lastActivity); err != nil {
		return nil, err
	}
	project.RootDirs = store.NormalizeProjectDirs(decodeStringSlice(rootDirs))
	project.CreatedAt, project.UpdatedAt = timeFromMS(created), timeFromMS(updated)
	project.LastActivityAt = timeFromMS(lastActivity)
	return &project, nil
}

func scanTurn(row messageScanner) (*store.Turn, error) {
	var turn store.Turn
	var modelConfig string
	var created, updated int64
	err := row.Scan(
		&turn.ID,
		&turn.SessionID,
		&turn.ClientMessageID,
		&turn.Status,
		&turn.Provider,
		&turn.Model,
		&turn.Mode,
		&modelConfig,
		&turn.Error,
		&created,
		&updated,
		&turn.RetryOfTurnID,
	)
	if err != nil {
		return nil, err
	}
	turn.ModelConfig = normalizeJSON(json.RawMessage(modelConfig))
	var metadata struct {
		LocalAgentContext *store.LocalAgentContext `json:"localAgentContext"`
	}
	if err := json.Unmarshal(turn.ModelConfig, &metadata); err != nil {
		return nil, err
	}
	turn.LocalAgentContext = metadata.LocalAgentContext
	turn.Mode = store.NormalizeAgentMode(turn.Mode)
	if turn.Mode == "" {
		turn.Mode = store.ModeChat
	}
	turn.CreatedAt, turn.UpdatedAt = timeFromMS(created), timeFromMS(updated)
	return &turn, nil
}

func scanMessage(row messageScanner) (*store.Message, error) {
	var msg store.Message
	var parts string
	var metadata string
	var interrupted int
	var created int64
	err := row.Scan(
		&msg.ID,
		&msg.SessionID,
		&msg.TurnID,
		&msg.Role,
		&msg.Kind,
		&msg.Text,
		&parts,
		&msg.TurnIndex,
		&metadata,
		&msg.ClientMessageID,
		&interrupted,
		&created,
	)
	if err != nil {
		return nil, err
	}
	msg.Parts = decodeParts(parts)
	msg.Metadata, msg.ProviderState = store.DecodeMessageMetadataFromStorage(normalizeMessageMetadata(metadata))
	msg.Interrupted = interrupted != 0
	msg.CreatedAt = timeFromMS(created)
	return &msg, nil
}

func scanQueuedInput(row messageScanner) (*store.QueuedInput, error) {
	var input store.QueuedInput
	var parts string
	var modelConfig string
	var created, updated int64
	err := row.Scan(
		&input.SessionID,
		&input.ClientMessageID,
		&input.Text,
		&parts,
		&input.Status,
		&input.Provider,
		&input.Model,
		&input.Mode,
		&modelConfig,
		&input.TurnID,
		&created,
		&updated,
	)
	if err != nil {
		return nil, err
	}
	input.Parts = decodeParts(parts)
	input.ModelConfig = normalizeJSON(json.RawMessage(modelConfig))
	input.Mode = store.NormalizeAgentMode(input.Mode)
	if input.Mode == "" {
		input.Mode = store.ModeChat
	}
	input.CreatedAt, input.UpdatedAt = timeFromMS(created), timeFromMS(updated)
	return &input, nil
}

func scanUsageHourlyStat(row messageScanner) (*store.UsageHourlyStat, error) {
	var stat store.UsageHourlyStat
	var hourStart, updated int64
	err := row.Scan(
		&hourStart,
		&stat.Model,
		&stat.RequestCount,
		&stat.InputUncachedTokens,
		&stat.InputCachedTokens,
		&stat.CacheCreationTokens,
		&stat.OutputContentTokens,
		&stat.OutputReasoningTokens,
		&updated,
	)
	if err != nil {
		return nil, err
	}
	stat.HourStartAt = timeFromMS(hourStart)
	stat.UpdatedAt = timeFromMS(updated)
	return &stat, nil
}

func sessionUsageTx(ctx context.Context, tx *sql.Tx, sessionID string) (*store.SessionUsageStat, error) {
	return scanSessionUsageStat(tx.QueryRowContext(ctx,
		`SELECT session_id,request_count,context_usage_invalidated,
			last_provider,last_model,last_estimated_input_tokens,
			last_input_uncached_tokens,last_input_cached_tokens,last_cache_creation_tokens,
			last_output_content_tokens,last_output_reasoning_tokens,
			cumulative_input_uncached_tokens,cumulative_input_cached_tokens,cumulative_cache_creation_tokens,
			cumulative_output_content_tokens,cumulative_output_reasoning_tokens,updated_at
		FROM session_usage WHERE session_id=?`,
		sessionID,
	))
}

func scanSessionUsageStat(row messageScanner) (*store.SessionUsageStat, error) {
	var stat store.SessionUsageStat
	var updated int64
	err := row.Scan(
		&stat.SessionID,
		&stat.RequestCount,
		&stat.ContextUsageInvalidated,
		&stat.LastProvider,
		&stat.LastModel,
		&stat.LastEstimatedInputTokens,
		&stat.LastInputUncachedTokens,
		&stat.LastInputCachedTokens,
		&stat.LastCacheCreationTokens,
		&stat.LastOutputContentTokens,
		&stat.LastOutputReasoningTokens,
		&stat.CumulativeInputUncachedTokens,
		&stat.CumulativeInputCachedTokens,
		&stat.CumulativeCacheCreationTokens,
		&stat.CumulativeOutputContentTokens,
		&stat.CumulativeOutputReasoningTokens,
		&updated,
	)
	if err != nil {
		return nil, err
	}
	stat.UpdatedAt = timeFromMS(updated)
	return &stat, nil
}

func validQueuedInputStatus(status store.QueuedInputStatus) bool {
	switch status {
	case store.QueuedInputQueued, store.QueuedInputEditing, store.QueuedInputCancelled, store.QueuedInputPromoted:
		return true
	default:
		return false
	}
}

func turnOutputStatsTx(ctx context.Context, tx *sql.Tx, sessionID, turnID string) (int, string, error) {
	var maxIndex int
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(turn_index),0) FROM messages WHERE session_id=? AND turn_id=? AND turn_index>0`,
		sessionID, turnID,
	).Scan(&maxIndex)
	if err != nil {
		return 0, "", err
	}
	var firstID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM messages
		 WHERE session_id=? AND turn_id=? AND turn_index>0 AND role NOT IN (?,?)
		 ORDER BY turn_index ASC LIMIT 1`,
		sessionID, turnID, store.RoleUser, store.RoleSystem,
	).Scan(&firstID)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return maxIndex, firstID, err
}

func appendTurnOutputSegmentsTx(ctx context.Context, tx *sql.Tx, turn *store.Turn, maxIndex int, segments []store.AssistantOutputSegment, interrupted bool, now time.Time, execution bool) ([]*store.Message, error) {
	out := make([]*store.Message, 0, len(segments))
	for i, segment := range segments {
		turnIndex := maxIndex + i + 1
		msg := &store.Message{
			ID:          store.NewID("msg"),
			SessionID:   turn.SessionID,
			TurnID:      turn.ID,
			Role:        segment.Role,
			Kind:        segment.Kind,
			Text:        segment.Text,
			Parts:       store.CloneContentParts(segment.Parts),
			TurnIndex:   turnIndex,
			Interrupted: interrupted && i == len(segments)-1,
			CreatedAt:   now,
		}
		if execution {
			msg.Metadata = json.RawMessage(store.ExecutionMetadata)
		}
		if err := insertMessageTx(ctx, tx, msg); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

func lastAssistantMessage(messages []*store.Message) *store.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i] != nil && messages[i].Role == store.RoleAssistant {
			return messages[i]
		}
	}
	return nil
}

func latestAssistantMessageForTurnTx(ctx context.Context, tx *sql.Tx, sessionID, turnID string) (*store.Message, error) {
	msg, err := scanMessage(tx.QueryRowContext(ctx,
		`SELECT `+messageSelectColumns+`
		 FROM messages
		 WHERE session_id=? AND turn_id=? AND role=?
		 ORDER BY turn_index DESC, rowid DESC
		 LIMIT 1`,
		sessionID, turnID, store.RoleAssistant,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return msg, err
}

func encodeParts(parts []store.ContentPart) string {
	normalized := store.NormalizeContentParts(parts)
	if len(normalized) == 0 {
		return "[]"
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return "[]"
	}
	return string(data)
}

func insertMessageTx(ctx context.Context, tx *sql.Tx, msg *store.Message) error {
	// ApplyTurnSteers may move an answer to max(created_at)+1ms so it follows
	// the tool result. A fast continuation can arrive in that same millisecond:
	// keep subsequent inserts at least as new, using rowid for ties, rather than
	// letting model/history pagination put the continuation before the answer.
	var latest int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(created_at),0) FROM messages WHERE session_id=?`, msg.SessionID).Scan(&latest); err != nil {
		return err
	}
	if unixMS(msg.CreatedAt) < latest {
		msg.CreatedAt = timeFromMS(latest)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO messages(id,session_id,turn_id,role,kind,text,search_tokens,parts,turn_index,metadata,client_message_id,interrupted,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.ID,
		msg.SessionID,
		msg.TurnID,
		msg.Role,
		msg.Kind,
		msg.Text,
		searchtext.IndexText(msg.Text),
		encodeParts(msg.Parts),
		msg.TurnIndex,
		string(store.EncodeMessageMetadataForStorage(msg.Metadata, msg.ProviderState)),
		msg.ClientMessageID,
		boolInt(msg.Interrupted),
		unixMS(msg.CreatedAt),
	)
	if err != nil {
		return err
	}
	if msg.TurnID != "" && (msg.Role == store.RoleAssistant || msg.Role == store.RoleTool) && len(outputParts(msg.Parts)) > 0 {
		if err := indexOutputTx(ctx, tx, msg.TurnID, msg.SessionID, msg.ID); err != nil {
			return err
		}
	}
	if msg.Role == store.RoleUser && msg.TurnID != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE turns SET prompt_preview=? WHERE session_id=? AND id=?
			 AND NOT EXISTS (
				SELECT 1 FROM messages m
				WHERE m.session_id=turns.session_id AND m.turn_id=turns.id
					AND m.role='user' AND m.id<>? AND m.turn_index<=?
			 )`,
			truncateOutlinePreview(msg.Text), msg.SessionID, msg.TurnID, msg.ID, msg.TurnIndex,
		); err != nil {
			return err
		}
	} else if msg.Role == store.RoleAssistant && msg.Kind == store.MessageKindText && msg.Text != "" && msg.TurnID != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE turns SET answer_preview=? WHERE session_id=? AND id=?
			 AND NOT EXISTS (
				SELECT 1 FROM messages m
				WHERE m.session_id=turns.session_id AND m.turn_id=turns.id
					AND m.role='assistant' AND m.kind='text' AND m.text<>'' AND m.turn_index>?
			 )`,
			truncateOutlinePreview(msg.Text), msg.SessionID, msg.TurnID, msg.TurnIndex,
		); err != nil {
			return err
		}
	} else if msg.Role == store.RoleTool && msg.TurnID != "" {
		if title := turnTopicTitleFromParts(msg.Parts); title != "" {
			if err := finishSessionTitleTx(ctx, tx, msg, title); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE turns SET topic_title=? WHERE session_id=? AND id=?`, title, msg.SessionID, msg.TurnID); err != nil {
				return err
			}
		}
	}
	return nil
}

// turnTopicTitleFromParts 提取工具消息中最后一次成功的主题标记。
func turnTopicTitleFromParts(parts []store.ContentPart) string {
	for i := len(parts) - 1; i >= 0; i-- {
		part := parts[i]
		if part.Type != store.ContentPartToolResult || part.Name != "builtin_set_turn_topic" || !part.Ok {
			continue
		}
		var payload struct {
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(part.Content), &payload) == nil && payload.Title != "" {
			return payload.Title
		}
	}
	return ""
}

func decodeParts(raw string) []store.ContentPart {
	var parts []store.ContentPart
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &parts)
	}
	return store.NormalizeContentParts(parts)
}

func encodeStringSlice(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	data, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(data)
}

func decodeStringSlice(raw string) []string {
	var out []string
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func sessionModelKey(providerName, model string) string {
	return strings.TrimSpace(providerName) + ":" + strings.TrimSpace(model)
}

func normalizeJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	if !json.Valid(raw) {
		return json.RawMessage(`{}`)
	}
	return append(json.RawMessage(nil), raw...)
}

func normalizeMessageMetadata(raw string) json.RawMessage {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		return nil
	}
	return normalizeJSON(json.RawMessage(raw))
}

func encodeStringList(values []string) string {
	data, _ := json.Marshal(store.NormalizePluginIDs(values))
	return string(data)
}

func decodeStringList(raw string, target *[]string) error {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return fmt.Errorf("decode string list: %w", err)
	}
	*target = store.NormalizePluginIDs(values)
	return nil
}

func unixMS(t time.Time) int64 { return t.UnixNano() / int64(time.Millisecond) }

func timeFromMS(ms int64) time.Time { return time.Unix(0, ms*int64(time.Millisecond)) }

func clampNonNegative(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
