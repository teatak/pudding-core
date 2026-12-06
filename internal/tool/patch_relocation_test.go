package tool

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFilePatchRelocation(t *testing.T) {
	enabled, disabled := true, false
	for _, tc := range []struct {
		name, original string
		start          int
		old, next      []string
		relocate       *bool
		want, reason   string
		actual         int
	}{
		{name: "strict stale line", relocate: &disabled, original: "head\nold\ntail\n", start: 3, old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "explicit relocation", original: "head\nold\ntail\n", start: 3, old: []string{"old"}, next: []string{"new"}, relocate: &enabled, want: "head\nnew\ntail\n", actual: 2},
		{name: "content only", original: "head\nold\ntail\n", old: []string{"old"}, next: []string{"new"}, want: "head\nnew\ntail\n", actual: 2},
		{name: "content only first line", original: "old\n", old: []string{"old"}, next: []string{"new"}, want: "new\n", actual: 1},
		{name: "content only ambiguous at first line", original: "old\nold\n", old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "content only missing", original: "other\n", old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "content only empty file", original: "", old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "content only CRLF and EOF", original: "head\r\nold\r\ntail", old: []string{"old", "tail"}, next: []string{"new"}, want: "head\r\nnew", actual: 2},
		{name: "anchored insertion", original: "head\nanchor\n", old: []string{"anchor"}, next: []string{"new", "anchor"}, want: "head\nnew\nanchor\n", actual: 2},
		{name: "strict exact coordinate", original: "old\nold\n", start: 2, old: []string{"old"}, next: []string{"new"}, relocate: &disabled, want: "old\nnew\n"},
		{name: "unique exact block", original: "head\nold\ntail\n", start: 3, old: []string{"old"}, next: []string{"new"}, want: "head\nnew\ntail\n", actual: 2},
		{name: "out of range CRLF and EOF", original: "head\r\nold\r\ntail", start: 20, old: []string{"old", "tail"}, next: []string{"new"}, want: "head\r\nnew", actual: 2},
		{name: "ambiguous block", original: "old\nhead\nold\n", start: 2, old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "omitted tabs on unique single line", original: "other()\r\n\t\tcall(old)", old: []string{"call(old)"}, next: []string{"call(new)"}, want: "other()\r\n\t\tcall(new)", actual: 2},
		{name: "omitted tabs at verified line", original: "head\n\told\n", start: 2, old: []string{"old"}, next: []string{"new"}, want: "head\n\tnew\n"},
		{name: "omitted tabs at wrong line", original: "head\n\told\n", start: 1, old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "strict missing tab", original: "head\n\told\n", start: 2, relocate: &disabled, old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "tab and unindented duplicate", original: "old\n\told\n", old: []string{"old"}, next: []string{"new"}, reason: "hunk_ambiguous_indentation"},
		{name: "never relocate to unindented duplicate", original: "old\n\told\n", start: 2, old: []string{"old"}, next: []string{"new"}, reason: "hunk_ambiguous_indentation"},
		{name: "tab and space duplicate", original: "\told\n  old\n", old: []string{"old"}, next: []string{"new"}, reason: "hunk_ambiguous_indentation"},
		{name: "different tab depths", original: "\told\n\t\told\n", old: []string{"old"}, next: []string{"new"}, reason: "hunk_ambiguous_indentation"},
		{name: "partial tab prefix on both sides", original: "\t\told\n", old: []string{"\told"}, next: []string{"\tnew"}, want: "\t\tnew\n", actual: 1},
		{name: "partial tab prefix could select outer block", original: "\told\n\t\told\n", old: []string{"\told"}, next: []string{"\tnew"}, reason: "hunk_ambiguous_indentation"},
		{name: "explicit indentation change stays exact", original: "\told\n", old: []string{"old"}, next: []string{"\tnew"}, reason: "hunk_lines_mismatch"},
		{name: "exact context selects the intended duplicate", original: "left\n\told\nright\n\told\n", old: []string{"right", "\told"}, next: []string{"right", "\tnew"}, want: "left\n\told\nright\n\tnew\n", actual: 3},
		{name: "mixed indentation stays exact", original: "\t old\n", old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "inner whitespace stays exact", original: "\tcall( old )\n", old: []string{"call(old)"}, next: []string{"call(new)"}, reason: "hunk_lines_mismatch"},
		{name: "multiline replacement stays exact", original: "\told\n", old: []string{"old"}, next: []string{"first", "second"}, reason: "hunk_lines_mismatch"},
		{name: "no fuzzy whitespace", original: "head\n old\n", start: 1, old: []string{"old"}, next: []string{"new"}, reason: "hunk_lines_mismatch"},
		{name: "empty insertion cannot relocate", original: "head\n", start: 20, old: []string{}, next: []string{"new"}, reason: "hunk_line_out_of_range"},
		{name: "positioned duplicate still valid", original: "old\nold\n", start: 2, old: []string{"old"}, next: []string{"new"}, want: "old\nnew\n"},
		{name: "delete unique block", original: "head\nold\ntail\n", start: 1, old: []string{"old"}, next: []string{}, want: "head\ntail\n", actual: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "note.txt")
			writePatchTestFile(t, path, tc.original)
			runner := NewBuiltinRunner()
			defer runner.Close()
			hunk := map[string]any{"old_lines": tc.old, "new_lines": tc.next}
			if tc.start != 0 {
				hunk["start_line"] = tc.start
			}
			if tc.relocate != nil {
				hunk["relocate"] = *tc.relocate
			}
			result := patchTestCall(runner, "relocation", root, FilePatch, map[string]any{"scope": "project", "files": []map[string]any{{"path": "note.txt", "action": "edit", "hunks": []map[string]any{hunk}}}})
			if tc.reason != "" {
				if result.Ok || decodeToolResult(t, result)["reason"] != tc.reason {
					t.Fatalf("unexpected failure: %s", result.Content)
				}
				if got := readPatchTestFile(t, path); got != tc.original {
					t.Fatalf("failed patch changed file: %q", got)
				}
				return
			}
			if !result.Ok || readPatchTestFile(t, path) != tc.want {
				t.Fatalf("patch failed or wrong content: %s", result.Content)
			}
			moves := decodePatchPayload(t, result).Files[0].Relocations
			var want []patchHunkRelocation
			if tc.actual != 0 {
				want = []patchHunkRelocation{{Hunk: 1, RequestedStartLine: tc.start, StartLine: tc.actual}}
			}
			if !slices.Equal(moves, want) {
				t.Fatalf("relocations=%+v want=%+v", moves, want)
			}
			if tc.start == 0 && strings.Contains(result.Content, "requestedStartLine") {
				t.Fatalf("content-only match invented a requested coordinate: %s", result.Content)
			}
		})
	}
}

