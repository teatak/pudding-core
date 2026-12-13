package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestFileDiscoveryPagination(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{"a/one.txt": "hit\nhit\nhit\n", "a/z.txt": "hit\n", "a-.txt": "hit\n", "b.txt": "hit\n", "ignored.txt": "hit\n", ".gitignore": "ignored.txt\n"} {
		writePatchTestFile(t, filepath.Join(root, name), content)
	}
	for _, mode := range []string{"content", "files"} {
		options := TextFileSearchOptions{Query: "hit", OutputMode: mode, MaxResults: 2, CaseSensitive: true}
		var got []string
		for n := 0; ; n++ {
			if n > 10 {
				t.Fatal("cursor did not advance")
			}
			result, err := SearchTextFiles(context.Background(), root, options)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range result.Matches {
				rel, _ := filepath.Rel(root, m.Path)
				got = append(got, fmt.Sprintf("%s:%d", filepath.ToSlash(rel), m.Line))
			}
			if result.NextCursor == "" {
				if !result.Complete {
					t.Fatal("final page incomplete")
				}
				break
			}
			if result.Complete || !result.ResultsCapped {
				t.Fatal("paged result claims completion")
			}
			options.Cursor = result.NextCursor
			wrong := options
			wrong.Query = "other"
			if _, err := SearchTextFiles(context.Background(), root, wrong); err == nil {
				t.Fatal("cursor reused with a different query")
			}
		}
		want := []string{"a/one.txt:1", "a/one.txt:2", "a/one.txt:3", "a/z.txt:1", "a-.txt:1", "b.txt:1"}
		if mode == "files" {
			want = []string{"a/one.txt:0", "a/z.txt:0", "a-.txt:0", "b.txt:0"}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s pages: %v", mode, got)
		}
	}
	options := TextFileSearchOptions{Query: "hit", MaxResults: 1}
	for line := 1; line <= 3; line++ {
		page, err := SearchTextFiles(context.Background(), filepath.Join(root, "a/one.txt"), options)
		if err != nil || len(page.Matches) != 1 || page.Matches[0].Line != line {
			t.Fatalf("direct page %d: %+v %v", line, page, err)
		}
		options.Cursor = page.NextCursor
		if (line == 3) != (options.Cursor == "") {
			t.Fatalf("wrong EOF: %+v", page)
		}
	}
	runner := NewBuiltinRunner()
	defer runner.Close()
	var paths []string
	cursor := ""
	for n := 0; ; n++ {
		if n > 10 {
			t.Fatal("list cursor did not advance")
		}
		result := runner.Call(context.Background(), Call{Name: FileList, ProjectDirs: []string{root}, Args: resultJSON(map[string]any{"scope": "project", "path": ".", "recursive": true, "include_globs": []string{"**/*.txt"}, "max_entries": 1, "cursor": cursor})})
		if !result.Ok {
			t.Fatal(result.Content)
		}
		var page struct {
			Entries    []struct{ Path string }
			NextCursor string
			Complete   bool
		}
		if err := json.Unmarshal([]byte(result.Content), &page); err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Entries {
			paths = append(paths, filepath.Base(e.Path))
		}
		cursor = page.NextCursor
		if cursor == "" {
			if !page.Complete {
				t.Fatal(result.Content)
			}
			break
		}
	}
	if !reflect.DeepEqual(paths, []string{"one.txt", "z.txt", "a-.txt", "b.txt"}) {
		t.Fatalf("list pages: %v", paths)
	}
}

func TestFileSearchCursorAdvancesAcrossTraversalLimit(t *testing.T) {
	root := t.TempDir()
	// This lower-level traversal receives canonical roots from SearchTextFiles.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/a.txt", "a/b.txt", "b.txt", "c.txt"} {
		writePatchTestFile(t, filepath.Join(root, name), "nothing\n")
	}
	matcher, _ := newFileSearchMatcher("literal", "hit", true)
	cursor := ""
	for n := 0; ; n++ {
		if n > 5 {
			t.Fatal("empty pages loop")
		}
		page, err := newFilePage(root, cursor, "test")
		if err != nil {
			t.Fatal(err)
		}
		page.limit = 1
		_, _, capped, err := searchTextFiles(context.Background(), root, fileSearchOptions{baseRoot: root, matcher: matcher, skipped: map[string]int{}, page: page}, 10)
		if err != nil {
			t.Fatal(err)
		}
		if !capped {
			if n == 0 {
				t.Fatal("test did not exercise cap")
			}
			break
		}
		next := page.next()
		if next == "" || next == cursor {
			t.Fatal("cursor failed to advance")
		}
		cursor = next
	}
}

func TestFileDiscoverySchemasExposePagingAndSearchModes(t *testing.T) {
	for _, def := range BuiltinDefinitions() {
		if def.Name != FileList && def.Name != FileSearch {
			continue
		}
		var schema struct{ Properties map[string]json.RawMessage }
		if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		keys := []string{"cursor", "include_ignored"}
		if def.Name == FileSearch {
			keys = append(keys, "output_mode")
		}
		for _, key := range keys {
			if len(schema.Properties[key]) == 0 {
				t.Fatalf("%s missing %s", def.Name, key)
			}
		}
	}
}

func TestFileDiscoverySharesIgnoreRulesAndSupportsExplicitOverride(t *testing.T) {
	root := t.TempDir()
	for path, content := range map[string]string{
		".gitignore":     "*.gen.go\n!keep.gen.go\nignored/\n",
		"src/.gitignore": "local.go\n",
		"src/main.go":    "needle\nneedle\n", "src/local.go": "needle\n",
		"src/nested/other.go": "needle\n", "src/generated.gen.go": "needle\n",
		"keep.gen.go": "needle\n", "sibling/local.go": "needle\n",
		"ignored/hidden.go": "needle\n", "dist/built.go": "needle\n",
		".git/internal.go": "needle\n",
	} {
		writePatchTestFile(t, filepath.Join(root, path), content)
	}
	runner := NewBuiltinRunner()
	defer runner.Close()
	for _, includeIgnored := range []bool{false, true} {
		want := []string{"keep.gen.go", "sibling/local.go", "src/main.go", "src/nested/other.go"}
		if includeIgnored {
			want = append(want, "dist/built.go", "ignored/hidden.go", "src/generated.gen.go", "src/local.go")
		}
		sort.Strings(want)
		for _, name := range []string{FileList, FileSearch} {
			args := map[string]any{"scope": "project", "path": ".", "include_globs": []string{"**/*.go"}, "include_ignored": includeIgnored}
			if name == FileList {
				args["recursive"] = true
			} else {
				args["query"], args["output_mode"] = "needle", "files"
			}
			result := runner.Call(context.Background(), Call{Name: name, ProjectDirs: []string{root}, Args: resultJSON(args)})
			payload := decodeToolResult(t, result)
			if !result.Ok || payload["complete"] != true {
				t.Fatalf("%s: %s", name, result.Content)
			}
			paths := make([]string, 0)
			if name == FileSearch {
				for _, path := range payload["files"].([]any) {
					paths = append(paths, path.(string))
				}
				if payload["matches"] != nil || payload["matchCount"] != nil || payload["fileCount"] != float64(len(want)) {
					t.Fatalf("files mode returned snippets or line counts: %s", result.Content)
				}
				model := ModelResultContent(name, true, result.Content, "turn", "call", true)
				var modelPaths struct {
					Files []string `json:"files"`
				}
				if err := json.Unmarshal([]byte(model), &modelPaths); err != nil || strings.Contains(model, "numberedExcerpt") || !reflect.DeepEqual(modelPaths.Files, paths) {
					t.Fatalf("model lost path result: %s", model)
				}
			} else {
				for _, entry := range payload["entries"].([]any) {
					paths = append(paths, entry.(map[string]any)["path"].(string))
				}
			}
			canonicalRoot, err := filepath.EvalSymlinks(payload["root"].(string))
			if err != nil {
				t.Fatal(err)
			}
			for i, path := range paths {
				paths[i], _ = filepath.Rel(canonicalRoot, path)
				paths[i] = filepath.ToSlash(paths[i])
			}
			sort.Strings(paths)
			if !reflect.DeepEqual(paths, want) {
				t.Fatalf("%s include=%t: %v, want %v", name, includeIgnored, paths, want)
			}
		}
	}
	// A focused subtree still inherits authorized-root rules; explicitly named
	// files remain readable/searchable even when discovery ignores them.
	subtree, err := SearchTextFiles(context.Background(), filepath.Join(root, "src"), TextFileSearchOptions{BaseRoot: root, Query: "needle", OutputMode: "files"})
	if err != nil || len(subtree.Matches) != 2 {
		t.Fatalf("subtree rules: %+v %v", subtree, err)
	}
	for _, match := range subtree.Matches {
		rel, err := filepath.Rel(root, match.Path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("search changed caller path representation: %s", match.Path)
		}
	}
	direct, err := SearchTextFiles(context.Background(), filepath.Join(root, "src/local.go"), TextFileSearchOptions{BaseRoot: root, Query: "needle"})
	if err != nil || len(direct.Matches) != 1 {
		t.Fatalf("explicit file was hidden: %+v %v", direct, err)
	}
}

