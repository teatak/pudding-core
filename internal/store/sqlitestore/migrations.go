package sqlitestore

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/store"
)

const (
	baselineSchemaVersion      = 1
	currentSchemaLayoutVersion = 8
	currentSchemaVersion       = 82
)

var (
	ErrUnsupportedSchema = errors.New("sqlite: unsupported database schema")
	ErrSchemaTooNew      = errors.New("sqlite: database schema is newer than this application")
)

type schemaMigration func(*sql.Tx) error

// schemaMigrations is keyed by the destination version. Version 1 is the
// signed 0.1.1 baseline and is bootstrapped separately for existing databases.
// Unpublished workspace migrations 14–16 are consolidated into destination 17.
// Unpublished Studio migrations 27–29 are consolidated into destination 30.
// Unpublished Studio migrations 33–46 are consolidated into destination 47.
// Handoff development versions 76 and 77 are sources for a single migration to 79.
var schemaMigrations = map[int]schemaMigration{
	82: func(tx *sql.Tx) error {
		if err := addTableColumnIfMissing(tx, "sessions", "codex_account_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		// Preserve the last registration used in each role, including archived chats.
		// A registration can be signed out. Never substitute another account for it.
		_, err := tx.Exec(`UPDATE sessions AS s SET codex_account_id=coalesce((
			SELECT json_extract(model_config,'$.localAgent.accountID') FROM turns
			WHERE session_id=s.id AND provider='local_agent:codex' AND json_valid(model_config)
			AND json_extract(model_config,'$.localAgent.accountID') != ''
			ORDER BY created_at DESC,rowid DESC LIMIT 1),'')
			WHERE codex_account_id='' AND EXISTS (SELECT 1 FROM turns WHERE session_id=s.id AND provider='local_agent:codex');
		UPDATE sessions AS s SET execution_model=json_patch(execution_model,json_object('codexAccountID',(
			SELECT json_extract(model_config,'$.execution.config.localAgent.accountID') FROM turns
			WHERE session_id=s.id AND json_valid(model_config) AND json_extract(model_config,'$.execution.provider')='local_agent:codex'
			AND json_extract(model_config,'$.execution.config.localAgent.accountID') != ''
			ORDER BY created_at DESC,rowid DESC LIMIT 1)))
			WHERE json_extract(execution_model,'$.provider')='local_agent:codex' AND json_extract(execution_model,'$.codexAccountID') IS NULL`)
		return err
	},
	81: func(tx *sql.Tx) error {
		_, err := tx.Exec(store.OutputTurnsSchema)
		return err
	},
	80: func(tx *sql.Tx) error {
		return addTableColumnIfMissing(tx, "sessions", "approval_model", "TEXT NOT NULL DEFAULT 'null'")
	},
	79: func(tx *sql.Tx) error {
		if err := addTableColumnIfMissing(tx, "sessions", "execution_model", "TEXT NOT NULL DEFAULT 'null'"); err != nil {
			return err
		}
		_, err := tx.Exec(store.TurnRoleUsageSchema)
		return err
	},
	75: func(tx *sql.Tx) error {
		return addTableColumnIfMissing(tx, "assistant_task_dispatches", "collect_result", "INTEGER NOT NULL DEFAULT 1")
	},
	74: func(tx *sql.Tx) error {
		if err := addTableColumnIfMissing(tx, "session_usage", "context_usage_invalidated", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		// Older versions used summary requests as context/calibration snapshots.
		_, err := tx.Exec(`UPDATE session_usage SET context_usage_invalidated=1,last_estimated_input_tokens=0
			WHERE EXISTS(SELECT 1 FROM messages m WHERE m.session_id=session_usage.session_id
				AND m.role='summary' AND m.created_at>=session_usage.updated_at)`)
		return err
	},
	73: func(tx *sql.Tx) error {
		// ACP already reported a whole turn. Preserve its last known total
		// when the recorded timestamp falls inside that native-provider turn.
		_, err := tx.Exec(store.TurnUsageSchema + `
			INSERT INTO turn_usage(turn_id,input_uncached_tokens,input_cached_tokens,cache_creation_tokens,output_content_tokens,output_reasoning_tokens)
			SELECT t.id,s.last_input_uncached_tokens,s.last_input_cached_tokens,s.last_cache_creation_tokens,
				s.last_output_content_tokens,s.last_output_reasoning_tokens
			FROM session_usage s JOIN turns t ON t.id=(
				SELECT min(id) FROM turns WHERE session_id=s.session_id AND provider=s.last_provider
					AND created_at<=s.updated_at AND updated_at>=s.updated_at
				HAVING count(*)=1)
			WHERE s.last_provider='local_agent:antigravity'
			ON CONFLICT(turn_id) DO NOTHING;`)
		return err
	},
	72: func(tx *sql.Tx) error {
		return addTableColumnIfMissing(tx, "sessions", "pending_title_turn_id", "TEXT NOT NULL DEFAULT ''")
	},
	71: func(tx *sql.Tx) error {
		_, err := tx.Exec(store.AgyConversationSchema + `
			INSERT OR IGNORE INTO agy_conversations(agent_session_id,session_id)
			SELECT json_extract(state,'$.agentSessionID'),session_id FROM local_agent_sessions
			WHERE provider='local_agent:antigravity' AND json_extract(state,'$.agentSessionID')!='';`)
		return err
	},
	70: func(tx *sql.Tx) error {
		exists, err := tableColumnExists(tx, "local_agent_sessions", "account_id")
		if err != nil || exists {
			return err
		}
		_, err = tx.Exec(`ALTER TABLE local_agent_sessions RENAME TO local_agent_sessions_v69;` + store.LocalAgentSchema + `
    INSERT INTO local_agent_sessions(session_id,provider,account_id,state)
      SELECT session_id,'local_agent:antigravity','',state FROM local_agent_sessions_v69;
    DROP TABLE local_agent_sessions_v69;`)
		return err
	},
	69: func(tx *sql.Tx) error {
		if err := addTableColumnIfMissing(tx, "sessions", "approval_mode", "TEXT NOT NULL DEFAULT 'auto'"); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE sessions SET approval_mode=projects.approval_mode FROM projects WHERE sessions.project_id=projects.id AND projects.approval_mode!='auto';
			UPDATE sessions SET approval_mode=p.approval_mode FROM session_children c JOIN sessions p ON p.id=c.parent_session_id WHERE sessions.id=c.child_session_id AND sessions.approval_mode!=p.approval_mode;
			UPDATE projects SET approval_mode='auto' WHERE approval_mode!='auto';`)
		return err
	},
	68: func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS local_agent_sessions (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    state TEXT NOT NULL
);
`)
		return err
	},
	// v66 was an unpublished experiment that classified conversations by source.
	67: func(tx *sql.Tx) error {
		exists, err := tableColumnExists(tx, "sessions", "kind")
		if err != nil || !exists {
			return err
		}
		_, err = tx.Exec("ALTER TABLE sessions DROP COLUMN kind")
		return err
	},
	65: func(tx *sql.Tx) error {
		if err := addTableColumnIfMissing(tx, "external_agent_bindings", "agent_title", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		return addTableColumnIfMissing(tx, "external_agent_bindings", "agent_icon", "TEXT NOT NULL DEFAULT ''")
	},
	64: func(tx *sql.Tx) error {
		_, err := tx.Exec(store.ExternalAgentSchema)
		return err
	},
	61: migrateSessionDirectoriesV61,
	62: migrateTurnTopicV62,
	63: migrateTurnOutlinePreviewV63,
	60: func(tx *sql.Tx) error {
		return addTableColumnIfMissing(tx, "session_context_cooling", "image_through_id", `TEXT NOT NULL DEFAULT ''`)
	},
	59: migrateAssistantTaskOriginV59,
	58: migrateAssistantTasksV58,
	57: migrateAssistantAppearanceHistoryV57,
	56: migrateAssistantAppearanceV56,
	55: migrateAssistantPaletteV55,
	54: migrateAssistantMemoriesV54,
	53: migrateAssistantV53,
	52: migrateAssistantV52,
	51: func(tx *sql.Tx) error { _, err := tx.Exec(assistantSchema); return err },
	50: func(tx *sql.Tx) error { _, err := tx.Exec(contextCoolingSchema); return err },
	49: func(tx *sql.Tx) error { _, err := tx.Exec(projectRequestsSchema); return err },
	48: func(tx *sql.Tx) error { _, err := tx.Exec(sessionPluginConnectionsSchema); return err },
	47: migrateStudioV47,
	32: migratePreauthorizedRemotePairings,
	31: migrateRemoteAccess,
	30: func(tx *sql.Tx) error { return migrateStudioAndPlugins(tx, "") },
	26: func(tx *sql.Tx) error {
		_, err := tx.Exec(`ALTER TABLE canvas_resources ADD COLUMN icon TEXT NOT NULL DEFAULT '';
ALTER TABLE canvas_resources ADD COLUMN icon_color TEXT NOT NULL DEFAULT '';`)
		return err
	},
	25: func(tx *sql.Tx) error { return migrateFinalCanvases(tx, "") },
	24: func(tx *sql.Tx) error {
		// Early development v23 databases were opened before run snapshots
		// were added. Keep the completed v23 layout and its snapshots intact.
		exists, err := tableColumnExists(tx, "scheduled_task_runs", "schedule")
		if err != nil || exists {
			return err
		}
		// Rebuild to the canonical layout without a permanent default or read
		// fallback. The early layout only retained the plan's current rule.
		_, err = tx.Exec(`ALTER TABLE scheduled_task_runs RENAME TO scheduled_task_runs_v23;
CREATE TABLE scheduled_task_runs (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES scheduled_tasks(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    prompt TEXT NOT NULL,
    definition_revision INTEGER NOT NULL,
    source TEXT NOT NULL,
    scheduled_for INTEGER NOT NULL,
    accepted_at INTEGER NOT NULL,
    client_message_id TEXT NOT NULL UNIQUE,
    handoff TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    skipped_through INTEGER NOT NULL DEFAULT 0,
    trigger_key TEXT NOT NULL,
    schedule TEXT NOT NULL,
    UNIQUE(task_id, trigger_key)
);
INSERT INTO scheduled_task_runs(rowid,id,task_id,session_id,name,prompt,definition_revision,source,scheduled_for,accepted_at,client_message_id,handoff,reason,skipped_through,trigger_key,schedule)
SELECT rowid,id,task_id,session_id,name,prompt,definition_revision,source,scheduled_for,accepted_at,client_message_id,handoff,reason,skipped_through,trigger_key,
    (SELECT schedule FROM scheduled_tasks WHERE id=scheduled_task_runs_v23.task_id)
FROM scheduled_task_runs_v23 ORDER BY rowid;
DROP TABLE scheduled_task_runs_v23;
CREATE INDEX scheduled_task_runs_task ON scheduled_task_runs(task_id, accepted_at);
CREATE INDEX scheduled_task_runs_pending ON scheduled_task_runs(handoff, accepted_at);`)
		return err
	},
	23: func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS scheduled_tasks (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    prompt TEXT NOT NULL,
    schedule TEXT NOT NULL,
    enabled INTEGER NOT NULL,
    deleted INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL,
    schedule_revision INTEGER NOT NULL,
    next_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    request_id TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    UNIQUE(session_id, request_id)
);
CREATE INDEX IF NOT EXISTS scheduled_tasks_due ON scheduled_tasks(enabled, deleted, next_at);
CREATE TABLE IF NOT EXISTS scheduled_task_runs (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES scheduled_tasks(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    prompt TEXT NOT NULL,
    definition_revision INTEGER NOT NULL,
    source TEXT NOT NULL,
    scheduled_for INTEGER NOT NULL,
    accepted_at INTEGER NOT NULL,
    client_message_id TEXT NOT NULL UNIQUE,
    handoff TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    skipped_through INTEGER NOT NULL DEFAULT 0,
    trigger_key TEXT NOT NULL,
  schedule TEXT NOT NULL,
    UNIQUE(task_id, trigger_key)
);
CREATE INDEX IF NOT EXISTS scheduled_task_runs_task ON scheduled_task_runs(task_id, accepted_at);
CREATE INDEX IF NOT EXISTS scheduled_task_runs_pending ON scheduled_task_runs(handoff, accepted_at);
`)
		return err
	},
	22: func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS session_dispatches (
    child_session_id TEXT PRIMARY KEY REFERENCES session_children(child_session_id) ON DELETE CASCADE,
    parent_turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    call_id TEXT NOT NULL,
    UNIQUE(parent_turn_id, call_id)
);
CREATE TABLE IF NOT EXISTS collaboration_stops (
    parent_turn_id TEXT PRIMARY KEY REFERENCES turns(id) ON DELETE CASCADE
);
`)
		return err
	},
	21: func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS session_children (
    child_session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE RESTRICT,
    CHECK (child_session_id <> parent_session_id)
);
CREATE INDEX IF NOT EXISTS session_children_parent ON session_children(parent_session_id);`)
		return err
	},
	2: func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE turn_file_changes (
				id TEXT PRIMARY KEY,
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
				root_path TEXT NOT NULL,
				path TEXT NOT NULL,
				original_path TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL,
				additions INTEGER NOT NULL DEFAULT 0,
				deletions INTEGER NOT NULL DEFAULT 0,
				binary INTEGER NOT NULL DEFAULT 0,
				too_large INTEGER NOT NULL DEFAULT 0,
				old_size INTEGER NOT NULL DEFAULT 0,
				new_size INTEGER NOT NULL DEFAULT 0,
				old_content TEXT NOT NULL DEFAULT '',
				new_content TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL
			);
			CREATE INDEX turn_file_changes_turn ON turn_file_changes(session_id, turn_id, path);
		`)
		return err
	},
	3: func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			ALTER TABLE canvas_items RENAME TO canvas_items_v2;
			ALTER TABLE canvas_closed_items RENAME TO canvas_closed_items_v2;
			DROP INDEX canvas_items_canvas_visible_updated;
			DROP INDEX canvas_closed_items_closed_at;

			CREATE TABLE canvas_saved_items (
				id TEXT PRIMARY KEY,
				source_session_id TEXT NOT NULL DEFAULT '',
				source_item_id TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL DEFAULT '',
				title TEXT NOT NULL DEFAULT '',
				item_json TEXT NOT NULL,
				window_json TEXT NOT NULL DEFAULT '',
				revision INTEGER NOT NULL DEFAULT 1,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL
			);

			INSERT INTO canvas_saved_items(
				id,source_session_id,source_item_id,kind,title,item_json,window_json,revision,created_at,updated_at
			)
			SELECT id,source_session_id,id,kind,title,item_json,window_json,1,created_at,updated_at
			FROM canvas_items_v2
			WHERE source_session_id='' OR NOT EXISTS(SELECT 1 FROM sessions WHERE sessions.id=canvas_items_v2.source_session_id);

			INSERT OR IGNORE INTO canvas_saved_items(
				id,source_session_id,source_item_id,kind,title,item_json,window_json,revision,created_at,updated_at
			)
			SELECT 'legacy_closed_' || id,actor_session_id,source_item_id,kind,title,item_json,window_json,1,created_at,updated_at
			FROM canvas_closed_items_v2
			WHERE actor_session_id='' OR NOT EXISTS(SELECT 1 FROM sessions WHERE sessions.id=canvas_closed_items_v2.actor_session_id);

			CREATE TABLE canvas_items (
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				id TEXT NOT NULL,
				canvas_id TEXT NOT NULL DEFAULT 'default',
				source_session_id TEXT NOT NULL DEFAULT '',
				created_by_session_id TEXT NOT NULL DEFAULT '',
				updated_by_session_id TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL DEFAULT '',
				title TEXT NOT NULL DEFAULT '',
				item_json TEXT NOT NULL,
				window_json TEXT NOT NULL DEFAULT '',
				source_saved_item_id TEXT NOT NULL DEFAULT '',
				base_saved_revision INTEGER NOT NULL DEFAULT 0,
				saved_dirty INTEGER NOT NULL DEFAULT 0,
				visible INTEGER NOT NULL DEFAULT 1,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY(session_id,id)
			);

			INSERT INTO canvas_items(
				session_id,id,canvas_id,source_session_id,created_by_session_id,updated_by_session_id,
				kind,title,item_json,window_json,visible,created_at,updated_at
			)
			SELECT source_session_id,id,canvas_id,source_session_id,created_by_session_id,updated_by_session_id,
				kind,title,item_json,window_json,visible,created_at,updated_at
			FROM canvas_items_v2
			WHERE source_session_id<>'' AND EXISTS(SELECT 1 FROM sessions WHERE sessions.id=canvas_items_v2.source_session_id);

			CREATE TABLE canvas_closed_items (
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				id TEXT NOT NULL,
				source_item_id TEXT NOT NULL,
				actor_session_id TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL DEFAULT '',
				title TEXT NOT NULL DEFAULT '',
				item_json TEXT NOT NULL,
				window_json TEXT NOT NULL DEFAULT '',
				closed_at INTEGER NOT NULL,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY(session_id,id),
				UNIQUE(session_id,source_item_id)
			);

			INSERT INTO canvas_closed_items(
				session_id,id,source_item_id,actor_session_id,kind,title,item_json,window_json,closed_at,created_at,updated_at
			)
			SELECT actor_session_id,id,source_item_id,actor_session_id,kind,title,item_json,window_json,closed_at,created_at,updated_at
			FROM canvas_closed_items_v2
			WHERE actor_session_id<>'' AND EXISTS(SELECT 1 FROM sessions WHERE sessions.id=canvas_closed_items_v2.actor_session_id);

			DROP TABLE canvas_items_v2;
			DROP TABLE canvas_closed_items_v2;

			CREATE INDEX canvas_items_canvas_visible_updated ON canvas_items(session_id,visible,updated_at DESC);
			CREATE UNIQUE INDEX canvas_items_session_saved ON canvas_items(session_id,source_saved_item_id) WHERE source_saved_item_id<>'';
			CREATE INDEX canvas_saved_items_updated_at ON canvas_saved_items(updated_at DESC);
			CREATE INDEX canvas_closed_items_closed_at ON canvas_closed_items(session_id,closed_at DESC);
		`)
		return err
	},
	4: func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS browser_history (
				id TEXT NOT NULL,
				url TEXT NOT NULL,
				title TEXT NOT NULL DEFAULT '',
				favicon_url TEXT NOT NULL DEFAULT '',
				visited_at INTEGER NOT NULL,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY(id),
				UNIQUE(url)
			);
			CREATE INDEX IF NOT EXISTS browser_history_visited_at
				ON browser_history(visited_at DESC);
		`)
		return err
	},
	5: func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS usage_calibrations (
				provider TEXT NOT NULL,
				model TEXT NOT NULL,
				sample_count INTEGER NOT NULL DEFAULT 0,
				input_ratio_ewma REAL NOT NULL DEFAULT 1,
				last_estimated_input_tokens INTEGER NOT NULL DEFAULT 0,
				last_actual_input_tokens INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY(provider,model)
			);
		`)
		return err
	},
	6: func(tx *sql.Tx) error {
		exists, err := tableColumnExists(tx, "turn_file_changes", "origin")
		if err != nil || exists {
			return err
		}
		_, err = tx.Exec(`
			ALTER TABLE turn_file_changes
				ADD COLUMN origin TEXT NOT NULL DEFAULT 'structured';
		`)
		return err
	},
	7: func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS project_app_bindings (
				id TEXT PRIMARY KEY,
				project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
				app_id TEXT NOT NULL,
				connection_id TEXT NOT NULL,
				resource_type TEXT NOT NULL,
				resource_id TEXT NOT NULL,
				resource_name TEXT NOT NULL,
				metadata TEXT NOT NULL DEFAULT '{}',
				is_primary INTEGER NOT NULL DEFAULT 0,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				UNIQUE(project_id, app_id, resource_type, resource_id)
			);
			CREATE UNIQUE INDEX IF NOT EXISTS project_app_bindings_primary
				ON project_app_bindings(project_id, app_id) WHERE is_primary = 1;
			CREATE INDEX IF NOT EXISTS project_app_bindings_connection
				ON project_app_bindings(connection_id);
		`)
		return err
	},
	8: func(tx *sql.Tx) error {
		_, err := tx.Exec(`DROP TABLE IF EXISTS project_app_bindings`)
		return err
	},
	9: func(tx *sql.Tx) error {
		return removeLoadedAppIDs(tx, "project-files", "source-control", "code-intelligence")
	},
	10: func(tx *sql.Tx) error {
		exists, err := tableColumnExists(tx, "sessions", "archived_at")
		if err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`CREATE INDEX IF NOT EXISTS sessions_archived_at ON sessions(archived_at)`)
		return err
	},
	11: func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS computer_app_grants (
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				app_id TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				PRIMARY KEY(session_id, app_id)
			)
		`)
		return err
	},
	12: func(tx *sql.Tx) error {
		columns := []struct{ name, definition string }{
			{"snapshot_version", "INTEGER NOT NULL DEFAULT 0"},
			{"old_digest", "TEXT NOT NULL DEFAULT ''"},
			{"new_digest", "TEXT NOT NULL DEFAULT ''"},
			{"old_mode", "INTEGER NOT NULL DEFAULT 0"},
			{"new_mode", "INTEGER NOT NULL DEFAULT 0"},
			{"old_type", "TEXT NOT NULL DEFAULT ''"},
			{"new_type", "TEXT NOT NULL DEFAULT ''"},
			{"old_binary", "INTEGER NOT NULL DEFAULT 0"},
			{"new_binary", "INTEGER NOT NULL DEFAULT 0"},
			{"old_data", "BLOB NOT NULL DEFAULT X''"},
			{"new_data", "BLOB NOT NULL DEFAULT X''"},
		}
		for _, column := range columns {
			if err := addTableColumnIfMissing(tx, "turn_file_changes", column.name, column.definition); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS turn_file_change_states (
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
				state TEXT NOT NULL DEFAULT 'applied',
				updated_at INTEGER NOT NULL,
				PRIMARY KEY(session_id, turn_id)
			);
			INSERT OR IGNORE INTO turn_file_change_states(session_id,turn_id,state,updated_at)
			SELECT session_id,turn_id,'applied',MAX(created_at)
			FROM turn_file_changes GROUP BY session_id,turn_id;
		`)
		return err
	},
	13: func(tx *sql.Tx) error {
		columns := []struct{ name, definition string }{
			{"last_provider", "TEXT NOT NULL DEFAULT ''"},
			{"last_model", "TEXT NOT NULL DEFAULT ''"},
			{"last_estimated_input_tokens", "INTEGER NOT NULL DEFAULT 0"},
		}
		for _, column := range columns {
			if err := addTableColumnIfMissing(tx, "session_usage", column.name, column.definition); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`DROP TABLE IF EXISTS usage_calibrations`)
		return err
	},
	17: func(tx *sql.Tx) error {
		// Unversioned current layouts also replay data migrations. The old table
		// is absent on those layouts; versioned legacy databases retain it.
		exists, err := tableColumnExists(tx, "canvas_closed_items", "session_id")
		if err != nil {
			return err
		}
		if exists {
			if _, err := tx.Exec(`
			INSERT INTO canvas_items(
				session_id,id,canvas_id,source_session_id,created_by_session_id,updated_by_session_id,
				kind,title,item_json,window_json,visible,created_at,updated_at
			)
			SELECT session_id,source_item_id,'default',session_id,actor_session_id,actor_session_id,
				kind,title,item_json,window_json,0,created_at,closed_at
			FROM canvas_closed_items WHERE 1
			ON CONFLICT(session_id,id) DO NOTHING;
			DROP TABLE canvas_closed_items;
		`); err != nil {
				return err
			}
		}

		// Current unversioned layouts already contain the relation; do not re-star
		// saved versions when replaying bootstrap data migrations.
		exists, err = tableColumnExists(tx, "library_favorites", "id")
		if err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(`CREATE TABLE library_favorites (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN ('canvas','web')),
    source_session_id TEXT NOT NULL DEFAULT '',
    saved_item_id TEXT REFERENCES canvas_saved_items(id) ON DELETE CASCADE,
    url TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    CHECK ((kind='canvas' AND saved_item_id IS NOT NULL AND url='')
        OR (kind='web' AND saved_item_id IS NULL AND url<>''))
);
CREATE UNIQUE INDEX library_favorites_canvas ON library_favorites(saved_item_id) WHERE kind='canvas';
CREATE UNIQUE INDEX library_favorites_web ON library_favorites(url) WHERE kind='web';

INSERT INTO library_favorites(id,kind,saved_item_id,created_at)
SELECT 'canvas:' || id,'canvas',id,created_at FROM canvas_saved_items;
`); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS library_recent_opens (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN ('file','canvas')),
    source_session_id TEXT NOT NULL,
    canvas_item_id TEXT,
    root_path TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '',
    opened_at INTEGER NOT NULL,
    FOREIGN KEY(source_session_id,canvas_item_id) REFERENCES canvas_items(session_id,id) ON DELETE CASCADE,
    CHECK ((kind='canvas' AND canvas_item_id IS NOT NULL AND root_path='' AND path='')
        OR (kind='file' AND canvas_item_id IS NULL AND root_path<>'' AND path<>''))
);
CREATE UNIQUE INDEX IF NOT EXISTS library_recent_canvas ON library_recent_opens(source_session_id,canvas_item_id) WHERE kind='canvas';
CREATE UNIQUE INDEX IF NOT EXISTS library_recent_file ON library_recent_opens(root_path,path) WHERE kind='file';
CREATE INDEX IF NOT EXISTS library_recent_opened ON library_recent_opens(opened_at DESC,id DESC);
`)
		return err
	},
	18: func(tx *sql.Tx) error {
		exists, err := tableColumnExists(tx, "queued_inputs", "sort_order")
		if err != nil || exists {
			return err
		}
		_, err = tx.Exec(`ALTER TABLE queued_inputs ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0;