func TestFilePatchRelocationAfterEarlierDeletion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "page.html")
	writePatchTestFile(t, path, "style\nbody\n<g>\nold\n</g>\n")
	runner := NewBuiltinRunner()
	defer runner.Close()
	patch := func(hunks ...map[string]any) Result {
		return patchTestCall(runner, "relocation", root, FilePatch, map[string]any{"scope": "project", "files": []map[string]any{{"path": "page.html", "action": "edit", "hunks": hunks}}})
	}
	first := patch(map[string]any{"start_line": 1, "old_lines": []string{"style"}, "new_lines": []string{}})
	if !first.Ok {
		t.Fatal(first.Content)
	}
	// Reuse the old position, as in the reported HTML task. A second hunk inserts
	// ahead of the target; both hunks must still resolve against the pre-patch file.
	result := patch(map[string]any{"start_line": 3, "old_lines": []string{"<g>", "old", "</g>"}, "new_lines": []string{"<g>", "new", "</g>"}}, map[string]any{"start_line": 1, "old_lines": []string{}, "new_lines": []string{"inserted"}})
	if !result.Ok || readPatchTestFile(t, path) != "inserted\nbody\n<g>\nnew\n</g>\n" {
		t.Fatalf("stale coordinates not recovered: %s", result.Content)
	}
	payload := decodePatchPayload(t, result)
	if !slices.Equal(payload.Files[0].Relocations, []patchHunkRelocation{{Hunk: 1, RequestedStartLine: 3, StartLine: 2}}) {
		t.Fatalf("wrong pre-patch relocation: %+v", payload)
	}
	if !slices.Equal(payload.Files[0].LineRanges, []patchLineRange{{StartLine: 1, LineCount: 1}, {StartLine: 4, LineCount: 1}}) {
		t.Fatalf("wrong post-patch ranges: %+v", payload)
	}
}

