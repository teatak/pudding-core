package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMCPListPreviewPreservesRecordsAndMetadata(t *testing.T) {
	items := make([]string, 80)
	for i := range items {
		items[i] = fmt.Sprintf("%d %s", i, strings.Repeat("中文<&>", 12))
	}
	raw := jsonString(map[string]any{"ok": true, "entries": items, "nextCursor": "opaque", "truncated": true, "warnings": []string{"limited"}})
	result := Result{Ok: true, SummaryKind: SummaryReturnedItems, SummaryCount: len(items), Content: raw}
	ref := ResultReference{TurnID: "turn", CallID: "call"}
	view := MCPListPreview(result, ref)
	var page struct {
		Ref        ResultReference `json:"result_ref"`
		Entries    []string
		Warnings   []string
		NextCursor string
		Truncated  bool
	}
	if len(view) > ModelPreviewBytes || json.Unmarshal([]byte(view), &page) != nil || page.Ref != ref || page.NextCursor != "opaque" || !page.Truncated || !reflect.DeepEqual(page.Warnings, []string{"limited"}) || len(page.Entries) == 0 || len(page.Entries) >= len(items) || !reflect.DeepEqual(page.Entries, items[:len(page.Entries)]) {
		t.Fatalf("lost metadata or split an entry in %d bytes", len(view))
	}
	if MCPListPreview(result, ResultReference{}) != raw {
		t.Fatal("shortened without a reference")
	}
	result.Ok = false
	if MCPListPreview(result, ref) != raw {
		t.Fatal("shortened execution failure")
	}
	result.Ok = true
	result.MCPResult = json.RawMessage(`{"content":[{"type":"text","text":"raw"}]}`)
	if MCPListPreview(result, ref) != raw {
		t.Fatal("changed native MCP envelope")
	}
}