WITH ranked AS (
 SELECT rowid AS rid, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY created_at,rowid) AS position FROM queued_inputs
)
UPDATE queued_inputs SET sort_order=(SELECT position FROM ranked WHERE rid=queued_inputs.rowid);
DROP INDEX queued_inputs_session_active;
CREATE INDEX queued_inputs_session_active ON queued_inputs(session_id,sort_order) WHERE status IN ('queued','editing','cancelled');`)
		return err
	},
	20: func(tx *sql.Tx) error {
		if err := addTableColumnIfMissing(tx, "turns", "retry_of_turn_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
		_, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS turns_one_retry ON turns(session_id,retry_of_turn_id) WHERE retry_of_turn_id <> '';`)
		return err
	},
	19: func(tx *sql.Tx) error {
		exists, err := tableColumnExists(tx, "projects", "last_activity_at")
		if err != nil || exists {
			return err
		}
		// Archived sessions still represent past activity; metadata edits do not.
		_, err = tx.Exec(`ALTER TABLE projects ADD COLUMN last_activity_at INTEGER NOT NULL DEFAULT 0;
UPDATE projects SET last_activity_at=MAX(created_at, COALESCE(
 (SELECT MAX(s.last_activity_at) FROM sessions s WHERE s.project_id=projects.id), created_at));`)
		return err
	},
}