func TestFilePatchRelocationOverlapRejectsWholeBatch(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "note.txt")
	other := filepath.Join(root, "other.txt")
	writePatchTestFile(t, path, "head\nold\ntail\n")
	writePatchTestFile(t, other, "untouched\n")
	runner := NewBuiltinRunner()
	defer runner.Close()
	result := patchTestCall(runner, "relocation", root, FilePatch, map[string]any{"scope": "project", "files": []map[string]any{
		{"path": "other.txt", "action": "replace", "expected_hash": patchContentHash([]byte("untouched\n")), "content": "changed\n"},
		{"path": "note.txt", "action": "edit", "hunks": []map[string]any{
			{"old_lines": []string{"old", "tail"}, "new_lines": []string{"new"}},
			{"start_line": 3, "old_lines": []string{"tail"}, "new_lines": []string{"end"}},
		}},
	}})
	if result.Ok || decodeToolResult(t, result)["reason"] != "hunk_overlap" {
		t.Fatalf("overlap accepted: %s", result.Content)
	}
	if readPatchTestFile(t, path) != "head\nold\ntail\n" || readPatchTestFile(t, other) != "untouched\n" {
		t.Fatal("failed batch wrote files")
	}
}

func TestFilePatchRelocationKeepsApprovalSnapshot(t *testing.T) {
	for name, startLine := range map[string]int{"stale coordinate": 1, "content only": 0} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "note.txt")
			writePatchTestFile(t, path, "head\nold\n")
			runner := NewBuiltinRunner()
			defer runner.Close()
			hunk := map[string]any{"old_lines": []string{"old"}, "new_lines": []string{"new"}}
			if startLine != 0 {
				hunk["start_line"] = startLine
			}
			args, err := json.Marshal(map[string]any{"scope": "project", "files": []map[string]any{{"path": "note.txt", "action": "edit", "hunks": []map[string]any{hunk}}}})
			if err != nil {
				t.Fatal(err)
			}
			call := Call{SessionID: "relocation", TurnID: "turn", CallID: "call", Name: FilePatch, Args: args, ProjectDirs: []string{root}}
			details, err := runner.ApprovalDetails(context.Background(), call)
			if err != nil {
				t.Fatal(err)
			}
			files := details["files"].([]patchFileView)
			if !slices.Equal(files[0].Relocations, []patchHunkRelocation{{Hunk: 1, RequestedStartLine: startLine, StartLine: 2}}) || !strings.Contains(details["diff"].(string), "+new") {
				t.Fatalf("review missing resolved change: %+v", details)
			}
			writePatchTestFile(t, path, "inserted\nhead\nold\n")
			result := runner.Call(context.Background(), call)
			if result.Ok || decodeToolResult(t, result)["reason"] != "patch_stale" {
				t.Fatalf("approved relocation was recomputed: %s", result.Content)
			}
			if readPatchTestFile(t, path) != "inserted\nhead\nold\n" {
				t.Fatal("external change overwritten")
			}
		})
	}
}

func TestFilePatchRecoveryReadGuidance(t *testing.T) {
	for _, tc := range []struct {
		name, content, old string
		direct             bool
	}{
		{"unique", "head\nold\ntail\n", "old", true},
		{"ambiguous", "head\nold\nold\n", "old", false},
		{"missing", "head\nother\n", "old", false},
		{"truncated context", "head\nold\n" + strings.Repeat("x", 2000) + "\n", "old", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writePatchTestFile(t, filepath.Join(root, "note.txt"), tc.content)
			runner := NewBuiltinRunner()
			defer runner.Close()
			result := patchTestCall(runner, "recovery", root, FilePatch, map[string]any{"scope": "project", "files": []map[string]any{{"path": "note.txt", "action": "edit", "hunks": []map[string]any{{"start_line": 1, "old_lines": []string{tc.old}, "new_lines": []string{"new"}, "relocate": false}}}}})
			payload := decodePatchRecovery(t, result)
			if strings.Contains(payload.Hint, "no extra read is needed") != tc.direct {
				t.Fatalf("wrong read guidance: %s", payload.Hint)
			}
			if !tc.direct && !strings.Contains(payload.Hint, "Read a fresh builtin_file_slice") {
				t.Fatalf("missing read guidance: %s", payload.Hint)
			}
		})
	}
}