func TestFileDiscoveryBoundariesAndCaps(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writePatchTestFile(t, filepath.Join(root, "a.bin"), "\x00binary")
	writePatchTestFile(t, filepath.Join(root, "nested/b.txt"), "needle\n")
	writePatchTestFile(t, filepath.Join(outside, "secret.txt"), "needle\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := SearchTextFiles(context.Background(), filepath.Join(root, "escape"), TextFileSearchOptions{Query: "needle"}); err == nil {
		t.Fatal("normalization followed a direct symlink target")
	}
	runner := NewBuiltinRunner()
	defer runner.Close()
	call := Call{Name: FileList, ProjectDirs: []string{root}, Args: resultJSON(map[string]any{"scope": "project", "path": ".", "recursive": true})}
	result := runner.Call(context.Background(), call)
	payload := decodeToolResult(t, result)
	if !result.Ok || payload["returnedCount"] != float64(2) || payload["complete"] != false || strings.Contains(result.Content, "secret.txt") {
		t.Fatalf("recursive path discovery: %s", result.Content)
	}
	call.Args = resultJSON(map[string]any{"scope": "project", "path": ".", "recursive": true, "max_entries": 1})
	result = runner.Call(context.Background(), call)
	if payload = decodeToolResult(t, result); !result.Ok || payload["returnedCount"] != float64(1) || payload["truncated"] != true || payload["complete"] != false {
		t.Fatalf("cap: %s", result.Content)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result := runner.Call(ctx, call); result.Ok {
		t.Fatal("cancelled traversal succeeded")
	}
	call.ProjectDirs = []string{root, outside}
	if result := runner.Call(context.Background(), call); result.Ok {
		t.Fatal("ambiguous recursive root accepted")
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	call.ProjectDirs = []string{root}
	if result := runner.Call(context.Background(), call); result.Ok || !strings.Contains(result.Content, "ignore_rules_unavailable") || strings.Contains(result.Content, "needle") {
		t.Fatalf("external ignore rules read or hidden: %s", result.Content)
	}
}

func TestFileSearchFilesModeStopsAfterFirstMatch(t *testing.T) {
	root := t.TempDir()
	// The later line exceeds the scanner limit. A paths-only search should
	// finish after finding the first match, without reading/retaining it.
	writePatchTestFile(t, filepath.Join(root, "log.txt"), "needle\n"+strings.Repeat("x", (1<<20)+1))
	result, err := SearchTextFiles(context.Background(), filepath.Join(root, "log.txt"), TextFileSearchOptions{Query: "needle", OutputMode: "files"})
	if err != nil || len(result.Matches) != 1 || result.Matches[0].Text != "" || result.Matches[0].Line != 0 {
		t.Fatalf("files mode: %+v %v", result, err)
	}
	if _, err := SearchTextFiles(context.Background(), root, TextFileSearchOptions{Query: "needle", OutputMode: "unknown"}); err == nil {
		t.Fatal("unsupported output mode accepted")
	}
}

func TestBuiltinFileSearchReportsIncompleteCoverage(t *testing.T) {
	root := t.TempDir()
	large := filepath.Join(root, "large.go")
	content := strings.Repeat("// padding\n", maxFileSearchBytes/10+1) + "// needle\n"
	if err := os.WriteFile(large, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	options := TextFileSearchOptions{Query: "needle", CaseSensitive: true}
	result, err := SearchTextFiles(context.Background(), root, options)
	if err != nil || result.Complete || result.ResultsCapped || len(result.Matches) != 0 || result.Skipped["file_too_large"] != 1 || !reflect.DeepEqual(result.SkippedFiles["file_too_large"], []string{large}) {
		t.Fatalf("missing omission metadata: %+v %v", result, err)
	}
	result, err = SearchTextFiles(context.Background(), large, options)
	if err != nil || !result.Complete || len(result.Matches) != 1 || len(result.SkippedFiles) != 0 {
		t.Fatalf("explicit search failed: %+v %v", result, err)
	}
	if err := os.Symlink(large, filepath.Join(root, "linked.go")); err != nil {
		t.Fatal(err)
	}
	result, err = SearchTextFiles(context.Background(), root, options)
	if err != nil || result.Skipped["symlink"] != 1 || !reflect.DeepEqual(result.SkippedFiles["symlink"], []string{filepath.Join(root, "linked.go")}) {
		t.Fatalf("symlink omission missing: %+v %v", result, err)
	}
	t.Run("sample capped at five per reason", func(t *testing.T) {
		cappedRoot := t.TempDir()
		for i := range 7 {
			p := filepath.Join(cappedRoot, fmt.Sprintf("large_%d.go", i))
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cappedResult, err := SearchTextFiles(context.Background(), cappedRoot, options)
		if err != nil || cappedResult.Complete || cappedResult.Skipped["file_too_large"] != 7 || len(cappedResult.SkippedFiles["file_too_large"]) != maxFileSearchSkippedSampleFiles {
			t.Fatalf("unexpected capped skippedFiles: %+v %v", cappedResult, err)
		}
	})
	file, err := os.OpenFile(large, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxFileSearchDirectBytes + 1); err != nil {
		t.Fatal(err)
	}
	file.Close()
	_, err = SearchTextFiles(context.Background(), large, options)
	if searchErr, ok := err.(*TextFileSearchError); !ok || searchErr.Code != "file_too_large" {
		t.Fatalf("unbounded explicit search: %v", err)
	}
}

func TestBuiltinFileSearchReportsReadErrors(t *testing.T) {
	root := t.TempDir()
	// One oversized line exercises a read failure, without permission-dependent fixtures.
	path := filepath.Join(root, "broken.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", maxFileSearchBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := SearchTextFiles(context.Background(), root, TextFileSearchOptions{Query: "needle"})
	if err != nil || result.Complete || result.Skipped["read_error"] != 1 || !reflect.DeepEqual(result.SkippedFiles["read_error"], []string{path}) {
		t.Fatalf("read error hidden: %+v %v", result, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	result, err = SearchTextFiles(context.Background(), root, TextFileSearchOptions{Query: "needle"})
	if err != nil || !result.Complete || len(result.Skipped) != 0 || len(result.SkippedFiles) != 0 {
		t.Fatalf("empty search not complete: %+v %v", result, err)
	}
}

func TestBuiltinFileSearchDistinguishesUnreadableRootFromPartialScan(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions and a non-root user")
	}
	root := t.TempDir()
	blocked := filepath.Join(root, "blocked")
	writePatchTestFile(t, filepath.Join(blocked, "hidden.txt"), "needle\n")
	writePatchTestFile(t, filepath.Join(root, "visible.txt"), "needle\n")
	if err := os.Chmod(blocked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(blocked, 0o700); err != nil {
			t.Error(err)
		}
	})
	options := TextFileSearchOptions{Query: "needle", IncludeIgnored: true}
	if result, err := SearchTextFiles(context.Background(), blocked, options); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unreadable root reported as a search result: %+v, %v", result, err)
	}
	result, err := SearchTextFiles(context.Background(), root, options)
	if err != nil || result.Complete || result.Skipped["read_error"] != 1 || len(result.Matches) != 1 || result.Matches[0].Path != filepath.Join(root, "visible.txt") {
		t.Fatalf("partial search lost available matches or failure status: %+v, %v", result, err)
	}
}

func TestFileSearchLongLine(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "long.txt")
	marker := "PUDDING_END_MARKER"
	content := strings.Repeat("x", maxFileSearchDirectBytes-len(marker)) + marker
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("content", func(t *testing.T) {
		result, err := SearchTextFiles(context.Background(), path, TextFileSearchOptions{Query: marker, CaseSensitive: true})
		if err != nil || len(result.Matches) != 1 {
			t.Fatalf("content mode match: %+v %v", result, err)
		}
		match := result.Matches[0]
		if match.Line != 1 || !match.Truncated || match.Text == "" || len(match.Text) >= len(content) {
			t.Fatalf("content mode long line: %+v", match)
		}
	})

	t.Run("files", func(t *testing.T) {
		result, err := SearchTextFiles(context.Background(), path, TextFileSearchOptions{Query: marker, CaseSensitive: true, OutputMode: "files"})
		if err != nil || len(result.Matches) != 1 || result.Matches[0].Path != path || result.Matches[0].Text != "" {
			t.Fatalf("files mode long line: %+v %v", result, err)
		}
	})
}

func TestBuiltinFileSkillWriteRead(t *testing.T) {
	home := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))

	write := runner.Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"skill","path":"demo/SKILL.md","content":"hello\nworld\n"}`),
	})
	if !write.Ok {
		t.Fatalf("write should succeed: %+v", write)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", "demo", "SKILL.md")); err != nil {
		t.Fatalf("file missing: %v", err)
	}

	read := runner.Call(context.Background(), Call{
		Name: FileSlice,
		Args: json.RawMessage(`{"scope":"skill","path":"demo/SKILL.md","include_hash":true}`),
	})
	if !read.Ok {
		t.Fatalf("read should succeed: %+v", read)
	}
	payload := decodeToolResult(t, read)
	if payload["content"] != "hello\nworld" || payload["contentHash"] != patchContentHash([]byte("hello\nworld\n")) {
		t.Fatalf("unexpected content: %+v", payload)
	}
}

func TestFileMissingTargetsRemainUnavailableUntilCreated(t *testing.T) {
	for _, scope := range []string{"project", "skill"} {
		for _, operation := range []struct {
			name      string
			recursive bool
		}{{FileSlice, false}, {FileSearch, false}, {FileList, false}, {FileList, true}} {
			t.Run(fmt.Sprintf("%s/%s/recursive=%t", scope, operation.name, operation.recursive), func(t *testing.T) {
				homeDir := t.TempDir()
				root := filepath.Join(homeDir, "skills")
				if err := os.MkdirAll(root, 0o700); err != nil {
					t.Fatal(err)
				}
				runner := NewBuiltinRunner(WithHomeDir(homeDir))
				t.Cleanup(func() { _ = runner.Close() })
				args := map[string]any{"scope": scope, "path": "missing"}
				if operation.name == FileSearch {
					args["query"] = "needle"
				}
				if operation.recursive {
					args["recursive"] = true
				}
				call := Call{Name: operation.name, ProjectDirs: []string{root}, Args: resultJSON(args)}
				result := runner.Call(context.Background(), call)
				payload := decodeToolResult(t, result)
				if result.Ok || payload["ok"] != false || payload["reason"] != "path_not_found" || payload["exists"] != false || payload["detail"] == "" || payload["hint"] == "" {
					t.Fatalf("missing target lost its unavailable state: %+v", result)
				}
				stat := runner.Call(context.Background(), Call{Name: FileStat, ProjectDirs: []string{root}, Args: resultJSON(map[string]any{"scope": scope, "path": "missing"})})
				if !stat.Ok || decodeToolResult(t, stat)["exists"] != false {
					t.Fatalf("existence query should succeed: %+v", stat)
				}
				if operation.name == FileList {
					if err := os.Mkdir(filepath.Join(root, "missing"), 0o700); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(filepath.Join(root, "missing"), []byte("needle\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				result = runner.Call(context.Background(), call)
				if !result.Ok || decodeToolResult(t, result)["reason"] != nil {
					t.Fatalf("creation did not recover the same call: %+v", result)
				}
				if operation.name == FileSearch {
					if decodeToolResult(t, result)["matchCount"] != float64(1) {
						t.Fatalf("created content was not searched: %+v", result)
					}
					args["query"] = "absent-pattern"
					call.Args = resultJSON(args)
					result = runner.Call(context.Background(), call)
					payload = decodeToolResult(t, result)
					if !result.Ok || payload["matchCount"] != float64(0) || payload["reason"] != nil || payload["complete"] != true {
						t.Fatalf("empty completed search is not a missing path: %+v", result)
					}
				}
			})
		}
	}
}

func TestFileIOErrorSeparatesMissingFromExecutionFailure(t *testing.T) {
	t.Run("missing auxiliary file does not imply missing search target", func(t *testing.T) {
		root := t.TempDir()
		err := &os.PathError{Op: "open", Path: filepath.Join(root, ".gitignore"), Err: os.ErrNotExist}
		result := fileIOError(Result{}, "search_failed", root, err)
		payload := decodeToolResult(t, result)
		if result.Ok || payload["reason"] != "search_failed" || payload["exists"] != nil {
			t.Fatalf("auxiliary file failure claimed absence of the search target: %+v", result)
		}
	})
	for _, test := range []struct {
		name, reason string
		err          error
	}{
		{"missing", "path_not_found", os.ErrNotExist},
		{"permission", "read_failed", os.ErrPermission},
		{"io", "read_failed", fmt.Errorf("device I/O error")},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := fmt.Errorf("read: %w", &os.PathError{Op: "open", Path: "target", Err: test.err})
			result := fileIOError(Result{}, "read_failed", "target", err)
			payload := decodeToolResult(t, result)
			if result.Ok || payload["reason"] != test.reason || payload["detail"] != err.Error() {
				t.Fatalf("wrong failure classification: %+v", result)
			}
			if test.reason != "path_not_found" && payload["exists"] != nil {
				t.Fatalf("execution failure claimed absence: %+v", result)
			}
		})
	}
}

func TestBuiltinFileListAllowsSkillRoot(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "skills", "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", ".reserved"), []byte("hidden"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range []string{
		`{"scope":"skill","path":"."}`,
		`{"scope":"skill"}`,
	} {
		res := NewBuiltinRunner(WithHomeDir(home)).Call(context.Background(), Call{
			Name: FileList,
			Args: json.RawMessage(args),
		})
		if !res.Ok {
			t.Fatalf("list root should succeed with args %s: %+v", args, res)
		}
		payload := decodeToolResult(t, res)
		entries, ok := payload["entries"].([]any)
		if !ok || len(entries) != 1 {
			t.Fatalf("unexpected entries with args %s: %+v", args, payload)
		}
		entry, ok := entries[0].(map[string]any)
		if !ok || entry["name"] != "demo" {
			t.Fatalf("unexpected entry with args %s: %+v", args, entries[0])
		}
	}
}

func TestBuiltinFilePluginScopeIsReadOnlyAndHidesRuntimeFiles(t *testing.T) {
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins", "example")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte("id: example\nname: Example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".pudding-mcp-overrides.yaml"), []byte("secret: hidden\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(home))

	read := runner.Call(context.Background(), Call{
		Name: FileSlice,
		Args: json.RawMessage(`{"scope":"plugin","path":"example/plugin.yaml"}`),
	})
	if !read.Ok || !strings.Contains(read.Content, "Example") {
		t.Fatalf("read App manifest: %+v", read)
	}
	list := runner.Call(context.Background(), Call{
		Name: FileList,
		Args: json.RawMessage(`{"scope":"plugin","path":"example"}`),
	})
	if !list.Ok || strings.Contains(list.Content, ".pudding-mcp-overrides.yaml") {
		t.Fatalf("hidden App file leaked from list: %+v", list)
	}
	hidden := runner.Call(context.Background(), Call{
		Name: FileSlice,
		Args: json.RawMessage(`{"scope":"plugin","path":"example/.pudding-mcp-overrides.yaml"}`),
	})
	if hidden.Ok {
		t.Fatalf("hidden App file should not be readable: %+v", hidden)
	}
	search := runner.Call(context.Background(), Call{
		Name: FileSearch,
		Args: json.RawMessage(`{"scope":"plugin","path":"example","query":"hidden"}`),
	})
	if !search.Ok || strings.Contains(search.Content, ".pudding-mcp-overrides.yaml") || strings.Contains(search.Content, "secret: hidden") {
		t.Fatalf("hidden App file leaked from search: %+v", search)
	}
	write := runner.Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"plugin","path":"example/plugin.yaml","content":"changed"}`),
	})
	if write.Ok {
		t.Fatalf("App scope should be read-only: %+v", write)
	}
}

