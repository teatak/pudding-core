package sqlitestore

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/store"
)

// The fixture is the exact schema.sql from the published v0.2.11 tag.
func openWorkspaceV13Database(t *testing.T) (*sql.DB, string) {
	t.Helper()
	schema, err := os.ReadFile("testdata/schema-v13.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(schema)); got != "19ae784ea197314f139a5836cd172a6d3c2ca2e3c0f717d69eccf595d25fb99f" {
		t.Fatal("published v13 fixture changed")
	}
	path := filepath.Join(t.TempDir(), "pudding.db")
	db := openMigrationTestDB(t, path)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
INSERT INTO projects(id,name,created_at,updated_at) VALUES('p','Keep project',1,2);
INSERT INTO sessions(id,title,provider,model,project_id,created_at,updated_at,last_activity_at) VALUES('s','Keep session','mock','mock','p',1,2,3);
INSERT INTO turns(id,session_id,client_message_id,status,created_at,updated_at) VALUES('t','s','cm','completed',1,2);
INSERT INTO messages(id,session_id,turn_id,role,text,created_at) VALUES('m','s','t','assistant','Keep message',2);
INSERT INTO computer_app_grants VALUES('s','com.apple.calculator',3);
INSERT INTO browser_history VALUES('h','https://example.com/','Keep history','',3,1,3);
INSERT INTO session_browser_tabs VALUES('s','b','https://example.com/','Keep tab','','',1,3);
INSERT INTO canvas_saved_items(id,source_session_id,source_item_id,kind,title,item_json,revision,created_at,updated_at) VALUES('saved','s','current','markdown','Saved version','{"content":"saved"}',3,1,2);
INSERT INTO canvas_items(session_id,id,kind,title,item_json,source_saved_item_id,base_saved_revision,saved_dirty,created_at,updated_at) VALUES('s','current','markdown','Working version','{"content":"working"}','saved',3,1,1,4);
INSERT INTO canvas_closed_items(session_id,id,source_item_id,actor_session_id,kind,title,item_json,closed_at,created_at,updated_at) VALUES('s','closed','closed-item','s','markdown','Closed version','{"content":"closed"}',5,1,4);
PRAGMA user_version=13;
`); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func assertWorkspaceMigrationValue(t *testing.T, db *sql.DB, query, want string) {
	t.Helper()
	var got string
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got != want {
		t.Fatalf("%s: got %q, want %q", query, got, want)
	}
}

func TestWorkspaceMigrationFromPublishedV13(t *testing.T) {
	db, path := openWorkspaceV13Database(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, check := range [][2]string{
			{"PRAGMA user_version", fmt.Sprint(currentSchemaVersion)},
			{"SELECT name FROM projects WHERE id='p'", "Keep project"},
			{"SELECT title FROM sessions WHERE id='s'", "Keep session"},
			{"SELECT status FROM turns WHERE id='t'", "completed"},
			{"SELECT text FROM messages WHERE id='m'", "Keep message"},
			{"SELECT app_id FROM computer_app_grants WHERE session_id='s'", "com.apple.calculator"},
			{"SELECT title FROM browser_history WHERE id='h'", "Keep history"},
			{"SELECT title FROM session_browser_tabs WHERE tab_id='b'", "Keep tab"},
			{"SELECT COUNT(*) FROM library_favorites WHERE saved_item_id='saved'", "1"},
			{"SELECT COUNT(*) FROM sqlite_master WHERE name='canvas_closed_items'", "0"},
			{"SELECT COUNT(*) FROM library_recent_opens", "0"},
			{"SELECT COUNT(*) FROM pragma_table_info('library_favorites') WHERE name IN ('root_path','path')", "0"},
			{"PRAGMA integrity_check", "ok"},
			{"SELECT COUNT(*) FROM pragma_foreign_key_check", "0"},
		} {
			assertWorkspaceMigrationValue(t, st.db, check[0], check[1])
		}
		assertConvertedCanvasesContain(t, path, "working", "saved", "closed")
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
	backups := migrationBackupFiles(t, path)
	if len(backups) != 1 || !strings.Contains(backups[0], ".backup-v13-") {
		t.Fatalf("expected one pre-v17 backup: %v", backups)
	}
	backup := openMigrationTestDB(t, backups[0])
	defer backup.Close()
	assertWorkspaceMigrationValue(t, backup, "PRAGMA user_version", "13")
	assertWorkspaceMigrationValue(t, backup, "SELECT item_json FROM canvas_closed_items WHERE id='closed'", `{"content":"closed"}`)
}

func TestWorkspaceMigrationFailureRollsBackWholeUpgrade(t *testing.T) {
	db, path := openWorkspaceV13Database(t)
	// Fail late, after closed-content retention and favorite creation have run.
	if _, err := db.Exec(`CREATE TABLE library_recent_opens (invalid_column TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if st != nil {
		st.Close()
	}
	if err == nil {
		t.Fatal("expected a migration failure")
	}
	db = openMigrationTestDB(t, path)
	defer db.Close()
	assertWorkspaceMigrationValue(t, db, "PRAGMA user_version", "13")
	assertWorkspaceMigrationValue(t, db, "SELECT item_json FROM canvas_closed_items WHERE id='closed'", `{"content":"closed"}`)
	assertWorkspaceMigrationValue(t, db, "SELECT COUNT(*) FROM canvas_items WHERE id='closed-item'", "0")
	assertWorkspaceMigrationValue(t, db, "SELECT COUNT(*) FROM sqlite_master WHERE name='library_favorites'", "0")
	if _, err := db.Exec(`DROP TABLE library_recent_opens`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	assertWorkspaceMigrationValue(t, st.db, "PRAGMA user_version", fmt.Sprint(currentSchemaVersion))
	assertWorkspaceMigrationValue(t, st.db, "SELECT COUNT(*) FROM studio_mounts WHERE id='closed-item'", "1")
}

func TestWorkspaceMigrationRejectsUnregisteredVersionsWithoutChanges(t *testing.T) {
	for _, version := range []int{14, 15, 16, 27, 28, 29} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			db, path := openWorkspaceV13Database(t)
			if err := setSchemaVersion(db, version); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			st, err := Open(path)
			if st != nil {
				st.Close()
			}
			if !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Open error = %v, want ErrUnsupportedSchema", err)
			}
			db = openMigrationTestDB(t, path)
			defer db.Close()
			assertWorkspaceMigrationValue(t, db, "PRAGMA user_version", fmt.Sprint(version))
			assertWorkspaceMigrationValue(t, db, "SELECT item_json FROM canvas_closed_items WHERE id='closed'", `{"content":"closed"}`)
			if backups := migrationBackupFiles(t, path); len(backups) != 0 {
				t.Fatalf("unsupported database was migrated: %v", backups)
			}
		})
	}
}