func TestModelSearchNumbersCanonicalContextWithoutDuplicatingText(t *testing.T) {
	base := t.TempDir()
	realBase := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realBase, "project"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkedBase := filepath.Join(base, "linked")
	if err := os.Symlink(realBase, linkedBase); err != nil {
		t.Fatal(err)
	}
	// Exercise an aliased ancestor on every platform, including /var versus
	// /private/var on macOS. The projection must preserve canonical positions.
	root := filepath.Join(linkedBase, "project")
	path := filepath.Join(root, "context.txt")
	if err := os.WriteFile(path, []byte("\r\n before\r\nneedle\r\n\r\n末尾\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, contextLines := range []int{0, 2} {
		result := NewBuiltinRunner().Call(context.Background(), Call{
			SessionID: "search_projection", Name: FileSearch, ProjectDirs: []string{root},
			Args: resultJSON(map[string]any{"scope": "project", "path": path, "query": "needle", "context_lines": contextLines}),
		})
		if !result.Ok {
			t.Fatalf("search failed: %s", result.Content)
		}
		for _, canRead := range []bool{true, false} {
			got := ModelResultContent(FileSearch, true, result.Content, "t1", "c1", canRead)
			fields := decodeToolResult(t, Result{Content: got})
			match := fields["matches"].([]any)[0].(map[string]any)
			want := "3: needle"
			if contextLines == 2 {
				want = "1: \n2:  before\n3: needle\n4: \n5: 末尾"
			}
			if match["numberedExcerpt"] != want || match["line"] != float64(3) || match["truncated"] != false || fields["matchCount"] != float64(1) {
				t.Fatalf("numbered context lost source coordinates: %s", got)
			}
			if _, exists := match["text"]; exists {
				t.Fatalf("numbered context duplicated match text: %s", got)
			}
			if _, exists := match["excerpt"]; exists {
				t.Fatalf("numbered context duplicated excerpt: %s", got)
			}
			canonicalFields := decodeToolResult(t, result)
			canonical := canonicalFields["matches"].([]any)[0].(map[string]any)
			for _, key := range []string{"path", "line", "lineStart", "lineEnd", "truncated"} {
				if match[key] != canonical[key] {
					t.Fatalf("projection changed canonical match %s: got=%v want=%v", key, match[key], canonical[key])
				}
			}
			for _, key := range []string{"scope", "path", "root", "relativePath"} {
				if fields[key] != canonicalFields[key] {
					t.Fatalf("projection changed canonical search %s: got=%v want=%v", key, fields[key], canonicalFields[key])
				}
			}
			if canonical["text"] != "needle" || canonical["excerpt"] == nil || canonical["numberedExcerpt"] != nil {
				t.Fatal("model projection changed canonical search content")
			}
		}
	}
	longLine := "needle" + strings.Repeat("界", 600)
	if err := os.WriteFile(path, []byte(longLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := NewBuiltinRunner().Call(context.Background(), Call{
		SessionID: "search_projection", Name: FileSearch, ProjectDirs: []string{root},
		Args: resultJSON(map[string]any{"scope": "project", "path": path, "query": "needle"}),
	})
	if !result.Ok {
		t.Fatalf("long line search failed: %s", result.Content)
	}
	fields := decodeToolResult(t, Result{Content: ModelResultContent(FileSearch, true, result.Content, "t1", "c1", true)})
	match := fields["matches"].([]any)[0].(map[string]any)
	excerpt, _ := truncateSearchLine(longLine, maxFileSearchExcerptLineChars)
	if match["numberedExcerpt"] != "1: "+excerpt || match["truncated"] != true || match["text"] != nil {
		t.Fatalf("truncated search line lost evidence or marker: %+v", match)
	}
}

func TestModelSearchRequiresValidCoordinatesBeforeNumbering(t *testing.T) {
	for _, source := range []string{
		`{"line":2,"lineStart":0,"lineEnd":2,"text":"hit","excerpt":"before\nhit"}`,
		`{"line":2,"lineStart":1,"lineEnd":3,"text":"hit","excerpt":"before\nhit"}`,
		`{"line":3,"lineStart":1,"lineEnd":2,"text":"hit","excerpt":"before\nhit"}`,
		`{"line":2,"lineStart":1,"lineEnd":2,"text":"hit","excerpt":null}`,
	} {
		original := `{"matches":[` + source + `]}`
		got := ModelResultContent(FileSearch, true, original, "t1", "c1", true)
		match := decodeToolResult(t, Result{Content: got})["matches"].([]any)[0].(map[string]any)
		if match["numberedExcerpt"] != nil || match["text"] != "hit" || !strings.Contains(got, `"excerpt"`) {
			t.Fatalf("invalid coordinates invented or discarded source: %s", got)
		}
	}
}

func TestModelResultFileSliceHasOneExactBody(t *testing.T) {
	for _, numbered := range []string{"2: 中文\n3:  縮进", "3:  縮进\n2: 中文", ""} {
		original := jsonString(map[string]any{"content": "duplicate", "numberedContent": numbered, "start": 2, "end": 3, "truncated": true})
		got := ModelResultContent(FileSlice, true, original, "t1", "c1", true)
		var fields map[string]any
		if err := json.Unmarshal([]byte(got), &fields); err != nil {
			t.Fatal(err)
		}
		if _, exists := fields["content"]; exists || fields["numberedContent"] != numbered || fields["truncated"] != true {
			t.Fatalf("deduplicated slice lost source/metadata: %s", got)
		}
		if got != ModelResultContent(FileSlice, true, original, "t1", "c1", true) {
			t.Fatal("model projection is not deterministic")
		}
	}
	for _, original := range []string{`{"content":"keep","numberedContent":null}`, `{"content":"keep"}`, "not JSON"} {
		if got := ModelResultContent(FileSlice, false, original, "t1", "c1", true); !strings.Contains(got, "keep") && original != "not JSON" {
			t.Fatalf("invalid numbered body removed original: %s", got)
		}
	}
}

func TestLargeModelFileSliceKeepsSourceCoordinates(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat(strings.Repeat("x", 1024)+"\n", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, order := range []string{"natural", "reverse"} {
		result := NewBuiltinRunner().Call(context.Background(), Call{
			SessionID: "slice_projection", Name: FileSlice, ProjectDirs: []string{root},
			Args: resultJSON(map[string]any{"scope": "project", "path": path, "start": 10, "end": 99, "order": order, "include_hash": true}),
		})
		if !result.Ok {
			t.Fatalf("large slice failed: %s", result.Content)
		}
		canonical := decodeToolResult(t, result)
		got := ModelResultContent(FileSlice, true, result.Content, "slice-turn", "slice-call", true)
		fields := decodeToolResult(t, Result{Content: got})
		if fields["preview_only"] != true || fields["truncated"] != true {
			t.Fatalf("large producer-truncated slice did not retain both preview markers: %s", got)
		}
		for _, key := range []string{"scope", "path", "root", "relativePath", "start", "end", "lines", "origin", "order", "contentHash", "hasMore", "nextStart", "nextEnd"} {
			if fields[key] != canonical[key] {
				t.Fatalf("%s preview lost source coordinate %s: got=%v want=%v", order, key, fields[key], canonical[key])
			}
		}
		ref := fields["result_ref"].(map[string]any)
		if ref["turn_id"] != "slice-turn" || ref["call_id"] != "slice-call" {
			t.Fatalf("slice preview cannot read its canonical source: %+v", ref)
		}
		if fields["content"] != nil || fields["numberedContent"] != nil || utf8.RuneCountInString(fields["head"].(string)) != modelResultHeadChars || utf8.RuneCountInString(fields["tail"].(string)) != modelResultTailChars {
			t.Fatal("slice preview duplicated the source body or lost bounded excerpts")
		}
	}
}

func TestModelSearchPreviewKeepsSavedCountsAndReference(t *testing.T) {
	var matches []map[string]any
	for i := 0; i < 35; i++ {
		matches = append(matches, map[string]any{"path": "demo.go", "line": i + 1, "text": fmt.Sprintf("line %d", i), "excerpt": fmt.Sprintf("line %d", i)})
	}
	original := jsonString(map[string]any{"matches": matches, "matchCount": 35, "resultsCapped": true})
	for _, canRead := range []bool{true, false} {
		got := ModelResultContent(FileSearch, true, original, "t1", "c1", canRead)
		fields := decodeToolResult(t, Result{Content: got})
		items := fields["matches"].([]any)
		wantCount := 35
		if canRead {
			wantCount = modelSearchMaxMatches
			if fields["preview_only"] != true || fields["result_ref"].(map[string]any)["call_id"] != "c1" {
				t.Fatalf("missing readback reference: %s", got)
			}
		}
		if len(items) != wantCount || fields["matchCount"] != float64(35) || fields["resultsCapped"] != true {
			t.Fatalf("search changed original counts or incorrectly limited: %s", got)
		}
		if _, duplicate := items[0].(map[string]any)["excerpt"]; duplicate {
			t.Fatal("duplicate search snippet retained")
		}
	}
	// Different excerpts contain additional evidence; do not remove them.
	source := `{"matches":[{"text":"hit","excerpt":"before\nhit\nafter"}]}`
	if got := ModelResultContent(FileSearch, true, source, "t1", "c1", true); !strings.Contains(got, "before") {
		t.Fatalf("explicit search context lost: %s", got)
	}
}

func TestLargeModelResultIsBoundedAndPreservesFailure(t *testing.T) {
	original := jsonString(map[string]any{
		"ok": false, "exitCode": 2, "reason": "non_zero_exit", "verificationStatus": "failed",
		"stdoutTruncated": true, "stdout": strings.Repeat("开头日志🙂\n", 9000), "stderr": "last-error",
	})
	got := ModelResultContent(CommandRun, false, original, "t1", "c1", true)
	fields := decodeToolResult(t, Result{Content: got})
	if fields["ok"] != false || fields["exitCode"] != float64(2) || fields["verificationStatus"] != "failed" || fields["stdoutTruncated"] != true || fields["preview_only"] != true {
		t.Fatalf("failure/producer truncation metadata lost: %s", got)
	}
	stdout := fields["stdout"].(map[string]any)
	stderr := fields["stderr"].(map[string]any)
	if !utf8.ValidString(got) || utf8.RuneCountInString(stdout["head"].(string)) > modelResultHeadChars/2 || utf8.RuneCountInString(stdout["tail"].(string)) > modelResultTailChars/2 || stdout["omitted_chars"].(float64) <= 0 || stderr["head"] != "last-error" || fields["head"] != nil || fields["tail"] != nil {
		t.Fatal("invalid preview boundaries")
	}
	if len(got) >= len(original)/2 {
		t.Fatalf("large result did not shrink: %d -> %d", len(original), len(got))
	}
	if ModelResultContent(CommandRun, false, original, "t1", "c1", false) != original || ModelResultContent(CommandRun, false, original, "", "c1", true) != original {
		t.Fatal("shortened result without an available canonical reader")
	}
	if ModelResultContent(HistoryGetMessage, true, original, "t1", "c1", true) != original {
		t.Fatal("explicit history read was recursively shortened")
	}
	if got := ModelResultContent(SkillRead, true, original, "t1", "c1", true); strings.Contains(got, "preview_only") {
		t.Fatal("skill instructions were shortened")
	}
}

func TestLargeCommandPreviewPreservesExecutionFactsAndEachStream(t *testing.T) {
	for _, stderr := range []string{"", "short linker error", strings.Repeat("stderr 中文🙂\\\"\n", 3000)} {
		canonical := map[string]any{
			"ok": true, "exitCode": -1, "signal": "terminated", "error": "signal: terminated", "reason": "non_zero_exit",
			"execution": "sandbox", "sandboxKind": "macos-seatbelt", "sandboxDenied": false, "shell": "sh", "durationMs": 123,
			"timedOut": false, "cancelled": false, "stdoutTruncated": true, "stderrTruncated": false,
			"command": "go test", "cwd": "/project", "verificationKind": "test", "verificationStatus": "failed",
			"stdout": strings.Repeat("stdout 中文🙂\\\"\n", 3000), "stderr": stderr,
		}
		original := jsonString(canonical)
		preview := ModelResultContent(CommandRun, true, original, "turn", "call", true)
		fields := decodeToolResult(t, Result{Content: preview})
		for key, value := range canonical {
			if key == "stdout" || key == "stderr" {
				stream := fields[key].(map[string]any)
				head, tail := stream["head"].(string), stream["tail"].(string)
				text := value.(string)
				if !strings.HasPrefix(text, head) || !strings.HasSuffix(text, tail) || int(stream["chars"].(float64)) != utf8.RuneCountInString(text) || int(stream["omitted_chars"].(float64)) != utf8.RuneCountInString(text)-utf8.RuneCountInString(head)-utf8.RuneCountInString(tail) {
					t.Fatalf("%s preview lost stream boundaries: %s", key, preview)
				}
				if key == "stderr" && len(stderr) < 100 && (head != stderr || tail != "" || stream["omitted_chars"] != float64(0)) {
					t.Fatalf("short stderr should be complete: %s", preview)
				}
				continue
			}
			if string(resultJSON(fields[key])) != string(resultJSON(value)) {
				t.Fatalf("lost %s: %s", key, preview)
			}
		}
		if fields["preview_only"] != true || fields["result_ref"].(map[string]any)["call_id"] != "call" || utf8.RuneCountInString(preview) > modelResultMaxChars {
			t.Fatalf("command preview lost readback or exceeded budget: %s", preview)
		}
	}
}

func TestLargeModelResultKeepsArgumentAndRecoveryDiagnostics(t *testing.T) {
	diagnostics := map[string]any{
		"ok": false, "reason": "invalid_arguments", "errorKind": "path_required",
		"field": "files[0].path", "expected": "non-empty string", "offset": 18, "receivedBytes": 40000,
		"detail": "patch file path is required", "hint": "Set a project file path and retry.",
		"metric": "destination_file_bytes", "actual": 600000, "limit": 524288, "unit": "bytes",
		"allowedScopes": []string{"project"}, "projectRoots": []string{"/project"},
		"truncated": true, "padding": strings.Repeat("x", 20000),
		"recovery": map[string]any{
			"path": "notes.txt", "hunk": 1, "startLine": 37, "fileLineCount": 81,
			"exactMatchCount": 1, "candidates": []map[string]any{{"startLine": 36, "context": strings.Repeat("z", 20000)}}, "context": strings.Repeat("y", 20000),
		},
	}
	got := ModelResultContent(FilePatch, false, jsonString(diagnostics), "t1", "c1", true)
	fields := decodeToolResult(t, Result{Content: got})
	for _, key := range []string{"reason", "errorKind", "field", "expected", "offset", "receivedBytes", "detail", "hint", "metric", "actual", "limit", "unit", "allowedScopes", "projectRoots", "truncated"} {
		if string(resultJSON(fields[key])) != string(resultJSON(diagnostics[key])) {
			t.Fatalf("preview discarded %s: %s", key, got)
		}
	}
	recovery := fields["recovery"].(map[string]any)
	if recovery["path"] != "notes.txt" || recovery["exactMatchCount"] != float64(1) || string(resultJSON(recovery["candidates"])) != `[{"startLine":36}]` || recovery["context"] != nil {
		t.Fatalf("preview discarded candidate coordinates or kept oversized context: %s", got)
	}
	if fields["preview_only"] != true || fields["result_ref"].(map[string]any)["call_id"] != "c1" {
		t.Fatalf("preview lost canonical readback: %s", got)
	}
}

func TestLargePatchPreviewKeepsReadableCandidateContext(t *testing.T) {
	context := []map[string]any{{"line": 35, "text": "before"}, {"line": 36, "text": "old"}, {"line": 37, "text": "after"}}
	original := jsonString(map[string]any{
		"ok": false, "reason": "hunk_lines_mismatch", "detail": "wrong coordinates", "padding": strings.Repeat("x", 20000),
		"recovery": map[string]any{"path": "notes.txt", "hunk": 1, "startLine": 1, "exactMatchCount": 1, "candidates": []map[string]any{{"startLine": 36, "context": context}}},
	})
	preview := ModelResultContent(FilePatch, false, original, "turn", "call", true)
	fields := decodeToolResult(t, Result{Content: preview})
	recovery := fields["recovery"].(map[string]any)
	candidate := recovery["candidates"].([]any)[0].(map[string]any)
	if string(resultJSON(candidate["context"])) != string(resultJSON(context)) || candidate["startLine"] != float64(36) || fields["head"] != nil || fields["tail"] != nil || len(preview) > modelResultMaxChars {
		t.Fatalf("structured patch preview lost context or duplicated raw JSON: %s", preview)
	}
}

func TestLargeAppliedPatchPreviewKeepsFileRanges(t *testing.T) {
	root := t.TempDir()
	runner := NewBuiltinRunner()
	defer runner.Close()
	old, next := make([]string, 1200), make([]string, 1200)
	for i := range old {
		old[i] = fmt.Sprintf("original %d", i)
		next[i] = old[i]
		if i%2 == 0 {
			next[i] = fmt.Sprintf("changed %d", i)
		}
	}
	writeCommandTestFile(t, root, "large.txt", strings.Join(old, "\n")+"\n")
	result := patchTestCall(runner, "preview", root, FilePatch, map[string]any{
		"scope": "project", "files": []map[string]any{{"path": "large.txt", "action": "edit", "hunks": []map[string]any{{"start_line": 1, "old_lines": old, "new_lines": next}}}},
	})
	if !result.Ok {
		t.Fatalf("patch failed: %s", result.Content)
	}
	canonical := decodeToolResult(t, result)
	preview := ModelResultContent(FilePatch, true, result.Content, "turn", "call", true)
	fields := decodeToolResult(t, Result{Content: preview})
	files, _ := fields["files"].([]any)
	if fields["preview_only"] != true || fields["status"] != "applied" || len(files) != 1 {
		t.Fatalf("applied patch preview lost structured file feedback: %.500s", preview)
	}
	file := files[0].(map[string]any)
	ranges := file["lineRanges"].([]any)
	allRanges := canonical["files"].([]any)[0].(map[string]any)["lineRanges"].([]any)
	if file["path"] != "large.txt" || file["lineRangesTruncated"] != true || len(ranges) == 0 || len(ranges) >= len(allRanges) || string(resultJSON(ranges)) != string(resultJSON(allRanges[:len(ranges)])) {
		t.Fatalf("ranges must be an explicitly truncated prefix of post-patch coordinates: %s", preview)
	}
	if fields["head"] != nil || fields["tail"] != nil || utf8.RuneCountInString(preview) > modelResultMaxChars {
		t.Fatalf("patch preview is not structured and bounded: %s", preview)
	}
}

func TestAppliedPatchPreviewBoundsFileMetadataWithoutTruncatingPaths(t *testing.T) {
	files := make([]patchFileView, patchMaxFiles)
	for i := range files {
		files[i] = patchFileView{Path: strings.Repeat("界", 800) + fmt.Sprintf("%d.txt", i), Operation: "update", Additions: 1, Deletions: 1, LineRanges: []patchLineRange{{StartLine: 2, LineCount: 1}}}
	}
	canonical := jsonString(map[string]any{"ok": true, "status": "applied", "files": files, "fileCount": len(files)})
	preview := ModelResultContent(FilePatch, true, canonical, "turn", "call", true)
	fields := decodeToolResult(t, Result{Content: preview})
	shown := fields["files"].([]any)
	if len(shown) == 0 || len(shown) >= len(files) || fields["shown_files"] != float64(len(shown)) || fields["fileCount"] != float64(len(files)) || utf8.RuneCountInString(preview) > modelResultMaxChars {
		t.Fatalf("file preview lacks bounded, explicit counts: %s", preview)
	}
	for i, item := range shown {
		file := item.(map[string]any)
		if file["path"] != files[i].Path || file["lineRangesTruncated"] != true {
			t.Fatalf("file identity or truncation marker lost: %+v", file)
		}
	}
	if ModelResultContent(FilePatch, true, canonical, "turn", "call", false) != canonical {
		t.Fatal("patch preview requires an available canonical reader")
	}
}

func TestModelPreviewPreservesToolResultMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]any
	}{
		{FileSlice, map[string]any{"contentHash": patchContentHash([]byte("body"))}},
		{CommandRun, map[string]any{"processID": "proc_1", "running": true, "yielded": true, "nextOffset": float64(10)}},
		{CodeDiagnostics, map[string]any{"checkedPaths": []any{"View.tsx"}, "unsupportedPaths": []any{"styles.css"}}},
	} {
		fields := map[string]any{"ok": true, "content": strings.Repeat("long body\n", 10000)}
		for key, value := range tc.metadata {
			fields[key] = value
		}
		got := ModelResultContent(tc.name, true, jsonString(fields), "turn", "call", true)
		preview := decodeToolResult(t, Result{Content: got})
		for key, value := range tc.metadata {
			if !reflect.DeepEqual(preview[key], value) {
				t.Fatalf("lost %s: %s", key, got)
			}
		}
	}
}