func TestBuiltinFileRejectsUnknownManagedScope(t *testing.T) {
	res := NewBuiltinRunner(WithHomeDir(t.TempDir())).Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"unknown","path":"demo/SKILL.md","content":"x"}`),
	})
	if res.Ok {
		t.Fatalf("unknown scope should fail: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "invalid_scope" {
		t.Fatalf("unexpected reason: %+v", payload)
	}
}

func TestBuiltinFileRejectsSymlinkedManagedRoot(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, "skills")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	res := NewBuiltinRunner(WithHomeDir(home)).Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"skill","path":"demo/SKILL.md","content":"outside"}`),
	})
	if res.Ok {
		t.Fatalf("symlinked skill root should fail: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(outside, "demo", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("write escaped managed root: %v", err)
	}
}

func TestBuiltinFileAllowsPluginSkillIDInGlobalScope(t *testing.T) {
	homeDir := t.TempDir()
	result := NewBuiltinRunner(WithHomeDir(homeDir)).Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"skill","path":"skill-creator/SKILL.md","content":"shadow"}`),
	})
	if !result.Ok {
		t.Fatalf("App Skill id should not reserve global Skill writes: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(homeDir, "skills", "skill-creator", "SKILL.md")); err != nil {
		t.Fatalf("global Skill file was not created: %v", err)
	}
}

func TestBuiltinFileTempScopeHidesCodeScratch(t *testing.T) {
	homeDir := t.TempDir()
	scratch := filepath.Join(homeDir, "temp", ".code", "sess_other")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "secret.txt"), []byte("private session data"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(homeDir))
	defer runner.Close()

	list := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileList,
		Args: json.RawMessage(`{"scope":"temp","path":"."}`),
	})
	if !list.Ok || strings.Contains(list.Content, ".code") {
		t.Fatalf("temp list exposed code scratch: %+v", list)
	}
	read := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileSlice,
		Args: json.RawMessage(`{"scope":"temp","path":".code/sess_other/secret.txt"}`),
	})
	if read.Ok || strings.Contains(read.Content, "private session data") {
		t.Fatalf("temp read exposed code scratch: %+v", read)
	}
}

func TestBuiltinFileSkillWritePreservesOtherFiles(t *testing.T) {
	home := t.TempDir()
	publishedDir := filepath.Join(home, "skills", "demo", "assets")
	if err := os.MkdirAll(publishedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", "demo", "SKILL.md"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publishedDir, "icon.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := NewBuiltinRunner(WithHomeDir(home)).Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"skill","path":"demo/SKILL.md","content":"new"}`),
	})
	if !res.Ok {
		t.Fatalf("write should succeed: %+v", res)
	}
	data, err := os.ReadFile(filepath.Join(home, "skills", "demo", "SKILL.md"))
	if err != nil || string(data) != "new" {
		t.Fatalf("skill should be patched directly: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", "demo", "assets", "icon.svg")); err != nil {
		t.Fatalf("existing icon should be preserved: %v", err)
	}
}