func TestPatchRelocationPreviewBounds(t *testing.T) {
	moves := make([]patchHunkRelocation, patchMaxHunksPerFile)
	for i := range moves {
		moves[i] = patchHunkRelocation{Hunk: i + 1, RequestedStartLine: 1000 + i, StartLine: 2000 + i}
	}
	previews := modelPatchFilePreviews([]patchFileView{{Path: "note.txt", Relocations: moves, LineRanges: []patchLineRange{{StartLine: 2000, LineCount: 1}}}})
	if len(previews) != 1 || !previews[0].RelocationsTruncated || len(previews[0].Relocations) == 0 || len(previews[0].Relocations) >= len(moves) {
		t.Fatalf("missing bounded relocations: %+v", previews)
	}
	if !slices.Equal(previews[0].Relocations, moves[:len(previews[0].Relocations)]) || len(previews[0].LineRanges) != 1 {
		t.Fatalf("preview lost coordinates: %+v", previews)
	}
	if len(jsonString(previews)) > modelResultHeadChars {
		t.Fatal("relocation preview exceeded budget")
	}
}

func TestFilePatchMultilineBlockIndentationRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, original, oldText, newText, want, reason string
		startLine                                      int
	}{
		{
			name:     "omitted outer tabs on multiline block",
			original: "func f() {\n\t\tif ok {\n\t\t\treturn 1\n\t\t}\n}\n",
			oldText:  "if ok {\n\treturn 1\n}",
			newText:  "if ok {\n\treturn 2\n}",
			want:     "func f() {\n\t\tif ok {\n\t\t\treturn 2\n\t\t}\n}\n",
		},
		{
			name:     "omitted outer spaces on multiline block",
			original: "function f() {\n    if (ok) {\n      return 1;\n    }\n}\n",
			oldText:  "if (ok) {\n  return 1;\n}",
			newText:  "if (ok) {\n  return 2;\n}",
			want:     "function f() {\n    if (ok) {\n      return 2;\n    }\n}\n",
		},
		{
			name:     "partial outer tabs shifted by +1 tab",
			original: "func f() {\n\t\tif ok {\n\t\t\treturn 1\n\t\t}\n}\n",
			oldText:  "\tif ok {\n\t\treturn 1\n\t}",
			newText:  "\tif ok {\n\t\treturn 2\n\t}",
			want:     "func f() {\n\t\tif ok {\n\t\t\treturn 2\n\t\t}\n}\n",
		},
		{
			name:     "two blocks at different indent levels fail as ambiguous",
			original: "if ok {\n\treturn 1\n}\nfunc g() {\n\tif ok {\n\t\treturn 1\n\t}\n}\n",
			oldText:  "  if ok {\n  \treturn 1\n  }",
			newText:  "  if ok {\n  \treturn 2\n  }",
			reason:   "hunk_ambiguous_indentation",
		},
		{
			name:      "explicit wrong start_line does not relocate via inferred indentation",
			original:  "head()\n\t\tif ok {\n\t\t\treturn 1\n\t\t}\n",
			startLine: 1,
			oldText:   "if ok {\n\treturn 1\n}",
			newText:   "if ok {\n\treturn 2\n}",
			reason:    "hunk_lines_mismatch",
		},
		{
			name:     "replacement dedenting outside oldCommon stays exact",
			original: "\t\tif ok {\n\t\t\treturn 1\n\t\t}\n",
			oldText:  "\tif ok {\n\t\treturn 1\n\t}",
			newText:  "if ok {\n\treturn 2\n}",
			reason:   "hunk_lines_mismatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "code.go")
			writePatchTestFile(t, path, tc.original)
			runner := NewBuiltinRunner()
			defer runner.Close()
			args := map[string]any{
				"path":     "code.go",
				"old_text": tc.oldText,
				"new_text": tc.newText,
			}
			if tc.startLine != 0 {
				args["start_line"] = tc.startLine
			}
			result := patchTestCall(runner, "indent", root, FilePatch, args)
			if tc.reason != "" {
				if result.Ok || decodeToolResult(t, result)["reason"] != tc.reason {
					t.Fatalf("unexpected result: ok=%v content=%s", result.Ok, result.Content)
				}
				if readPatchTestFile(t, path) != tc.original {
					t.Fatal("failed indentation recovery modified file")
				}
				return
			}
			if !result.Ok || readPatchTestFile(t, path) != tc.want {
				t.Fatalf("multiline indentation recovery failed: ok=%v content=%s actual=%q want=%q", result.Ok, result.Content, readPatchTestFile(t, path), tc.want)
			}
		})
	}
}