func TestMigrateSessionWorkspaces(t *testing.T) {
	st, db := openTestStore(t)
	dir := filepath.Dir(db)
	ctx := t.Context()
	const id = "sess_live"
	const archived = "sess_archived"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(home.Prepare(dir))
	for _, sid := range []string{id, archived, "sess_agent"} {
		createTestSession(t, st, sid)
	}
	_, err := st.ArchiveSession(ctx, archived)
	must(err)
	agent := filepath.Join(dir, "local-agents", "workspaces")
	code := filepath.Join(dir, "temp", ".code")
	old := filepath.Join(agent, id)
	write := func(path, content string) {
		t.Helper()
		must(os.MkdirAll(filepath.Dir(path), 0700))
		must(os.WriteFile(path, []byte(content), 0600))
	}
	check := func(path, want string) {
		t.Helper()
		b, e := os.ReadFile(path)
		if e != nil || string(b) != want {
			t.Fatalf("%s=%q, %v", path, b, e)
		}
	}
	const grant = `{"permissions":{"allow":["Bash(which qodercli)"]}}`
	write(filepath.Join(old, ".qoder", "settings.local.json"), grant)
	write(filepath.Join(old, "notes.md"), "agent")
	write(filepath.Join(old, "Recovered Code"), "keep")
	write(filepath.Join(code, id, "notes.md"), "code")
	write(filepath.Join(code, id, ".qoder", "settings.local.json"), "separate")
	write(filepath.Join(agent, archived, ".hidden"), "archived")
	write(filepath.Join(code, archived, "answer.js"), "42")
	write(filepath.Join(agent, "sess_agent", "img.png"), "image")
	write(filepath.Join(agent, "sess_deleted", "img.png"), "orphan")
	empty := filepath.Join(code, "sess_deleted")
	must(os.MkdirAll(empty, 0700))
	must(st.PutLocalAgentState(ctx, &store.LocalAgentState{SessionID: id, Provider: "local_agent:codex", AccountID: "a", CWD: old, AgentSessionID: "thread", GuideDigests: map[string]string{"keep": "v1"}}))
	project := t.TempDir()
	write(filepath.Join(old, "docs", "agent.md"), "agent note")
	write(filepath.Join(code, id, "docs", "code.md"), "code note")
	agentDocs, err := filepath.EvalSymlinks(filepath.Join(old, "docs"))
	must(err)
	codeDocs, err := filepath.EvalSymlinks(filepath.Join(code, id, "docs"))
	must(err)
	grants := []string{project, agentDocs, codeDocs}
	_, err = st.UpdateSession(ctx, id, store.SessionUpdate{DirectoryGrants: &grants})
	must(err)
	must(st.PutLocalAgentState(ctx, &store.LocalAgentState{SessionID: id, Provider: "local_agent:codex", AccountID: "b", CWD: project, AgentSessionID: "external"}))
	// The child is queued before its first admitted turn, so it has no directory.
	const child = "sess_queued_child"
	must(st.CreateChildSession(ctx, id, &store.Session{ID: child, Provider: "mock", Model: "mock"}))
	for _, sid := range []string{id, child} {
		cfg, err := json.Marshal(map[string]any{"localAgent": map[string]string{"cwd": filepath.Join(agent, sid), "accountID": "a"}})
		must(err)
		_, err = st.QueueInput(ctx, store.QueueInputInput{SessionID: sid, ClientMessageID: "queued_" + sid, Text: "queued", ModelConfig: cfg, Provider: "local_agent:codex", Model: "mock"})
		must(err)
	}
	beginTestTurn(t, st, id, "tid", "msg", "cm")
	root, err := filepath.EvalSymlinks(filepath.Join(code, id))
	must(err)
	_, err = st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "tid", Status: store.TurnCompleted, FileChanges: []store.TurnFileChangeInput{
		{RootPath: root, Path: "notes.md", Kind: store.FileChangeAdded, NewContent: "code"},
		{RootPath: codeDocs, Path: "code.md", Kind: store.FileChangeAdded, NewContent: "code note"},
	}})
	must(err)
	now := time.Date(2027, 2, 17, 15, 59, 59, 0, time.UTC)
	must(st.MigrateSessionWorkspaces(dir, now))
	dst := home.SessionWorkspacePath(dir, id)
	paths, err := home.WorkspacePreviousPaths(dir, id)
	must(err)
	if prefix, ok := paths[old]; !ok || prefix != "" || paths[root] != "Recovered Code 2" {
		t.Fatalf("previous workspace locations: %v", paths)
	}
	if prefix, ok := paths[filepath.Dir(agentDocs)]; !ok || prefix != "" {
		t.Fatalf("missing physical Agent path: %v", paths)
	}
	dirs, err := st.GetSessionDirectories(ctx, id)
	must(err)
	if len(dirs) != 3 || dirs[0] != project {
		t.Fatalf("changed project permissions: %v", dirs)
	}
	check(filepath.Join(dirs[1], "agent.md"), "agent note")
	check(filepath.Join(dirs[2], "code.md"), "code note")
	check(filepath.Join(dst, ".qoder", "settings.local.json"), grant)
	check(filepath.Join(dst, "notes.md"), "agent")
	check(filepath.Join(dst, "Recovered Code"), "keep")
	check(filepath.Join(dst, "Recovered Code 2", "notes.md"), "code")
	check(filepath.Join(dst, "Recovered Code 2", ".qoder", "settings.local.json"), "separate")
	check(filepath.Join(home.SessionWorkspacePath(dir, archived), ".hidden"), "archived")
	check(filepath.Join(home.SessionWorkspacePath(dir, archived), "answer.js"), "42")
	check(filepath.Join(agent, "sess_deleted", "img.png"), "orphan")
	for _, path := range []string{empty, old, filepath.Join(code, id)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("legacy directory %q: %v", path, err)
		}
	}
	state, err := st.GetLocalAgentState(ctx, id, "local_agent:codex", "a")
	must(err)
	if state.CWD != dst || state.AgentSessionID != "thread" || state.GuideDigests["keep"] != "v1" {
		t.Fatalf("lost native session: %+v", state)
	}
	state, err = st.GetLocalAgentState(ctx, id, "local_agent:codex", "b")
	must(err)
	if state.CWD != project || state.AgentSessionID != "external" {
		t.Fatal("project cwd changed")
	}
	queue, err := st.ListQueuedInputs(ctx, id)
	must(err)
	var q struct {
		LocalAgent struct{ CWD, AccountID string }
	}
	if len(queue) != 1 || json.Unmarshal(queue[0].ModelConfig, &q) != nil || q.LocalAgent.CWD != dst || q.LocalAgent.AccountID != "a" {
		t.Fatalf("queue: %+v", queue)
	}
	if _, err := os.Stat(home.SessionWorkspacePath(dir, child)); !os.IsNotExist(err) {
		t.Fatalf("migration created a speculative child workspace: %v", err)
	}
	promoted, err := st.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: child, TurnID: "first", UserMessageID: "first_input"})
	must(err)
	if promoted.Turn == nil || json.Unmarshal(promoted.Turn.ModelConfig, &q) != nil || q.LocalAgent.CWD != home.SessionWorkspacePath(dir, child) {
		t.Fatalf("child started with stale workspace: %+v", promoted.Turn)
	}
	turn, err := st.GetConversationTurn(ctx, id, "tid")
	must(err)
	if len(turn.FileChanges) != 2 {
		t.Fatalf("history: %+v", turn.FileChanges)
	}
	changes := map[string]string{}
	for _, change := range turn.FileChanges {
		changes[change.Path] = change.RootPath
	}
	check(filepath.Join(changes["Recovered Code 2/notes.md"], "Recovered Code 2", "notes.md"), "code")
	if changes["code.md"] != dirs[2] {
		t.Fatalf("history lost the granted subdirectory: %v", changes)
	}
	if _, ok, err := home.ExistingCodeScratch(dir, id); err != nil || !ok {
		t.Fatalf("missing code grant %v", err)
	}
	if _, ok, err := home.ExistingCodeScratch(dir, "sess_agent"); err != nil || ok {
		t.Fatalf("agent-only grant %v", err)
	}
	write(filepath.Join(old, "again"), "later")
	must(st.MigrateSessionWorkspaces(dir, now))
	check(filepath.Join(old, "again"), "later")
}

func TestWorkspaceMigrationDeadlineAndRetry(t *testing.T) {
	st, db := openTestStore(t)
	dir := filepath.Dir(db)
	if err := home.Prepare(dir); err != nil {
		t.Fatal(err)
	}
	createTestSession(t, st, "s")
	src := filepath.Join(dir, "temp", ".code", "s")
	if err := os.MkdirAll(src, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "keep")
	if err := os.WriteFile(file, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Date(2027, 2, 17, 16, 0, 0, 0, time.UTC)
	if err := st.MigrateSessionWorkspaces(dir, deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	block := filepath.Join(dir, "workspaces")
	if err := os.WriteFile(block, []byte("block"), 0600); err != nil {
		t.Fatal(err)
	}
	before := deadline.Add(-time.Second)
	if err := st.MigrateSessionWorkspaces(dir, before); err == nil {
		t.Fatal("failed move marked complete")
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if err := st.MigrateSessionWorkspaces(dir, before); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(block, "s", "keep")); err != nil || string(got) != "ok" {
		t.Fatalf("retry: %q %v", got, err)
	}
}