func TestBuiltinFileSkillDeleteIsDirect(t *testing.T) {
	home := t.TempDir()
	publishedDir := filepath.Join(home, "skills", "demo", "assets")
	if err := os.MkdirAll(publishedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", "demo", "SKILL.md"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publishedDir, "icon.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := NewBuiltinRunner(WithHomeDir(home)).Call(context.Background(), Call{
		Name: FileDelete,
		Args: json.RawMessage(`{"scope":"skill","path":"demo/assets/icon.svg"}`),
	})
	if !res.Ok {
		t.Fatalf("delete should succeed: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", "demo", "assets", "icon.svg")); !os.IsNotExist(err) {
		t.Fatalf("icon should be deleted directly, stat err=%v", err)
	}
}

func TestBuiltinFileSkillWriteRejectsMissingPathThroughEscapingSymlink(t *testing.T) {
	homeDir := t.TempDir()
	skillsRoot := filepath.Join(homeDir, "skills")
	outside := t.TempDir()
	if err := os.MkdirAll(skillsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(skillsRoot, "outside-link")); err != nil {
		t.Fatal(err)
	}

	result := NewBuiltinRunner(WithHomeDir(homeDir)).Call(context.Background(), Call{
		Name: FileWrite,
		Args: json.RawMessage(`{"scope":"skill","path":"outside-link/new/demo.txt","content":"escaped"}`),
	})
	if result.Ok {
		t.Fatalf("write through escaping symlink should fail: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(outside, "new", "demo.txt")); !os.IsNotExist(err) {
		t.Fatalf("write escaped the Skill root: %v", err)
	}
}

func TestBuiltinFileProjectScopeReadWrite(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(root, "dir", "note.txt")
	if err := os.WriteFile(notePath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolvedNotePath, err := filepath.EvalSymlinks(notePath)
	if err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))

	list := runner.Call(context.Background(), Call{
		Name:        FileList,
		Args:        json.RawMessage(`{"scope":"project","path":"dir"}`),
		ProjectDirs: []string{root},
	})
	if !list.Ok {
		t.Fatalf("project list should succeed: %+v", list)
	}
	listPayload := decodeToolResult(t, list)
	if listPayload["root"] != root || listPayload["relativePath"] != "dir" {
		t.Fatalf("project metadata missing: %+v", listPayload)
	}
	entries := listPayload["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["path"] != resolvedNotePath {
		t.Fatalf("project entries should use absolute paths: %+v", entries)
	}

	read := runner.Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"` + filepath.ToSlash(notePath) + `"}`),
		ProjectDirs: []string{root},
	})
	if !read.Ok {
		t.Fatalf("project read should succeed: %+v", read)
	}
	readPayload := decodeToolResult(t, read)
	if readPayload["content"] != "hello" || readPayload["path"] != resolvedNotePath {
		t.Fatalf("unexpected project read payload: %+v", readPayload)
	}

	writePath := filepath.Join(root, "nested", "created.txt")
	write := runner.Call(context.Background(), Call{
		Name:        FileWrite,
		Args:        json.RawMessage(`{"scope":"project","path":"` + filepath.ToSlash(writePath) + `","content":"created"}`),
		ProjectDirs: []string{root},
	})
	if !write.Ok {
		t.Fatalf("project write should succeed: %+v", write)
	}
	data, err := os.ReadFile(writePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "created" {
		t.Fatalf("project write content = %q", data)
	}
}

func TestBuiltinFileListReturnsEveryProjectRoot(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))

	list := runner.Call(context.Background(), Call{
		Name:        FileList,
		Args:        json.RawMessage(`{"scope":"project","path":"."}`),
		ProjectDirs: []string{firstRoot, secondRoot},
	})
	if !list.Ok {
		t.Fatalf("multi-root project list should succeed: %+v", list)
	}
	payload := decodeToolResult(t, list)
	if payload["rootCount"] != float64(2) || payload["path"] != "." {
		t.Fatalf("unexpected multi-root metadata: %+v", payload)
	}
	entries := payload["entries"].([]any)
	if len(entries) != 2 || entries[0].(map[string]any)["path"] != firstRoot || entries[1].(map[string]any)["path"] != secondRoot {
		t.Fatalf("multi-root project entries missing: %+v", entries)
	}
	roots := payload["projectRoots"].([]any)
	if len(roots) != 2 || roots[0] != firstRoot || roots[1] != secondRoot {
		t.Fatalf("multi-root project roots missing: %+v", roots)
	}
}

func TestBuiltinFileCopyFileAndDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "note.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "nested", "deep.txt"), []byte("deep"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))

	fileCopy := runner.Call(context.Background(), Call{
		Name:        FileCopy,
		Args:        json.RawMessage(`{"from":{"scope":"project","path":"src/note.txt"},"to":{"scope":"project","path":"copy/note.txt"}}`),
		ProjectDirs: []string{root},
	})
	if !fileCopy.Ok {
		t.Fatalf("file copy should succeed: %+v", fileCopy)
	}
	data, err := os.ReadFile(filepath.Join(root, "copy", "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello" {
		t.Fatalf("copied file content = %q", data)
	}

	dirWithoutRecursive := runner.Call(context.Background(), Call{
		Name:        FileCopy,
		Args:        json.RawMessage(`{"from":{"scope":"project","path":"src"},"to":{"scope":"project","path":"copy/src"}}`),
		ProjectDirs: []string{root},
	})
	if dirWithoutRecursive.Ok {
		t.Fatalf("directory copy without recursive should fail")
	}
	payload := decodeToolResult(t, dirWithoutRecursive)
	if payload["reason"] != "recursive_required" {
		t.Fatalf("unexpected recursive reason: %+v", payload)
	}

	dirCopy := runner.Call(context.Background(), Call{
		Name:        FileCopy,
		Args:        json.RawMessage(`{"from":{"scope":"project","path":"src"},"to":{"scope":"project","path":"copy/src"},"recursive":true}`),
		ProjectDirs: []string{root},
	})
	if !dirCopy.Ok {
		t.Fatalf("directory copy should succeed: %+v", dirCopy)
	}
	deep, err := os.ReadFile(filepath.Join(root, "copy", "src", "nested", "deep.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(deep) != "deep" {
		t.Fatalf("copied nested content = %q", deep)
	}
}

func TestBuiltinFileProjectRejectsOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := NewBuiltinRunner(WithHomeDir(t.TempDir())).Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"` + filepath.ToSlash(outside) + `"}`),
		ProjectDirs: []string{root},
	})
	if res.Ok {
		t.Fatalf("outside project read should fail: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "path_not_authorized" {
		t.Fatalf("unexpected reason: %+v", payload)
	}
}