func addTableColumnIfMissing(tx *sql.Tx, table, column, definition string) error {
	exists, err := tableColumnExists(tx, table, column)
	if err != nil || exists {
		return err
	}
	_, err = tx.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition))
	return err
}

func removeLoadedAppIDs(tx *sql.Tx, removedIDs ...string) error {
	removed := make(map[string]bool, len(removedIDs))
	for _, id := range removedIDs {
		if id = strings.TrimSpace(id); id != "" {
			removed[id] = true
		}
	}
	rows, err := tx.Query(`SELECT id,loaded_app_ids FROM sessions`)
	if err != nil {
		return err
	}
	type sessionPlugins struct {
		id  string
		ids []string
	}
	updates := make([]sessionPlugins, 0)
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			rows.Close()
			return err
		}
		filtered := make([]string, 0, len(ids))
		changed := false
		for _, appID := range ids {
			if removed[strings.TrimSpace(appID)] {
				changed = true
				continue
			}
			filtered = append(filtered, appID)
		}
		if changed {
			updates = append(updates, sessionPlugins{id: id, ids: store.NormalizePluginIDs(filtered)})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, update := range updates {
		raw, err := json.Marshal(update.ids)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE sessions SET loaded_app_ids=? WHERE id=?`, string(raw), update.id); err != nil {
			return err
		}
	}
	return nil
}

func tableColumnExists(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func prepareSchemaWithHome(db *sql.DB, path, sourceHome string) error {
	version, err := schemaVersion(db)
	if err != nil {
		return err
	}
	if version > currentSchemaVersion {
		return fmt.Errorf("%w: found v%d, support ends at v%d", ErrSchemaTooNew, version, currentSchemaVersion)
	}
	if version == 0 {
		empty, err := schemaIsEmpty(db)
		if err != nil {
			return err
		}
		if empty {
			if err := createCurrentSchema(db); err != nil {
				return err
			}
			version = currentSchemaVersion
		} else {
			if err := validateCurrentSchema(db); err == nil {
				if err := setSchemaVersion(db, currentSchemaVersion); err != nil {
					return err
				}
				version = currentSchemaVersion
			} else if err := validateUnifiedSessionSchema(db, schemaV76Contract); err == nil {
				if err := setSchemaVersion(db, 76); err != nil {
					return err
				}
				version = 76
			} else if err := validateUnifiedSessionSchema(db, schemaV75Contract); err == nil {
				if err := setSchemaVersion(db, 75); err != nil {
					return err
				}
				version = 75
			} else if err := validateUnifiedSessionSchema(db, schemaV74Contract); err == nil {
				if err := setSchemaVersion(db, 74); err != nil {
					return err
				}
				version = 74
			} else if err := validateUnifiedSessionSchema(db, schemaV72Contract); err == nil {
				if err := setSchemaVersion(db, 72); err != nil {
					return err
				}
				version = 72
			} else if err := validateUnifiedSessionSchema(db, schemaV70Contract); err == nil {
				if err := setSchemaVersion(db, 70); err != nil {
					return err
				}
				version = 70
			} else if err := validateUnifiedSessionSchema(db, schemaV69Contract); err == nil {
				if err := setSchemaVersion(db, 69); err != nil {
					return err
				}
				version = 69
			} else if err := validateUnifiedSessionSchema(db, schemaV68Contract); err == nil {
				if err := setSchemaVersion(db, 68); err != nil {
					return err
				}
				version = 68
			} else if err := validateSchemaWithRetiredColumns(db, schemaV63Contract); err == nil {
				if err := setSchemaVersion(db, 63); err != nil {
					return err
				}
				version = 63
			} else if err := validateSchema(db, schemaV24Contract); err == nil {
				// Unversioned layouts still need the data-only v9 cleanup.
				if err := setSchemaVersion(db, currentSchemaLayoutVersion); err != nil {
					return err
				}
				version = currentSchemaLayoutVersion
			} else if err := validateSchema(db, schemaV5Contract); err == nil {
				if err := setSchemaVersion(db, 5); err != nil {
					return err
				}
				version = 5
			} else if err := validateSchema(db, schemaV4Contract); err == nil {
				if err := setSchemaVersion(db, 4); err != nil {
					return err
				}
				version = 4
			} else if err := validateSchema(db, schemaV3Contract); err == nil {
				if err := setSchemaVersion(db, 3); err != nil {
					return err
				}
				version = 3
			} else if err := validateSchema(db, schemaV2Contract); err == nil {
				if err := setSchemaVersion(db, 2); err != nil {
					return err
				}
				version = 2
			} else {
				if err := validateSchema(db, schemaV1Contract); err != nil {
					return fmt.Errorf("%w: unversioned database does not match the signed 0.1.1 baseline: %v", ErrUnsupportedSchema, err)
				}
				if err := setSchemaVersion(db, baselineSchemaVersion); err != nil {
					return err
				}
				version = baselineSchemaVersion
			}
		}
	}
	if !supportedSchemaVersion(version) {
		return fmt.Errorf("%w: no supported migration from v%d", ErrUnsupportedSchema, version)
	}
	migrated := version < currentSchemaVersion
	migrationBackupPath := ""
	if migrated {
		migrationBackupPath, err = backupDatabaseBeforeMigration(db, path, version)
		if err != nil {
			return err
		}
		for _, next := range slices.Sorted(maps.Keys(schemaMigrations)) {
			if next <= version {
				continue
			}
			migration := schemaMigrations[next]
			if next == 25 {
				migration = func(tx *sql.Tx) error { return migrateFinalCanvases(tx, sourceHome) }
			}
			if next == 30 {
				migration = func(tx *sql.Tx) error { return migrateStudioAndPlugins(tx, sourceHome) }
			}
			if err := runSchemaMigration(db, next, migration); err != nil {
				return err
			}
		}
	}
	if err := validateCurrentSchema(db); err != nil {
		return fmt.Errorf("%w: schema v%d failed validation: %v", ErrUnsupportedSchema, currentSchemaVersion, err)
	}
	if migrated {
		// Cleanup is best effort and only follows a successful schema migration.
		_ = cleanupMigrationBackups(path, migrationBackupPath)
	}
	return nil
}

func schemaVersion(db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("sqlite: read schema version: %w", err)
	}
	return version, nil
}

func schemaIsEmpty(db *sql.DB) (bool, error) {
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&count); err != nil {
		return false, fmt.Errorf("sqlite: inspect schema: %w", err)
	}
	return count == 0, nil
}

func createCurrentSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("sqlite: begin schema creation: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(store.SchemaSQL); err != nil {
		return fmt.Errorf("sqlite: create schema: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
		return fmt.Errorf("sqlite: set schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit schema creation: %w", err)
	}
	return nil
}

func setSchemaVersion(db *sql.DB, version int) error {
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return fmt.Errorf("sqlite: set schema version: %w", err)
	}
	return nil
}

func supportedSchemaVersion(version int) bool {
	return version == baselineSchemaVersion || schemaMigrations[version] != nil ||
		(version >= 33 && version < 47) || version == 66 || version == 76 || version == 77
}

func runSchemaMigration(db *sql.DB, version int, migration schemaMigration) (err error) {
	// Rebuilding the parent table must not cascade-delete dependent content.
	// Startup has exclusive access and this pool has a single connection.
	if version == 47 {
		if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
			return err
		}
		defer func() {
			if _, restoreErr := db.Exec(`PRAGMA foreign_keys=ON`); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("sqlite: restore foreign keys: %w", restoreErr))
			}
		}()
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("sqlite: begin migration to v%d: %w", version, err)
	}
	defer tx.Rollback()
	if err := migration(tx); err != nil {
		return fmt.Errorf("sqlite: migrate to v%d: %w", version, err)
	}
	if version == 47 {
		rows, err := tx.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			return err
		}
		invalid := rows.Next()
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if invalid {
			return fmt.Errorf("sqlite: foreign key violation in migration v%d", version)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return fmt.Errorf("sqlite: record migration v%d: %w", version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit migration v%d: %w", version, err)
	}
	return nil
}

func backupDatabaseBeforeMigration(db *sql.DB, path string, version int) (string, error) {
	if path == ":memory:" {
		return "", nil
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return "", fmt.Errorf("sqlite: checkpoint before migration: %w", err)
	}
	source, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("sqlite: open migration backup source: %w", err)
	}
	defer source.Close()
	backupPath := fmt.Sprintf("%s.backup-v%d-%s", path, version, time.Now().UTC().Format("20060102T150405.000000000Z"))
	target, err := os.OpenFile(backupPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("sqlite: create migration backup: %w", err)
	}
	ok := false
	defer func() {
		_ = target.Close()
		if !ok {
			_ = os.Remove(backupPath)
		}
	}()
	if _, err := io.Copy(target, source); err != nil {
		return "", fmt.Errorf("sqlite: write migration backup: %w", err)
	}
	if err := target.Sync(); err != nil {
		return "", fmt.Errorf("sqlite: sync migration backup: %w", err)
	}
	if err := target.Close(); err != nil {
		return "", fmt.Errorf("sqlite: close migration backup: %w", err)
	}
	ok = true
	return backupPath, nil
}

func cleanupMigrationBackups(path, keepPath string) error {
	if path == ":memory:" {
		return nil
	}
	if keepPath == "" {
		return errors.New("sqlite: migration backup cleanup requires a backup to keep")
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("sqlite: list migration backups: %w", err)
	}
	keepName := filepath.Base(keepPath)
	backups := make([]string, 0)
	latestByVersion := make(map[string]string)
	keepFound := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		_, ok := migrationBackupTimestamp(base, entry.Name())
		if ok {
			backups = append(backups, entry.Name())
			keepFound = keepFound || entry.Name() == keepName
			version, _, _ := strings.Cut(strings.TrimPrefix(entry.Name(), base+".backup-v"), "-")
			if entry.Name() > latestByVersion[version] {
				latestByVersion[version] = entry.Name()
			}
		}
	}
	if !keepFound {
		return fmt.Errorf("sqlite: migration backup to keep not found: %s", keepName)
	}
	if len(backups) <= 1 {
		return nil
	}
	var cleanupErr error
	// An interrupted upgrade can leave an intermediate schema. Its retry backup
	// cannot replace the original published-version rollback point. Keep the
	// newest backup of each source schema, plus this attempt's explicit backup.
	keep := map[string]bool{keepName: true}
	for _, name := range latestByVersion {
		keep[name] = true
	}
	for _, candidate := range backups {
		if keep[candidate] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, candidate)); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("sqlite: remove migration backup %s: %w", candidate, err))
		}
	}
	return cleanupErr
}

func migrationBackupTimestamp(databaseName, candidate string) (time.Time, bool) {
	const timestampFormat = "20060102T150405.000000000Z"
	prefix := databaseName + ".backup-v"
	if !strings.HasPrefix(candidate, prefix) {
		return time.Time{}, false
	}
	versionAndTimestamp := strings.TrimPrefix(candidate, prefix)
	version, timestamp, ok := strings.Cut(versionAndTimestamp, "-")
	if !ok || version == "" || timestamp == "" {
		return time.Time{}, false
	}
	for i := range version {
		if version[i] < '0' || version[i] > '9' {
			return time.Time{}, false
		}
	}
	parsed, err := time.Parse(timestampFormat, timestamp)
	return parsed, err == nil
}

type schemaContract struct {
	tables          map[string][]string
	indexes         []string
	forbiddenTables []string
}

var schemaV1Contract = schemaContract{
	tables: map[string][]string{
		"sessions":             {"id", "title", "provider", "model", "reasoning_effort", "reasoning_model_key", "active_mode", "mode_lease", "project_id", "loaded_app_ids", "pinned", "pinned_order", "created_at", "updated_at", "last_activity_at"},
		"projects":             {"id", "name", "root_dirs", "approval_mode", "created_at", "updated_at"},
		"turns":                {"id", "session_id", "client_message_id", "status", "provider", "model", "mode", "model_config", "error", "created_at", "updated_at"},
		"queued_inputs":        {"session_id", "client_message_id", "text", "parts", "status", "provider", "model", "mode", "model_config", "turn_id", "created_at", "updated_at"},
		"usage":                {"hour_start_at", "model", "request_count", "input_uncached_tokens", "input_cached_tokens", "cache_creation_tokens", "output_content_tokens", "output_reasoning_tokens", "updated_at"},
		"session_usage":        {"session_id", "request_count", "last_input_uncached_tokens", "last_input_cached_tokens", "last_cache_creation_tokens", "last_output_content_tokens", "last_output_reasoning_tokens", "cumulative_input_uncached_tokens", "cumulative_input_cached_tokens", "cumulative_cache_creation_tokens", "cumulative_output_content_tokens", "cumulative_output_reasoning_tokens", "updated_at"},
		"canvas_items":         {"id", "canvas_id", "source_session_id", "created_by_session_id", "updated_by_session_id", "kind", "title", "item_json", "window_json", "visible", "created_at", "updated_at"},
		"canvas_closed_items":  {"id", "source_item_id", "actor_session_id", "kind", "title", "item_json", "window_json", "closed_at", "created_at", "updated_at"},
		"session_browser_tabs": {"session_id", "tab_id", "url", "title", "favicon_url", "mode", "created_at", "updated_at"},
		"messages":             {"id", "session_id", "turn_id", "role", "kind", "text", "search_tokens", "parts", "turn_index", "metadata", "client_message_id", "interrupted", "created_at"},
		"events":               {"session_id", "seq", "kind", "turn_id", "payload", "created_at"},
	},
	indexes: []string{
		"turns_one_running",
		"queued_inputs_session_active",
		"canvas_items_canvas_visible_updated",
		"canvas_closed_items_closed_at",
		"session_browser_tabs_updated_at",
		"messages_session_created",
		"messages_turn_index",
	},
}

var schemaV2Contract = extendSchemaContract(schemaV1Contract, map[string][]string{
	"turn_file_changes": {"id", "session_id", "turn_id", "root_path", "path", "original_path", "kind", "additions", "deletions", "binary", "too_large", "old_size", "new_size", "old_content", "new_content", "created_at"},
}, "turn_file_changes_turn")

var schemaV3Contract = func() schemaContract {
	out := extendSchemaContract(schemaV2Contract, map[string][]string{
		"canvas_saved_items": {"id", "source_session_id", "source_item_id", "kind", "title", "item_json", "window_json", "revision", "created_at", "updated_at"},
	}, "canvas_items_session_saved", "canvas_saved_items_updated_at")
	out.tables["canvas_items"] = append(out.tables["canvas_items"], "session_id", "source_saved_item_id", "base_saved_revision", "saved_dirty")
	out.tables["canvas_closed_items"] = append(out.tables["canvas_closed_items"], "session_id")
	return out
}()

var schemaV4Contract = extendSchemaContract(schemaV3Contract, map[string][]string{
	"browser_history": {"id", "url", "title", "favicon_url", "visited_at", "created_at", "updated_at"},
}, "browser_history_visited_at")

var schemaV5Contract = extendSchemaContract(schemaV4Contract, map[string][]string{
	"usage_calibrations": {"provider", "model", "sample_count", "input_ratio_ewma", "last_estimated_input_tokens", "last_actual_input_tokens", "updated_at"},
})

// The shipped v24 layout is also recognized when an existing database has a
// missing user_version. Other older layouts are not inferred here.
var schemaV24Contract = schemaContract{tables: map[string][]string{
	"canvas_items":        {"session_id", "id", "item_json", "source_saved_item_id", "saved_dirty"},
	"canvas_saved_items":  {"id", "item_json", "window_json"},
	"scheduled_task_runs": {"id", "task_id", "schedule"},
	"session_dispatches":  {"child_session_id", "parent_turn_id"},
	"library_favorites":   {"id", "kind", "saved_item_id"},
}}

var schemaV63Contract = func() schemaContract {
	out := extendSchemaContract(schemaV5Contract, map[string][]string{
		"assistants":                 {"id", "name", "user_name", "appearance", "revision", "created_at", "updated_at"},
		"assistant_memories":         {"id", "assistant_id", "content", "scope", "source", "created_at", "updated_at", "project_id", "revision", "source_session_id", "source_turn_id"},
		"assistant_memory_terms":     {"memory_id", "term"},
		"assistant_sessions":         {"assistant_id", "session_id"},
		"project_requests":           {"request_key", "request_hash", "project_id"},
		"remote_identity":            {"singleton", "desktop_id"},
		"remote_pairings":            {"id", "mode", "origin", "code_hash", "expires_at"},
		"remote_devices":             {"id", "name", "mode", "origin", "credential_hash", "created_at", "expires_at"},
		"session_children":           {"child_session_id", "parent_session_id"},
		"session_plugin_connections": {"session_id", "plugin_id", "connection_id", "identity"},
		"session_dispatches":         {"child_session_id", "parent_turn_id", "call_id"},
		"collaboration_stops":        {"parent_turn_id"},
		"studio_items":               {"id", "kind", "name", "icon", "icon_color", "source_session_id", "revision", "head_revision", "active_revision", "bindings", "binding_version", "deleted", "created_at", "updated_at", "archived_at"},
		"studio_item_revisions":      {"item_id", "hash", "parent_revision", "client_request_id", "created_at", "build_receipt", "content", "content_hash", "author_kind", "author_session_id", "author_turn_id", "content_format"},
		"studio_item_content":        {"item_id", "body", "content_hash", "content_format"},
		"studio_sheet_ids":           {"item_id", "entity_kind", "entity_id"},
		"widget_links":               {"id", "item_id", "left_entity", "right_entity", "created_at"},
		"widget_actions":             {"id", "item_id", "client_request_id", "request_hash", "state", "spec", "result", "created_at"},
		"studio_item_saves":          {"item_id", "client_request_id", "hash", "request_hash"},
		"scheduled_tasks":            {"id", "session_id", "name", "prompt", "schedule", "enabled", "deleted", "revision", "schedule_revision", "next_at", "created_at", "updated_at", "request_id", "request_hash"},
		"scheduled_task_runs":        {"id", "task_id", "session_id", "name", "prompt", "definition_revision", "source", "scheduled_for", "accepted_at", "client_message_id", "handoff", "reason", "skipped_through", "trigger_key", "schedule"},
		"computer_app_grants":        {"session_id", "app_id", "created_at"},
		"session_directory_grants":   {"session_id", "root_dirs"},
		"library_favorites":          {"id", "kind", "source_session_id", "saved_item_id", "url", "title", "created_at"},
		"library_recent_opens":       {"id", "kind", "source_session_id", "studio_mount_id", "root_path", "path", "opened_at"},
	})
	delete(out.tables, "canvas_items")
	delete(out.tables, "canvas_saved_items")
	out.tables["studio_mounts"] = []string{"session_id", "id", "item_id", "visible", "created_at"}
	out.indexes = slices.DeleteFunc(out.indexes, func(v string) bool { return strings.HasPrefix(v, "canvas_") })
	delete(out.tables, "usage_calibrations")
	delete(out.tables, "canvas_closed_items")
	for i, index := range out.indexes {
		if index == "canvas_closed_items_closed_at" {
			out.indexes = append(out.indexes[:i], out.indexes[i+1:]...)
			break
		}
	}
	out.tables["session_usage"] = append(out.tables["session_usage"], "last_provider", "last_model", "last_estimated_input_tokens")
	out.tables["turn_file_changes"] = append(out.tables["turn_file_changes"], "origin")
	out.tables["sessions"] = append(slices.DeleteFunc(out.tables["sessions"], func(v string) bool { return v == "loaded_app_ids" }), "archived_at", "loaded_plugin_ids")
	out.tables["projects"] = append(out.tables["projects"], "last_activity_at")
	out.tables["queued_inputs"] = append(out.tables["queued_inputs"], "sort_order")
	out.indexes = append(out.indexes, "sessions_archived_at", "library_favorites_studio", "library_favorites_web")
	out.tables["studio_items"] = append(out.tables["studio_items"], "origin")
	out.tables["widget_page_pins"] = []string{"item_id", "scope", "revision_hash"}
	out.tables["widget_pages"] = []string{"id", "item_id", "scope", "revision_hash", "target_id", "version", "data", "interaction"}
	out.tables["studio_document_edits"] = []string{"id", "item_id", "state", "updated_at", "payload"}
	out.tables["studio_document_edit_requests"] = []string{"item_id", "client_request_id", "request_hash", "result"}
	out.indexes = append(out.indexes, "studio_items_archived_at", "studio_items_package")
	out.indexes = append(out.indexes, "studio_document_edits_item")
	out.tables["turns"] = append(out.tables["turns"], "topic_title", "prompt_preview", "answer_preview")
	out.indexes = append(out.indexes, "turns_session_created")
	out.indexes = append(out.indexes, "library_recent_studio", "library_recent_file", "library_recent_opened")
	out.indexes = append(out.indexes, "session_children_parent")
	out.indexes = append(out.indexes, "scheduled_tasks_due", "scheduled_task_runs_task", "scheduled_task_runs_pending")
	out.forbiddenTables = []string{"studio_table_ids", "project_app_bindings", "usage_calibrations", "canvas_closed_items", "canvas_items", "canvas_saved_items", "workbenches",
		"canvas_resources", "canvas_revisions", "canvas_saves", "canvas_actions", "canvas_links", "canvas_mounts"}
	return out
}()

var schemaV68Contract = func() schemaContract {
	out := extendSchemaContract(schemaV63Contract, map[string][]string{
		"local_agent_sessions":    {"session_id", "state"},
		"external_agent_bindings": {"id", "session_id", "runtime_id", "agent_name", "agent_title", "agent_icon", "invite_hash", "expires_at", "credential_hash"},
	}, "external_agent_session")
	out.forbiddenTables = schemaV63Contract.forbiddenTables
	return out
}()

var schemaV69Contract = func() schemaContract {
	out := extendSchemaContract(schemaV68Contract, nil)
	out.forbiddenTables = schemaV68Contract.forbiddenTables
	out.tables["sessions"] = append(out.tables["sessions"], "approval_mode")
	return out
}()

var schemaV70Contract = func() schemaContract {
	out := extendSchemaContract(schemaV69Contract, map[string][]string{"local_agent_sessions": {"session_id", "provider", "account_id", "state"}})
	out.forbiddenTables = schemaV69Contract.forbiddenTables
	return out
}()

var schemaV72Contract = func() schemaContract {
	out := extendSchemaContract(schemaV70Contract, map[string][]string{"agy_conversations": {"agent_session_id", "session_id", "cleanup_after"}}, "idx_agy_conversations_owner")
	out.tables["sessions"] = append(out.tables["sessions"], "pending_title_turn_id")
	out.forbiddenTables = schemaV70Contract.forbiddenTables
	return out
}()

var schemaV74Contract = func() schemaContract {
	out := extendSchemaContract(schemaV72Contract, map[string][]string{
		"turn_usage": {"turn_id", "input_uncached_tokens", "input_cached_tokens", "cache_creation_tokens", "output_content_tokens", "output_reasoning_tokens"},
	})
	out.tables["session_usage"] = append(out.tables["session_usage"], "context_usage_invalidated")
	out.forbiddenTables = schemaV72Contract.forbiddenTables
	return out
}()

var schemaV75Contract = func() schemaContract {
	out := extendSchemaContract(schemaV74Contract, map[string][]string{
		"assistant_task_dispatches": {"id", "task_id", "source_turn_id", "call_id", "client_message_id", "created_at", "collect_result"},
	})
	out.forbiddenTables = schemaV74Contract.forbiddenTables
	return out
}()

var schemaV76Contract = func() schemaContract {
	out := extendSchemaContract(schemaV75Contract, nil)
	out.tables["sessions"] = append(out.tables["sessions"], "execution_model")
	out.forbiddenTables = schemaV75Contract.forbiddenTables
	return out
}()

var currentSchemaContract = func() schemaContract {
	out := extendSchemaContract(schemaV76Contract, map[string][]string{
		"turn_role_usage": {"turn_id", "role", "provider", "model", "input_uncached_tokens", "input_cached_tokens", "cache_creation_tokens", "output_content_tokens", "output_reasoning_tokens"},
	})
	out.tables["sessions"] = append(out.tables["sessions"], "approval_model", "codex_account_id")
	out.forbiddenTables = schemaV76Contract.forbiddenTables
	return out
}()

func extendSchemaContract(base schemaContract, tables map[string][]string, indexes ...string) schemaContract {
	out := schemaContract{tables: make(map[string][]string, len(base.tables)+len(tables))}
	for name, columns := range base.tables {
		out.tables[name] = append([]string(nil), columns...)
	}
	for name, columns := range tables {
		out.tables[name] = append([]string(nil), columns...)
	}
	out.indexes = append(append([]string(nil), base.indexes...), indexes...)
	return out
}

type schemaReader interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

func validateCurrentSchema(db schemaReader) error {
	return validateUnifiedSessionSchema(db, currentSchemaContract)
}

func validateUnifiedSessionSchema(db schemaReader, contract schemaContract) error {
	columns, err := tableColumns(db, "sessions")
	if err != nil {
		return err
	}
	if _, exists := columns["kind"]; exists {
		return fmt.Errorf("retired column sessions.kind remains")
	}
	return validateSchemaWithRetiredColumns(db, contract)
}

func validateSchemaWithRetiredColumns(db schemaReader, contract schemaContract) error {
	if err := validateSchema(db, contract); err != nil {
		return err
	}
	for table, retired := range map[string][]string{
		"remote_pairings":       {"status", "poll_hash", "device_name"},
		"studio_items":          {"grants"},
		"studio_item_revisions": {"workbench_id", "content_json"},
		"studio_item_saves":     {"workbench_id"},
		"widget_actions":        {"workbench_id"},
		"widget_links":          {"workbench_id"},
		"studio_mounts":         {"window_json"},
	} {
		columns, err := tableColumns(db, table)
		if err != nil {
			return err
		}
		for _, column := range retired {
			if _, ok := columns[column]; ok {
				return fmt.Errorf("retired column %s.%s remains", table, column)
			}
		}
	}
	return nil
}

func validateSchema(db schemaReader, contract schemaContract) error {
	for table, required := range contract.tables {
		columns, err := tableColumns(db, table)
		if err != nil {
			return err
		}
		for _, column := range required {
			if _, ok := columns[column]; !ok {
				return fmt.Errorf("table %s is missing column %s", table, column)
			}
		}
	}
	for _, index := range contract.indexes {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil {
			return fmt.Errorf("inspect index %s: %w", index, err)
		}
		if count == 0 {
			return fmt.Errorf("missing index %s", index)
		}
	}
	for _, table := range contract.forbiddenTables {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			return fmt.Errorf("inspect removed table %s: %w", table, err)
		}
		if count != 0 {
			return fmt.Errorf("removed table %s still exists", table)
		}
	}
	return nil
}

func tableColumns(db schemaReader, table string) (map[string]struct{}, error) {
	quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
	rows, err := db.Query(`PRAGMA table_info(` + quoted + `)`)
	if err != nil {
		return nil, fmt.Errorf("inspect table %s: %w", table, err)
	}
	defer rows.Close()
	columns := make(map[string]struct{})
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, err
		}
		columns[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("missing table %s", table)
	}
	return columns, nil
}
