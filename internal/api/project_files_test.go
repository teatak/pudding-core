package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/projectfs"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
)

func TestProjectMutationsWaitForWorkspaceWriter(t *testing.T) {
	st := storetest.New(t)
	root, homeDir := t.TempDir(), t.TempDir()
	createProjectSession(t, st, "project", "session", root)
	runProjectGit(t, root, "init", "--quiet")
	path := filepath.Join(root, "main.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := engine.New(st, hub, registry.Static(mock.New()), st, engine.WithAttachmentHome(homeDir))
	server := New(eng, st, st, hub).WithHome(homeDir)
	server.workspaceWriteWait = 50 * time.Millisecond
	handler := server.Handler(testToken, nil)
	rootID := projectRootViews([]string{root})[0].ID
	for _, tc := range []struct {
		name, method, route string
		body                map[string]any
	}{
		{"create", http.MethodPost, "entries", map[string]any{"name": "added.txt", "type": "file", "parentPath": "."}},
		{"save", http.MethodPut, "file", map[string]any{"path": "main.txt", "content": "saved", "expectedRevision": projectfs.Revision([]byte("original"))}},
		{"rename", http.MethodPatch, "entries", map[string]any{"path": "main.txt", "name": "renamed.txt"}},
		{"copy", http.MethodPost, "entries/copy", map[string]any{"sourceRootID": rootID, "targetRootID": rootID, "sourcePath": "main.txt", "targetParentPath": ".", "name": "copy.txt"}},
		{"move", http.MethodPost, "entries/move", map[string]any{"sourceRootID": rootID, "targetRootID": rootID, "sourcePath": "main.txt", "targetParentPath": ".", "name": "moved.txt"}},
		{"delete", http.MethodDelete, "entries?rootID=" + rootID + "&path=main.txt", nil},
		{"git_init", http.MethodPost, "git/init", nil},
		{"git_stage", http.MethodPost, "git/stage", map[string]any{"paths": []string{"main.txt"}}},
		{"git_commit", http.MethodPost, "git/commit", map[string]any{"message": "test", "stageAll": true}},
		{"git_branch_create", http.MethodPost, "git/branches", map[string]any{"name": "new-branch"}},
		{"git_branch_switch", http.MethodPost, "git/branches/switch", map[string]any{"name": "other-branch"}},
		{"git_sync", http.MethodPost, "git/sync", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, err := eng.AcquireWorkspaceWrite(context.Background(), []string{root})
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			body := tc.body
			if body == nil {
				body = map[string]any{}
			}
			body["rootID"] = rootID
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			request := httptest.NewRequest(tc.method, "/sessions/session/project/"+tc.route, strings.NewReader(string(raw))).WithContext(ctx)
			request.Header.Set("Authorization", "Bearer "+testToken)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var result struct{ Error string }
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil ||
				response.Code != http.StatusConflict || result.Error != "workspace_busy" || ctx.Err() != nil {
				t.Fatalf("expected workspace_busy before the request deadline: %d %s", response.Code, response.Body.String())
			}
			content, err := os.ReadFile(path)
			if err != nil || string(content) != "original" {
				t.Fatalf("canceled writer changed file: %q %v", content, err)
			}
		})
	}
	// A save that waited must still compare against the new disk revision.
	if err := os.WriteFile(path, []byte("command result"), 0600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"rootID": rootID, "path": "main.txt", "content": "stale draft", "expectedRevision": projectfs.Revision([]byte("original"))})
	request := httptest.NewRequest(http.MethodPut, "/sessions/session/project/file", strings.NewReader(string(raw)))
	request.Header.Set("Authorization", "Bearer "+testToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("stale save not rejected: %d %s", response.Code, response.Body.String())
	}
}