func TestBuiltinFileProjectSharedTempHint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shared /tmp guidance")
	}
	root := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	t.Cleanup(func() { _ = runner.Close() })
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: FileSlice, args: map[string]any{"scope": "project", "path": "/tmp/pudding-file-hint-test.txt"}},
		{name: FileWrite, args: map[string]any{"scope": "project", "path": "/tmp/pudding-file-hint-test.txt", "content": "x"}},
	} {
		raw, _ := json.Marshal(tc.args)
		res := runner.Call(context.Background(), Call{Name: tc.name, Args: raw, ProjectDirs: []string{root}})
		if res.Ok {
			t.Fatalf("%s targeting /tmp should fail: %+v", tc.name, res)
		}
		payload := decodeToolResult(t, res)
		hint, _ := payload["hint"].(string)
		if payload["reason"] != "path_not_authorized" || !strings.Contains(hint, "scope=\"temp\"") || !strings.Contains(hint, "$TMPDIR") {
			t.Fatalf("%s expected /tmp rewrite hint, got %+v", tc.name, payload)
		}
	}
}

func TestBuiltinFileReadOnlyRootsStrictScopeAndSymlinkBoundary(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "readme.txt"), []byte("project doc"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexHome := t.TempDir()
	systemSkillDir := filepath.Join(codexHome, "skills", ".system")
	openaiDocsDir := filepath.Join(systemSkillDir, "openai-docs")
	userSkillDir := filepath.Join(codexHome, "skills", "custom")
	otherAccountSkillDir := filepath.Join(t.TempDir(), "skills", ".system", "openai-docs")
	outsideDir := t.TempDir()
	for _, dir := range []string{openaiDocsDir, userSkillDir, otherAccountSkillDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	skillFile := filepath.Join(openaiDocsDir, "SKILL.md")
	authFile := filepath.Join(codexHome, "auth.json")
	userSkillFile := filepath.Join(userSkillDir, "SKILL.md")
	otherAccountSkill := filepath.Join(otherAccountSkillDir, "SKILL.md")
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	for file, body := range map[string]string{
		skillFile:         "# openai-docs\nline two\n",
		authFile:          `{"token":"secret"}`,
		userSkillFile:     "user skill",
		otherAccountSkill: "other account",
		outsideFile:       "outside secret",
	} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	escapeFile := filepath.Join(openaiDocsDir, "escape-file.md")
	escapeDir := filepath.Join(openaiDocsDir, "escape-dir")
	danglingLink := filepath.Join(openaiDocsDir, "dangling.md")
	if err := os.Symlink(outsideFile, escapeFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, escapeDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "missing.txt"), danglingLink); err != nil {
		t.Fatal(err)
	}

	roRoots := []ReadOnlyRoot{{Root: systemSkillDir, BoundaryDir: codexHome}}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	t.Cleanup(func() { _ = runner.Close() })
	call := func(name string, args map[string]any) Result {
		raw, _ := json.Marshal(args)
		return runner.Call(context.Background(), Call{
			Name:          name,
			Args:          raw,
			ProjectDirs:   []string{project},
			ReadOnlyRoots: roRoots,
		})
	}

	// Single-root relative project reads and root listing remain untouched.
	if res := call(FileSlice, map[string]any{"scope": "project", "path": "readme.txt"}); !res.Ok {
		t.Fatalf("relative project read regressed: %+v", res)
	}
	if res := call(FileList, map[string]any{"scope": "project", "path": "."}); !res.Ok || strings.Contains(res.Content, ".system") {
		t.Fatalf("project root list should not expose read-only roots: %+v", res)
	}

	// Read-only file tools can inspect current account skills/.system directly.
	if res := call(FileSlice, map[string]any{"scope": "project", "path": skillFile}); !res.Ok || !strings.Contains(res.Content, "openai-docs") {
		t.Fatalf("file_slice on system skill failed: %+v", res)
	}
	if res := call(FileSlice, map[string]any{"scope": "project", "path": skillFile, "start": 1, "end": 10}); !res.Ok || !strings.Contains(res.Content, "line two") {
		t.Fatalf("file_slice on system skill failed: %+v", res)
	}
	if res := call(FileStat, map[string]any{"scope": "project", "path": skillFile}); !res.Ok || !strings.Contains(res.Content, `"exists":true`) {
		t.Fatalf("file_stat on system skill failed: %+v", res)
	}
	if res := call(FileSearch, map[string]any{"scope": "project", "path": systemSkillDir, "query": "line two"}); !res.Ok || !strings.Contains(res.Content, "SKILL.md") {
		t.Fatalf("file_search on system skill failed: %+v", res)
	}
	listRes := call(FileList, map[string]any{"scope": "project", "path": openaiDocsDir})
	if !listRes.Ok || !strings.Contains(listRes.Content, "SKILL.md") || strings.Contains(listRes.Content, "escape-file.md") || strings.Contains(listRes.Content, "escape-dir") || strings.Contains(listRes.Content, "dangling.md") {
		t.Fatalf("file_list should show real skill files and hide escaping symlinks: %+v", listRes)
	}
	if res := call(FileList, map[string]any{"scope": "project", "path": systemSkillDir, "recursive": true}); !res.Ok || !strings.Contains(res.Content, "SKILL.md") || strings.Contains(res.Content, "escape-file.md") {
		t.Fatalf("recursive file_list on system skills failed: %+v", res)
	}

	// Write/mutating tools must never gain write access through ReadOnlyRoots.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{FileWrite, map[string]any{"scope": "project", "path": skillFile, "content": "mutated"}},
		{FileDelete, map[string]any{"scope": "project", "path": skillFile}},
		{FileMove, map[string]any{"scope": "project", "from_path": skillFile, "to_path": filepath.Join(project, "stolen.md")}},
		{FileCopy, map[string]any{"from": map[string]any{"scope": "project", "path": skillFile}, "to": map[string]any{"scope": "project", "path": "stolen.md"}}},
	} {
		if res := call(tc.name, tc.args); res.Ok || decodeToolResult(t, res)["reason"] != "path_not_authorized" {
			t.Fatalf("%s must reject read-only system skill target: %+v", tc.name, res)
		}
	}
	patchRaw, _ := json.Marshal(map[string]any{
		"scope": "project",
		"files": []map[string]any{{"action": "edit", "path": skillFile, "hunks": []map[string]any{{"old_lines": []string{"line two"}, "new_lines": []string{"pwned"}}}}},
	})
	if _, err := runner.ApprovalDetails(context.Background(), Call{
		SessionID:     "codex",
		CallID:        "patch_skill",
		Name:          FilePatch,
		Args:          patchRaw,
		ProjectDirs:   []string{project},
		ReadOnlyRoots: roRoots,
	}); err == nil {
		t.Fatal("builtin_file_patch ApprovalDetails must reject read-only system skill target")
	}

	// Sibling files, traversal, other accounts, and symlink escapes must be rejected.
	for _, denied := range []string{
		authFile,
		userSkillFile,
		otherAccountSkill,
		filepath.Join(systemSkillDir, "..", "..", "auth.json"),
		escapeFile,
		filepath.Join(escapeDir, "secret.txt"),
	} {
		for _, name := range []string{FileSlice, FileStat} {
			res := call(name, map[string]any{"scope": "project", "path": denied})
			if res.Ok || decodeToolResult(t, res)["reason"] != "path_not_authorized" {
				t.Fatalf("%s must reject %q: %+v", name, denied, res)
			}
		}
	}

	// If an intermediate directory or .system itself is a symlink, refuse all reads.
	symlinkHome := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(symlinkHome, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outsideDir, ".system"), 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkTarget := filepath.Join(symlinkHome, "skills", ".system", "secret.md")
	if err := os.WriteFile(filepath.Join(outsideDir, ".system", "secret.md"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"scope": "project", "path": symlinkTarget})
	res := runner.Call(context.Background(), Call{
		Name:          FileSlice,
		Args:          raw,
		ProjectDirs:   []string{project},
		ReadOnlyRoots: []ReadOnlyRoot{{Root: filepath.Join(symlinkHome, "skills", ".system"), BoundaryDir: symlinkHome}},
	})
	if res.Ok || decodeToolResult(t, res)["reason"] != "path_not_authorized" {
		t.Fatalf("symlinked intermediate skills dir must be rejected: %+v", res)
	}

	// CommandBoundaryFailure redirects shell reads of built-in read-only docs to file tools.
	cmdRaw, _ := json.Marshal(map[string]any{"scope": "project", "command": "cat " + skillFile})
	risk, ok := ClassifyToolCallForProject(CommandRun, cmdRaw, []string{project})
	if !ok || len(risk.requiredProjectPaths) == 0 {
		t.Fatalf("expected outside path risk for shell cat of skill: %+v ok=%v", risk, ok)
	}
	failure, failed := CommandBoundaryFailure(Call{Name: CommandRun, Args: cmdRaw, ProjectDirs: []string{project}, ReadOnlyRoots: roRoots}, risk)
	if !failed || !strings.Contains(failure.Content, FileSlice) || strings.Contains(failure.Content, `"projectDirs"`) {
		t.Fatalf("expected file-read redirect without projectDirs suggestion, got: %s", failure.Content)
	}
}

func TestBuiltinFileProjectRequiresDirs(t *testing.T) {
	res := NewBuiltinRunner(WithHomeDir(t.TempDir())).Call(context.Background(), Call{
		Name: FileList,
		Args: json.RawMessage(`{"scope":"project","path":"."}`),
	})
	if res.Ok {
		t.Fatalf("project list without dirs should fail: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "project_dirs_required" {
		t.Fatalf("unexpected reason: %+v", payload)
	}
}

func TestBuiltinFileStatSearchAndSlice(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(root, "docs", "note.txt")
	content := strings.Join([]string{
		"first line",
		"alpha marker",
		"middle line",
		"omega marker",
		"last line",
	}, "\n")
	if err := os.WriteFile(notePath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node_modules", "pkg", "junk.txt"), []byte("marker should be skipped"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))

	stat := runner.Call(context.Background(), Call{
		Name:        FileStat,
		Args:        json.RawMessage(`{"scope":"project","path":"` + filepath.ToSlash(notePath) + `"}`),
		ProjectDirs: []string{root},
	})
	if !stat.Ok {
		t.Fatalf("stat should succeed: %+v", stat)
	}
	statPayload := decodeToolResult(t, stat)
	if statPayload["exists"] != true || statPayload["type"] != "file" {
		t.Fatalf("unexpected stat payload: %+v", statPayload)
	}

	search := runner.Call(context.Background(), Call{
		Name:        FileSearch,
		Args:        json.RawMessage(`{"scope":"project","path":".","query":"marker"}`),
		ProjectDirs: []string{root},
	})
	if !search.Ok {
		t.Fatalf("search should succeed: %+v", search)
	}
	searchPayload := decodeToolResult(t, search)
	matches := searchPayload["matches"].([]any)
	if len(matches) != 2 {
		t.Fatalf("expected 2 matches outside skipped dirs, got %+v", matches)
	}

	slice := runner.Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"docs/note.txt","start":2,"end":3}`),
		ProjectDirs: []string{root},
	})
	if !slice.Ok {
		t.Fatalf("slice should succeed: %+v", slice)
	}
	slicePayload := decodeToolResult(t, slice)
	if slicePayload["content"] != "alpha marker\nmiddle line" || slicePayload["numberedContent"] != "2: alpha marker\n3: middle line" {
		t.Fatalf("unexpected slice payload: %+v", slicePayload)
	}

	reverseTail := runner.Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"docs/note.txt","origin":"end","lines":2,"order":"reverse"}`),
		ProjectDirs: []string{root},
	})
	if !reverseTail.Ok {
		t.Fatalf("reverse tail slice should succeed: %+v", reverseTail)
	}
	tailPayload := decodeToolResult(t, reverseTail)
	if tailPayload["content"] != "last line\nomega marker" || tailPayload["numberedContent"] != "5: last line\n4: omega marker" {
		t.Fatalf("unexpected tail payload: %+v", tailPayload)
	}
}