func TestCreateUntitledProjectFile(t *testing.T) {
	srv, st, homeDir := newTestServerWithHome(t)
	const id = "sess_untitled"
	if err := st.CreateSession(context.Background(), &store.Session{ID: id, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	url := srv.URL + "/sessions/" + id + "/project/file"
	body := map[string]any{"parentPath": ".", "name": "note.md", "content": "hello"}
	entry := decodeJSON[projectEntryMutationView](t, req(t, http.MethodPost, url, body))
	if entry.RootID == "" || entry.Path != "note.md" {
		t.Fatal(entry)
	}
	body["content"] = "other"
	body["rootID"] = entry.RootID
	res := req(t, http.MethodPost, url, body)
	defer res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatal(res.StatusCode)
	}
	dir, err := home.PrepareCodeScratch(homeDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "note.md")); err != nil || string(data) != "hello" {
		t.Fatal(string(data), err)
	}
}

func TestSessionWorkspaceListsTemporaryFilesWithoutProject(t *testing.T) {
	srv, st, homeDir := newTestServerWithHome(t)
	const sessionID = "sess_temporary_workspace"
	if err := st.CreateSession(context.Background(), &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	scratch, err := home.PrepareCodeScratch(homeDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(homeDir, "temp", ".code", sessionID)
	if err := home.RecordWorkspaceMove(homeDir, sessionID, old, "Recovered Code"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "result.md"), []byte("# Result\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := decodeJSON[struct {
		ProjectID      string            `json:"projectID"`
		Roots          []projectRootView `json:"roots"`
		Temporary      bool              `json:"temporary"`
		WorkspaceLinks sessionWorkspaceLinks
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/"+sessionID+"/project/tree", nil))
	if roots.ProjectID != "" || !roots.Temporary || len(roots.Roots) != 1 || !roots.Roots[0].Temporary || roots.Roots[0].Path != scratch {
		t.Fatalf("unexpected temporary workspace: %+v", roots)
	}
	if roots.WorkspaceLinks.Root != scratch || roots.WorkspaceLinks.PreviousPaths[old] != "Recovered Code" {
		t.Fatalf("missing old links: %+v", roots.WorkspaceLinks)
	}
	query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {"result.md"}}
	file := decodeJSON[projectFileView](t, req(t, http.MethodGet, srv.URL+"/sessions/"+sessionID+"/project/file?"+query.Encode(), nil))
	if file.Content != "# Result\n" || file.MIME != "text/markdown" {
		t.Fatalf("unexpected temporary file: %+v", file)
	}
}

func TestSessionWorkspaceKeepsTemporaryRootAfterBindingProject(t *testing.T) {
	srv, st, homeDir := newTestServerWithHome(t)
	projectRoot := t.TempDir()
	const sessionID = "sess_bound_with_temporary_workspace"
	createProjectSession(t, st, "proj_bound_with_temporary_workspace", sessionID, projectRoot)
	scratch, err := home.PrepareCodeScratch(homeDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "artifact.txt"), []byte("artifact"), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := decodeJSON[struct {
		ProjectID string            `json:"projectID"`
		Roots     []projectRootView `json:"roots"`
		Temporary bool              `json:"temporary"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/"+sessionID+"/project/tree", nil))
	if roots.ProjectID != "proj_bound_with_temporary_workspace" || roots.Temporary || len(roots.Roots) != 2 {
		t.Fatalf("unexpected bound workspace: %+v", roots)
	}
	if roots.Roots[0].Path != projectRoot || roots.Roots[0].Temporary || roots.Roots[1].Path != scratch || !roots.Roots[1].Temporary {
		t.Fatalf("unexpected workspace root order: %+v", roots.Roots)
	}
}

func TestProjectEntryResolvesClickedFilesAndDirectories(t *testing.T) {
	srv, st := newTestServer(t)
	root := t.TempDir()
	outside := t.TempDir()
	createProjectSession(t, st, "proj_link", "sess_link", root)
	createProjectSession(t, st, "proj_other_link", "sess_other_link", outside)
	if err := os.Mkdir(filepath.Join(root, "docs.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	name := "中文 (guide)#%.md"
	if err := os.WriteFile(filepath.Join(root, name), []byte("# Hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_link/project/tree", nil))
	for _, tc := range []struct{ path, kind string }{{".", "dir"}, {"docs.md", "dir"}, {name, "file"}} {
		query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {tc.path}}
		result := decodeJSON[struct{ RootID, Path, Type string }](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_link/project/entry?"+query.Encode(), nil))
		if result.RootID != roots.Roots[0].ID || result.Path != tc.path || result.Type != tc.kind {
			t.Fatalf("entry = %+v, want %+v", result, tc)
		}
	}
	for _, tc := range []struct {
		session, path string
		status        int
	}{
		{"sess_link", "missing.md", http.StatusNotFound},
		{"sess_link", "../outside", http.StatusForbidden},
		{"sess_link", filepath.Join(outside, "file.md"), http.StatusForbidden},
		{"sess_other_link", name, http.StatusBadRequest},
	} {
		query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {tc.path}}
		response := req(t, http.MethodGet, srv.URL+"/sessions/"+tc.session+"/project/entry?"+query.Encode(), nil)
		response.Body.Close()
		if response.StatusCode != tc.status {
			t.Fatalf("%+v: status = %d", tc, response.StatusCode)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}
		query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {"escape"}}
		response := req(t, http.MethodGet, srv.URL+"/sessions/sess_link/project/entry?"+query.Encode(), nil)
		response.Body.Close()
		if response.StatusCode != http.StatusForbidden {
			t.Fatalf("symlink escape: %d", response.StatusCode)
		}
	}
}

func TestProjectBrowserListsRootsAndReadsText(t *testing.T) {
	srv, st := newTestServer(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "build"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dist"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules", "hidden"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".github", "workflows"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".vite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=hidden\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".DS_Store"), []byte("ignored"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# Demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	createProjectSession(t, st, "proj_browser", "sess_browser", root)

	roots := decodeJSON[struct {
		ProjectID string            `json:"projectID"`
		Roots     []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_browser/project/tree", nil))
	if roots.ProjectID != "proj_browser" || len(roots.Roots) != 1 || roots.Roots[0].Path != root {
		t.Fatalf("unexpected roots: %+v", roots)
	}

	query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {"."}}
	tree := decodeJSON[struct {
		Entries []projectTreeEntry `json:"entries"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_browser/project/tree?"+query.Encode(), nil))
	wantNames := []string{".claude", ".github", ".vite", "build", "dist", "docs", "node_modules", ".env", "README.md"}
	if len(tree.Entries) != len(wantNames) {
		t.Fatalf("unexpected tree: %+v", tree.Entries)
	}
	for index, want := range wantNames {
		if tree.Entries[index].Name != want {
			t.Fatalf("unexpected tree: %+v", tree.Entries)
		}
	}
	if tree.Entries[0].Type != "dir" || tree.Entries[7].Type != "file" {
		t.Fatalf("unexpected tree: %+v", tree.Entries)
	}

	query.Set("path", "README.md")
	file := decodeJSON[projectFileView](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_browser/project/file?"+query.Encode(), nil))
	if file.RootID != roots.Roots[0].ID || file.Path != "README.md" || file.Content != "# Demo\n" || file.MIME != "text/markdown" {
		t.Fatalf("unexpected file: %+v", file)
	}
}

func TestProjectBrowserSearchReusesBuiltinTextSearch(t *testing.T) {
	srv, st := newTestServer(t)
	root := t.TempDir()
	for _, dir := range []string{"src", ".claude", "node_modules/pkg"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"src/main.go":               "package main\n// SearchNeedle\n",
		".claude/instructions.md":   "searchneedle in hidden project config\n",
		"node_modules/pkg/index.js": "searchneedle must stay ignored\n",
		"large.txt":                 strings.Repeat("padding\n", 160000) + "searchneedle\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	createProjectSession(t, st, "proj_search", "sess_search", root)

	query := url.Values{"q": {"searchneedle"}, "limit": {"20"}}
	result := decodeJSON[struct {
		CaseSensitive bool                     `json:"caseSensitive"`
		FilesScanned  int                      `json:"filesScanned"`
		Complete      bool                     `json:"complete"`
		Skipped       map[string]int           `json:"skipped"`
		Matches       []projectSearchMatchView `json:"matches"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_search/project/search?"+query.Encode(), nil))
	if result.CaseSensitive || result.FilesScanned != 2 || len(result.Matches) != 2 {
		t.Fatalf("unexpected search result: %+v", result)
	}
	if result.Complete || result.Skipped["file_too_large"] != 1 {
		t.Fatalf("API lost incomplete coverage: %+v", result)
	}
	if result.Matches[0].Path != ".claude/instructions.md" || result.Matches[1].Path != "src/main.go" {
		t.Fatalf("unexpected search matches: %+v", result.Matches)
	}
	if result.Matches[1].Line != 2 || result.Matches[1].Text != "// SearchNeedle" {
		t.Fatalf("unexpected source match: %+v", result.Matches[1])
	}

	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_search/project/search", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing query status = %d", resp.StatusCode)
	}
	if err := os.WriteFile(filepath.Join(root, "spacing.txt"), []byte("needle\n needle\nneedle \n needle \n\tneedle\t\n  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		line  int
	}{{" needle ", 4}, {"\t", 5}, {"  ", 6}} {
		query := url.Values{"q": {tc.query}}
		result := decodeJSON[struct {
			Query   string                   `json:"query"`
			Matches []projectSearchMatchView `json:"matches"`
		}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_search/project/search?"+query.Encode(), nil))
		if result.Query != tc.query || len(result.Matches) != 1 || result.Matches[0].Path != "spacing.txt" || result.Matches[0].Line != tc.line {
			t.Fatalf("API rewrote whitespace query %q: %+v", tc.query, result)
		}
	}
}

func TestProjectBrowserRejectsTraversalAndOtherProjectRoot(t *testing.T) {
	srv, st := newTestServer(t)
	rootA := t.TempDir()
	rootB := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootB, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	createProjectSession(t, st, "proj_a", "sess_a", rootA)
	createProjectSession(t, st, "proj_b", "sess_b", rootB)

	rootsA := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_a/project/tree", nil))
	rootsB := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_b/project/tree", nil))

	query := url.Values{"rootID": {rootsA.Roots[0].ID}, "path": {"../secret.txt"}}
	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_a/project/file?"+query.Encode(), nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("traversal status = %d", resp.StatusCode)
	}

	query = url.Values{"rootID": {rootsB.Roots[0].ID}, "path": {"secret.txt"}}
	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_a/project/file?"+query.Encode(), nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("foreign root status = %d", resp.StatusCode)
	}
}

func TestProjectBrowserRejectsEscapingSymlinkAndBinaryText(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink permissions vary on Windows")
	}
	srv, st := newTestServer(t)
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "binary.dat"), []byte{0, 1, 2, 3}, 0o600); err != nil {
		t.Fatal(err)
	}
	createProjectSession(t, st, "proj_secure", "sess_secure", root)
	roots := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_secure/project/tree", nil))

	query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {"escape.txt"}}
	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_secure/project/file?"+query.Encode(), nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("symlink escape status = %d", resp.StatusCode)
	}

	query.Set("path", "binary.dat")
	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_secure/project/file?"+query.Encode(), nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("binary status = %d", resp.StatusCode)
	}
}

func TestSessionOutputImageWithoutProject(t *testing.T) {
	srv, st, homeDir := newTestServerWithHome(t)
	const id = "poster-chat"
	if err := st.CreateSession(context.Background(), &store.Session{ID: id, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	cwd := home.SessionWorkspacePath(homeDir, id)
	other := home.SessionWorkspacePath(homeDir, "other-chat")
	var poster bytes.Buffer
	if err := png.Encode(&poster, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(homeDir, "local-agents", "workspaces", id)
	if err := home.RecordWorkspaceMove(homeDir, id, old, ""); err != nil {
		t.Fatal(err)
	}
	const name = "art/hotel poster.png"
	const svg = "<svg xmlns=\"http://www.w3.org/2000/svg\"><path/></svg>"
	for path, content := range map[string][]byte{
		filepath.Join(cwd, name): poster.Bytes(), filepath.Join(other, name): poster.Bytes(),
		filepath.Join(cwd, "vector.svg"): []byte(svg), filepath.Join(cwd, "invalid.png"): []byte("ordinary text"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	preview := func(t *testing.T, path string) *http.Response {
		t.Helper()
		response := req(t, http.MethodGet, srv.URL+"/sessions/"+id+"/output-image?path="+url.QueryEscape(path), nil)
		t.Cleanup(func() { response.Body.Close() })
		return response
	}
	for _, path := range []string{filepath.Join(cwd, name), filepath.Join(old, name), name} {
		resp := preview(t, path)
		got, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(got, poster.Bytes()) {
			t.Fatalf("preview %q: %s %v, %q", path, resp.Status, err, got)
		}
	}
	vector := preview(t, "vector.svg")
	if vector.StatusCode != http.StatusOK || vector.Header.Get("Content-Type") != "image/svg+xml" || !strings.Contains(vector.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("SVG preview: %s %v", vector.Status, vector.Header)
	}
	for path, want := range map[string]int{
		"missing.png": http.StatusNotFound, "invalid.png": http.StatusUnsupportedMediaType,
		filepath.Join(other, name): http.StatusForbidden, "../other-chat/" + name: http.StatusForbidden,
	} {
		if resp := preview(t, path); resp.StatusCode != want {
			t.Errorf("preview %q: got %s, want %d", path, resp.Status, want)
		}
	}
	roots := decodeJSON[struct {
		Roots          []projectRootView
		WorkspaceLinks sessionWorkspaceLinks
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/"+id+"/project/tree", nil))
	realCWD, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if prefix, ok := roots.WorkspaceLinks.PreviousPaths[old]; !ok || prefix != "" || roots.WorkspaceLinks.Root != realCWD {
		t.Fatalf("missing private workspace links: %+v", roots.WorkspaceLinks)
	}
	if len(roots.Roots) != 0 {
		t.Fatalf("preview granted a workspace directory: %+v", roots.Roots)
	}
	t.Run("directory symlink cannot read another chat", func(t *testing.T) {
		if err := os.Symlink(other, filepath.Join(cwd, "link")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if resp := preview(t, "link/"+name); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("symlink preview: %s", resp.Status)
		}
	})
}

func TestProjectBrowserServesPreviewResources(t *testing.T) {
	srv, st := newTestServer(t)
	root := t.TempDir()
	imageBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	pdfBytes := []byte("%PDF-1.7\n")
	if err := os.WriteFile(filepath.Join(root, "pixel.png"), imageBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "guide.pdf"), pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("note"), 0o600); err != nil {
		t.Fatal(err)
	}
	createProjectSession(t, st, "proj_resource", "sess_resource", root)
	roots := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_resource/project/tree", nil))

	resourceBase := srv.URL + "/sessions/sess_resource/project/resources/" + roots.Roots[0].ID + "/"
	resp := req(t, http.MethodGet, resourceBase+"pixel.png", nil)
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || string(data) != string(imageBytes) {
		t.Fatalf("unexpected image response: status=%d contentType=%q data=%x", resp.StatusCode, resp.Header.Get("Content-Type"), data)
	}

	resp = req(t, http.MethodGet, resourceBase+"guide.pdf", nil)
	data, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/pdf" || resp.Header.Get("Content-Disposition") != "inline" || string(data) != string(pdfBytes) {
		t.Fatalf("unexpected pdf response: status=%d contentType=%q disposition=%q data=%q", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"), data)
	}

	resp = req(t, http.MethodGet, resourceBase+"note.txt", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text resource status = %d", resp.StatusCode)
	}

	wantRange := fmt.Sprintf("bytes %d-%d/%d", projectResourceMaxBytes, projectResourceMaxBytes+3, projectResourceMaxBytes+4)
	for name, contentType := range map[string]string{"clip.MP4": "video/mp4", "sound.wav": "audio/wav", "video.webm": "video/webm"} {
		file, err := os.Create(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.WriteAt([]byte("tail"), projectResourceMaxBytes)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequest(http.MethodGet, resourceBase+name, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+testToken)
		request.Header.Set("Range", "bytes=-4")
		resp, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16))
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusPartialContent || string(data) != "tail" ||
			resp.Header.Get("Content-Type") != contentType || resp.Header.Get("Content-Range") != wantRange {
			t.Fatalf("seek %s: status=%d headers=%v data=%q err=%v", name, resp.StatusCode, resp.Header, data, err)
		}
	}
	if err := os.Rename(filepath.Join(root, "clip.MP4"), filepath.Join(root, "large.png")); err != nil {
		t.Fatal(err)
	}
	resp = req(t, http.MethodGet, resourceBase+"large.png", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized image status = %d", resp.StatusCode)
	}
}

func TestProjectBrowserFileMutations(t *testing.T) {
	srv, st := newTestServer(t)
	root := t.TempDir()
	createProjectSession(t, st, "proj_mutations", "sess_mutations", root)
	roots := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_mutations/project/tree", nil))
	rootID := roots.Roots[0].ID

	dir := decodeJSON[projectEntryMutationView](t, req(t, http.MethodPost, srv.URL+"/sessions/sess_mutations/project/entries", map[string]any{
		"rootID": rootID, "parentPath": ".", "name": "docs", "type": "dir",
	}))
	if dir.Path != "docs" || dir.Type != "dir" {
		t.Fatalf("created dir = %+v", dir)
	}
	created := decodeJSON[projectEntryMutationView](t, req(t, http.MethodPost, srv.URL+"/sessions/sess_mutations/project/entries", map[string]any{
		"rootID": rootID, "parentPath": "docs", "name": "guide.md", "type": "file",
	}))
	if created.Path != "docs/guide.md" || created.Type != "file" {
		t.Fatalf("created file = %+v", created)
	}

	query := url.Values{"rootID": {rootID}, "path": {created.Path}}
	file := decodeJSON[projectFileView](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_mutations/project/file?"+query.Encode(), nil))
	if file.Revision == "" {
		t.Fatal("file revision is empty")
	}
	saved := decodeJSON[projectFileView](t, req(t, http.MethodPut, srv.URL+"/sessions/sess_mutations/project/file", map[string]any{
		"rootID": rootID, "path": created.Path, "content": "# Guide\n", "expectedRevision": file.Revision,
	}))
	if saved.Content != "# Guide\n" || saved.Revision == file.Revision {
		t.Fatalf("saved file = %+v", saved)
	}
	conflict := req(t, http.MethodPut, srv.URL+"/sessions/sess_mutations/project/file", map[string]any{
		"rootID": rootID, "path": created.Path, "content": "stale", "expectedRevision": file.Revision,
	})
	conflict.Body.Close()
	if conflict.StatusCode != http.StatusConflict {
		t.Fatalf("stale save status = %d", conflict.StatusCode)
	}

	renamed := decodeJSON[projectEntryMutationView](t, req(t, http.MethodPatch, srv.URL+"/sessions/sess_mutations/project/entries", map[string]any{
		"rootID": rootID, "path": created.Path, "name": "intro.md",
	}))
	if renamed.Path != "docs/intro.md" {
		t.Fatalf("renamed entry = %+v", renamed)
	}
	query.Set("path", "docs")
	deleted := req(t, http.MethodDelete, srv.URL+"/sessions/sess_mutations/project/entries?"+query.Encode(), nil)
	deleted.Body.Close()
	if deleted.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d", deleted.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "docs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted directory stat error = %v", err)
	}
}

func TestProjectBrowserCopyAndMoveEntries(t *testing.T) {
	srv, st := newTestServer(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "guide.md"), []byte("guide"), 0o600); err != nil {
		t.Fatal(err)
	}
	createProjectSession(t, st, "proj_transfer", "sess_transfer", root)
	roots := decodeJSON[struct {
		Roots []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, srv.URL+"/sessions/sess_transfer/project/tree", nil))
	rootID := roots.Roots[0].ID

	copied := decodeJSON[projectEntryMutationView](t, req(t, http.MethodPost, srv.URL+"/sessions/sess_transfer/project/entries/copy", map[string]any{
		"sourceRootID": rootID, "sourcePath": "docs/guide.md", "targetRootID": rootID, "targetParentPath": "docs", "unique": true,
	}))
	if copied.Path != "docs/guide copy.md" {
		t.Fatalf("copied = %+v", copied)
	}
	moved := decodeJSON[projectEntryMutationView](t, req(t, http.MethodPost, srv.URL+"/sessions/sess_transfer/project/entries/move", map[string]any{
		"sourceRootID": rootID, "sourcePath": copied.Path, "targetRootID": rootID, "targetParentPath": ".", "name": "moved.md",
	}))
	if moved.Path != "moved.md" {
		t.Fatalf("moved = %+v", moved)
	}
}

func createProjectSession(t *testing.T, st store.Store, projectID, sessionID, root string) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, &store.Project{ID: projectID, Name: projectID, RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock", ProjectID: projectID}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionDirectoriesDriveFilesSearchAndGitWithoutProject(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	const sid = "unbound_with_consent"
	if err := st.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	runProjectGit(t, root, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("directory-search-marker"), 0600); err != nil {
		t.Fatal(err)
	}
	endpoint := srv.URL + "/sessions/" + sid
	saved := decodeJSON[struct {
		RootDirs []string `json:"rootDirs"`
	}](t, req(t, http.MethodPut, endpoint+"/directories", map[string]any{"rootDirs": []string{root, root}}))
	if len(saved.RootDirs) != 1 || saved.RootDirs[0] != root {
		t.Fatalf("saved roots: %+v", saved)
	}
	roots := decodeJSON[struct {
		ProjectID string            `json:"projectID"`
		Roots     []projectRootView `json:"roots"`
	}](t, req(t, http.MethodGet, endpoint+"/project/tree", nil))
	if roots.ProjectID != "" || len(roots.Roots) != 1 || roots.Roots[0].Path != root || len(roots.Roots[0].Sources) != 1 || roots.Roots[0].Sources[0] != "session" {
		t.Fatalf("workspace: %+v", roots)
	}
	query := url.Values{"rootID": {roots.Roots[0].ID}, "path": {"note.txt"}}
	file := decodeJSON[projectFileView](t, req(t, http.MethodGet, endpoint+"/project/file?"+query.Encode(), nil))
	if file.Content != "directory-search-marker" {
		t.Fatal(file)
	}
	found := decodeJSON[struct {
		Matches []projectSearchMatchView `json:"matches"`
	}](t, req(t, http.MethodGet, endpoint+"/project/search?q=directory-search-marker", nil))
	if len(found.Matches) != 1 {
		t.Fatalf("search: %+v", found)
	}
	status := decodeJSON[projectGitStatusView](t, req(t, http.MethodGet, endpoint+"/project/git/status?"+query.Encode(), nil))
	if !status.Available || status.UntrackedCount != 1 {
		t.Fatalf("Git unavailable without project: %+v", status)
	}
	// Neither command revocation nor a mode downgrade silently removes saved directories.
	r := req(t, http.MethodDelete, endpoint+"/command-approvals", nil)
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	r = req(t, http.MethodPatch, endpoint, map[string]any{"activeMode": "chat", "modeLease": "none"})
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	if got, err := st.GetSessionDirectories(ctx, sid); err != nil || len(got) != 1 {
		t.Fatalf("consent changed with mode or command approvals: %v %v", got, err)
	}
	r = req(t, http.MethodPut, endpoint+"/directories", map[string]any{"rootDirs": []string{}})
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	for _, path := range []string{"/project/file?" + query.Encode(), "/project/git/status?" + query.Encode()} {
		r = req(t, http.MethodGet, endpoint+path, nil)
		r.Body.Close()
		if r.StatusCode < 400 {
			t.Fatalf("revoked root still accessible: %s", path)
		}
	}
	for _, body := range []any{map[string]any{}, map[string]any{"rootDirs": []string{"relative"}}, map[string]any{"rootDirs": []string{filepath.Join(root, "missing")}}} {
		r = req(t, http.MethodPut, endpoint+"/directories", body)
		r.Body.Close()
		if r.StatusCode != 400 {
			t.Fatalf("invalid directory accepted: %+v (%d)", body, r.StatusCode)
		}
	}
}