func TestBuiltinFileSliceExplainsLineTooLargeToRender(t *testing.T) {
	home := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))
	defer runner.Close()
	tempDir := testSessionScratch(t, runner, "session")
	if err := os.WriteFile(filepath.Join(tempDir, "large.txt"), []byte(strings.Repeat("x", (128<<10)+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileSlice,
		Args: json.RawMessage(`{"scope":"temp","path":"large.txt"}`),
	})
	payload := decodeToolResult(t, res)
	if !res.Ok || payload["lines"] != float64(0) || payload["hasMore"] != true || payload["truncated"] != true ||
		payload["nextStart"] != nil || !strings.Contains(fmt.Sprint(payload["hint"]), FileSearch) {
		t.Fatalf("an oversized single line should direct the caller to search without a retry loop: %v", payload)
	}
}

func TestBuiltinFileSearchSupportsRegexGlobsAndContext(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"src/main.go":      "package main\n\nfunc RunServer() {}\n\nfunc stop() {}\n",
		"src/main_test.go": "package main\n\nfunc TestRunServer() {}\n",
		"docs/readme.md":   "RunServer is documented here\n",
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	result := runner.Call(context.Background(), Call{
		Name: FileSearch,
		Args: json.RawMessage(`{
			"scope":"project",
			"path":".",
			"query":"func\\s+runserver",
			"mode":"regex",
			"case_sensitive":false,
			"include_globs":["**/*.go"],
			"exclude_globs":["**/*_test.go"],
			"context_lines":1
		}`),
		ProjectDirs: []string{root},
	})
	if !result.Ok {
		t.Fatalf("search should succeed: %+v", result)
	}
	payload := decodeToolResult(t, result)
	matches := payload["matches"].([]any)
	if len(matches) != 1 {
		t.Fatalf("expected one filtered match, got %+v", matches)
	}
	match := matches[0].(map[string]any)
	if match["line"] != float64(3) || match["lineStart"] != float64(2) || match["lineEnd"] != float64(4) {
		t.Fatalf("unexpected match range: %+v", match)
	}
	if match["excerpt"] != "\nfunc RunServer() {}\n" {
		t.Fatalf("unexpected search excerpt: %q", match["excerpt"])
	}
	if payload["searchType"] != "regex" || payload["caseSensitive"] != false {
		t.Fatalf("unexpected search metadata: %+v", payload)
	}
}

func TestBuiltinFileSearchRejectsInvalidPatterns(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	for _, tt := range []struct {
		name   string
		args   string
		reason string
	}{
		{name: "empty query", args: `{"scope":"project","path":".","query":""}`, reason: "query_required"},
		{name: "regex", args: `{"scope":"project","path":".","query":"[","mode":"regex"}`, reason: "invalid_regex"},
		{name: "glob", args: `{"scope":"project","path":".","query":"main","include_globs":["["]}`, reason: "invalid_glob"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := runner.Call(context.Background(), Call{Name: FileSearch, Args: json.RawMessage(tt.args), ProjectDirs: []string{root}})
			if result.Ok {
				t.Fatalf("invalid pattern should fail: %+v", result)
			}
			payload := decodeToolResult(t, result)
			if payload["reason"] != tt.reason {
				t.Fatalf("reason=%v want %s", payload["reason"], tt.reason)
			}
		})
	}
}

func TestFileSearchPreservesWhitespacePatternsAndCursors(t *testing.T) {
	root := t.TempDir()
	writePatchTestFile(t, filepath.Join(root, "source.txt"), "needle\n needle\nneedle \n needle \n\tneedle\t\n  \n")
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	defer runner.Close()
	for _, tc := range []struct {
		mode, query string
		lines       []int
	}{
		{"literal", " needle", []int{2, 4}},
		{"literal", "needle ", []int{3, 4}},
		{"literal", " needle ", []int{4}},
		{"literal", "\t", []int{5}},
		{"literal", "  ", []int{6}},
		{"regex", "^needle ", []int{3}},
		{"regex", "^ needle ", []int{4}},
		{"regex", "  ", []int{6}},
	} {
		t.Run(tc.mode+"/"+fmt.Sprintf("%q", tc.query), func(t *testing.T) {
			result := runner.Call(context.Background(), Call{Name: FileSearch, ProjectDirs: []string{root}, Args: resultJSON(map[string]any{
				"scope": "project", "path": ".", "query": tc.query, "mode": tc.mode,
			})})
			fields := decodeToolResult(t, result)
			if !result.Ok || fields["query"] != tc.query {
				t.Fatalf("query was rejected or rewritten: %s", result.Content)
			}
			var lines []int
			for _, item := range fields["matches"].([]any) {
				lines = append(lines, int(item.(map[string]any)["line"].(float64)))
			}
			if !reflect.DeepEqual(lines, tc.lines) {
				t.Fatalf("matched lines %v, want %v", lines, tc.lines)
			}
		})
	}
	options := TextFileSearchOptions{Query: "needle ", MaxResults: 1}
	first, err := SearchTextFiles(context.Background(), root, options)
	if err != nil || first.NextCursor == "" || len(first.Matches) != 1 || first.Matches[0].Line != 3 {
		t.Fatalf("first whitespace page: %+v, %v", first, err)
	}
	options.Cursor = first.NextCursor
	second, err := SearchTextFiles(context.Background(), root, options)
	if err != nil || len(second.Matches) != 1 || second.Matches[0].Line != 4 || second.NextCursor != "" {
		t.Fatalf("second whitespace page: %+v, %v", second, err)
	}
	options.Query = "needle"
	_, err = SearchTextFiles(context.Background(), root, options)
	var cursorErr *TextFileSearchError
	if !errors.As(err, &cursorErr) || cursorErr.Code != "invalid_cursor" {
		t.Fatalf("cursor accepted a different whitespace query: %v", err)
	}
	files, err := SearchTextFiles(context.Background(), root, TextFileSearchOptions{Query: "  ", OutputMode: "files"})
	if err != nil || len(files.Matches) != 1 || files.Matches[0].Path != filepath.Join(root, "source.txt") {
		t.Fatalf("files-only whitespace search: %+v, %v", files, err)
	}
}

func TestBuiltinFileSearchContextLinesRangeAndRecovery(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	for _, lines := range []int{-1, 0, 5, 6, 12} {
		args, _ := json.Marshal(map[string]any{"scope": "project", "path": "main.go", "query": "main", "context_lines": lines})
		result := runner.Call(context.Background(), Call{Name: FileSearch, Args: args, ProjectDirs: []string{root}})
		if lines == 0 || lines == 5 {
			if !result.Ok {
				t.Fatalf("valid context_lines=%d rejected: %s", lines, result.Content)
			}
			continue
		}
		payload := decodeToolResult(t, result)
		detail, _ := payload["detail"].(string)
		if result.Ok || payload["reason"] != "invalid_context_lines" || !strings.Contains(detail, "between 0 and 5") || !strings.Contains(detail, "context_lines=0") || !strings.Contains(detail, "builtin_file_slice") {
			t.Fatalf("context_lines=%d must explain range and recovery: %s", lines, result.Content)
		}
	}
}

func TestBuiltinFileSliceAllowsUTF8RuneAcrossProbeBoundary(t *testing.T) {
	home := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))
	defer runner.Close()
	tempDir := testSessionScratch(t, runner, "session")
	content := strings.Repeat("a", 511) + "中\n"
	if err := os.WriteFile(filepath.Join(tempDir, "boundary.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileSlice,
		Args: json.RawMessage(`{"scope":"temp","path":"boundary.md"}`),
	})
	if !res.Ok {
		t.Fatalf("utf-8 boundary read should succeed: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["content"] != strings.TrimSuffix(content, "\n") {
		t.Fatalf("unexpected boundary content: %+v", payload)
	}
}

func TestBuiltinFileSliceTreatsTypeScriptAsTextDespiteSystemMIME(t *testing.T) {
	if err := mime.AddExtensionType(".ts", "video/mp2t"); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))
	defer runner.Close()
	tempDir := testSessionScratch(t, runner, "session")
	content := "export const value: string = \"pudding\"\n"
	if err := os.WriteFile(filepath.Join(tempDir, "example.ts"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	textResult := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileSlice,
		Args: json.RawMessage(`{"scope":"temp","path":"example.ts"}`),
	})
	if !textResult.Ok {
		t.Fatalf("TypeScript text should be readable: %+v", textResult)
	}
	if payload := decodeToolResult(t, textResult); payload["content"] != strings.TrimSuffix(content, "\n") {
		t.Fatalf("unexpected TypeScript content: %+v", payload)
	}

	for _, data := range []string{"TS\x00\x01", strings.Repeat("x", 512) + "\x00"} {
		if err := os.WriteFile(filepath.Join(tempDir, "binary.ts"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		binaryResult := runner.Call(context.Background(), Call{
			SessionID: "session", Name: FileSlice,
			Args: json.RawMessage(`{"scope":"temp","path":"binary.ts"}`),
		})
		if binaryResult.Ok || decodeToolResult(t, binaryResult)["reason"] != "binary_file" {
			t.Fatalf("binary data with a TypeScript extension should fail: %+v", binaryResult)
		}
	}
}

func TestBuiltinFileSliceTreatsUTF8SVGAsText(t *testing.T) {
	root := t.TempDir()
	content := "<svg xmlns=\"http://www.w3.org/2000/svg\">\n  <path d=\"M0 0h1v1H0z\"/>\n</svg>\n"
	if err := os.WriteFile(filepath.Join(root, "icon.svg"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "binary.svg"), []byte{'<', 's', 'v', 'g', 0, '>'}, 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))

	read := runner.Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"icon.svg"}`),
		ProjectDirs: []string{root},
	})
	if !read.Ok {
		t.Fatalf("UTF-8 SVG read should succeed: %+v", read)
	}
	if payload := decodeToolResult(t, read); payload["content"] != strings.TrimSuffix(content, "\n") {
		t.Fatalf("unexpected SVG content: %+v", payload)
	}

	slice := runner.Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"icon.svg","start":2,"end":2}`),
		ProjectDirs: []string{root},
	})
	if !slice.Ok {
		t.Fatalf("UTF-8 SVG slice should succeed: %+v", slice)
	}
	if payload := decodeToolResult(t, slice); payload["content"] != `  <path d="M0 0h1v1H0z"/>` {
		t.Fatalf("unexpected SVG slice: %+v", payload)
	}

	binary := runner.Call(context.Background(), Call{
		Name:        FileSlice,
		Args:        json.RawMessage(`{"scope":"project","path":"binary.svg"}`),
		ProjectDirs: []string{root},
	})
	if binary.Ok {
		t.Fatalf("SVG containing NUL should fail: %+v", binary)
	}
	if payload := decodeToolResult(t, binary); payload["reason"] != "binary_file" {
		t.Fatalf("unexpected binary SVG result: %+v", payload)
	}
}

func TestBuiltinFileSliceRejectsLargeAudio(t *testing.T) {
	home := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))
	defer runner.Close()
	tempDir := testSessionScratch(t, runner, "session")
	data := append([]byte{0, 1, 2, 3}, []byte(strings.Repeat("x", (128<<10)+1))...)
	if err := os.WriteFile(filepath.Join(tempDir, "large.wav"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	res := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileSlice,
		Args: json.RawMessage(`{"scope":"temp","path":"large.wav"}`),
	})
	if res.Ok {
		t.Fatalf("large binary read should fail: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "unsupported_media" || payload["recommendedTool"] != MediaRead {
		t.Fatalf("large audio should recommend media_read, got %+v", payload)
	}
}

func TestBuiltinTextReadersRejectImageWithMediaHint(t *testing.T) {
	home := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))
	defer runner.Close()
	tempDir := testSessionScratch(t, runner, "sess_img")
	imagePath := filepath.Join(tempDir, "image.png")
	imageBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0, 'I', 'E', 'N', 'D'}
	if err := os.WriteFile(imagePath, imageBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	res := runner.Call(context.Background(), Call{
		SessionID: "sess_img",
		Name:      FileSlice,
		Args:      json.RawMessage(`{"scope":"temp","path":"image.png"}`),
	})
	if res.Ok || len(res.Attachments) != 0 || len(res.ContextAttachments) != 0 {
		t.Fatalf("file slice should reject image without routing it: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "unsupported_media" || payload["recommendedTool"] != MediaRead {
		t.Fatalf("file slice should recommend media_read: %+v", payload)
	}
}

func TestBuiltinFileSearchPayloadIncludesSkippedFiles(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	runner := NewBuiltinRunner(WithHomeDir(home))
	defer runner.Close()

	writePatchTestFile(t, filepath.Join(proj, "ok.txt"), "needle\n")
	cleanRes := runner.Call(context.Background(), Call{
		Name:        FileSearch,
		ProjectDirs: []string{proj},
		Args:        resultJSON(map[string]any{"scope": "project", "path": ".", "query": "needle"}),
	})
	cleanPayload := decodeToolResult(t, cleanRes)
	if !cleanRes.Ok || cleanPayload["complete"] != true {
		t.Fatalf("clean search failed: %s", cleanRes.Content)
	}
	if _, exists := cleanPayload["skippedFiles"]; exists {
		t.Fatalf("clean search must omit skippedFiles: %+v", cleanPayload)
	}

	largeContent := strings.Repeat("// padding\n", maxFileSearchBytes/10+1)
	writePatchTestFile(t, filepath.Join(proj, "large.txt"), largeContent)
	projRes := runner.Call(context.Background(), Call{
		Name:        FileSearch,
		ProjectDirs: []string{proj},
		Args:        resultJSON(map[string]any{"scope": "project", "path": ".", "query": "needle"}),
	})
	projPayload := decodeToolResult(t, projRes)
	if !projRes.Ok || projPayload["complete"] != false {
		t.Fatalf("project search unexpected result: %s", projRes.Content)
	}
	projSkipped, _ := projPayload["skippedFiles"].(map[string]any)
	projLarge, _ := projSkipped["file_too_large"].([]any)
	// Project search results use canonical paths, even when the configured root is an alias.
	wantProjLarge, err := filepath.EvalSymlinks(filepath.Join(proj, "large.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(projLarge, []any{wantProjLarge}) {
		t.Fatalf("expected project skippedFiles %q, got %+v", wantProjLarge, projPayload["skippedFiles"])
	}

	tempDir := testSessionScratch(t, runner, "session")
	writePatchTestFile(t, filepath.Join(tempDir, "sub", "large.txt"), largeContent)
	writePatchTestFile(t, filepath.Join(tempDir, "sub", "ok.txt"), "needle\n")
	tempRes := runner.Call(context.Background(), Call{
		SessionID: "session", Name: FileSearch,
		Args: resultJSON(map[string]any{"scope": "temp", "path": "sub", "query": "needle"}),
	})
	tempPayload := decodeToolResult(t, tempRes)
	if !tempRes.Ok || tempPayload["complete"] != false {
		t.Fatalf("temp search unexpected result: %s", tempRes.Content)
	}
	tempSkipped, _ := tempPayload["skippedFiles"].(map[string]any)
	tempLarge, _ := tempSkipped["file_too_large"].([]any)
	if !reflect.DeepEqual(tempLarge, []any{"sub/large.txt"}) {
		t.Fatalf("expected relative temp skippedFiles [sub/large.txt], got %+v", tempPayload["skippedFiles"])
	}
	tempMatches, _ := tempPayload["matches"].([]any)
	if len(tempMatches) != 1 || tempMatches[0].(map[string]any)["path"] != "sub/ok.txt" {
		t.Fatalf("expected relative temp match sub/ok.txt, got %+v", tempMatches)
	}
}
