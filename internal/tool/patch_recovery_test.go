package tool

import (
	"encoding/json"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

type patchRecoveryPayload struct {
	OK       bool
	Reason   string
	Hint     string
	Recovery *struct {
		Path                    string
		Hunk                    int
		StartLine               int
		FileLineCount           int
		ExactMatchCount         int
		Candidates              []patchRecoveryCandidate
		CandidatesTruncated     bool
		NearCandidates          []patchRecoveryCandidate
		NearCandidatesTruncated bool
		Mismatch                *struct {
			Line              int
			Expected          string
			Actual            string
			ExpectedTruncated bool
			ActualTruncated   bool
		}
		Context []struct {
			Line      int
			Text      string
			Truncated bool
		}
	}
}

func decodePatchRecovery(t *testing.T, result Result) patchRecoveryPayload {
	t.Helper()
	var payload patchRecoveryPayload
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatal(err)
	}
	if result.Ok || payload.OK || payload.Recovery == nil || payload.Hint == "" {
		t.Fatalf("missing hunk recovery details: %s", result.Content)
	}
	if result.SummaryKind != SummaryReturnedFields || result.SummaryCount != 5 {
		t.Fatalf("error result lost summary metadata: %+v", result)
	}
	return payload
}

func TestFilePatchRecoveryIncompleteLastLine(t *testing.T) {
	const signature = "func TestGetDailyUsage(t *testing.T) {"
	const partial = "func TestGetDailyUsage"
	const block = "}\n\n" + partial
	for _, tc := range []struct {
		name, old, actual string
		start, line       int
	}{
		{"block without coordinates", block, signature, 0, 10},
		{"explicit line", partial, signature, 10, 10},
		{"single line", "\t76:", "\t76: func(tx *sql.Tx) error {", 0, 12},
		{"ambiguous prefix", partial, "", 0, 0},
		{"unrelated prefix context", "missing\n" + partial, "", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			source := "func TestGetDailyUsageOther() {\r\n" + strings.Repeat("// filler\r\n", 6) +
				"}\r\n\r\n" + signature + "\r\n}\r\n\t76: func(tx *sql.Tx) error {\r\n"
			path := filepath.Join(root, "api_test.go")
			writePatchTestFile(t, path, source)
			other := filepath.Join(root, "other.txt")
			writePatchTestFile(t, other, "old\n")
			edit := map[string]any{"path": "api_test.go", "old_text": tc.old, "new_text": "changed"}
			if tc.start > 0 {
				edit["start_line"] = tc.start
			}
			result := patchTestCall(NewBuiltinRunner(), "session_recovery", root, FilePatch, map[string]any{
				"files": []map[string]any{{"path": "other.txt", "old_text": "old", "new_text": "new"}, edit},
			})
			payload := decodePatchRecovery(t, result)
			r := payload.Recovery
			if payload.Reason != "hunk_lines_mismatch" || r.ExactMatchCount != 0 || len(r.Candidates) != 0 {
				t.Fatalf("partial match counted as exact: %s", result.Content)
			}
			if tc.line == 0 {
				if r.Mismatch != nil || strings.Contains(payload.Hint, "recovery.mismatch.actual") {
					t.Fatalf("guessed a source line: %s", result.Content)
				}
			} else if r.Mismatch == nil || r.Mismatch.Line != tc.line || r.Mismatch.Actual != tc.actual ||
				r.Mismatch.Expected != tc.old[strings.LastIndex(tc.old, "\n")+1:] || !strings.Contains(payload.Hint, "recovery.mismatch.actual") ||
				len(r.Context) == 0 || r.Context[0].Line > tc.line || r.Context[len(r.Context)-1].Line < tc.line {
				t.Fatalf("expected the incomplete line and nearby source: %s", result.Content)
			}
			if readPatchTestFile(t, path) != source || readPatchTestFile(t, other) != "old\n" {
				t.Fatal("incomplete source changed the batch")
			}
		})
	}
}

func TestFilePatchHunkRecoveryRequiresExplicitCorrection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	const original = "head\nsame\ntail\nsame\n"
	writePatchTestFile(t, path, original)
	runner := NewBuiltinRunner()
	hunks := []map[string]any{
		{"start_line": 1, "old_lines": []string{"head"}, "new_lines": []string{"new", "head"}},
		{"start_line": 3, "old_lines": []string{"same"}, "new_lines": []string{"changed"}},
	}
	args := map[string]any{"scope": "project", "files": []map[string]any{{"path": "notes.txt", "action": "edit", "hunks": hunks}}}
	failed := patchTestCall(runner, "session_recovery", root, FilePatch, args)
	payload := decodePatchRecovery(t, failed)
	if payload.Recovery.Hunk != 2 || !slices.Equal(patchCandidateStarts(payload.Recovery.Candidates), []int{2, 4}) || !strings.Contains(payload.Hint, "disambiguate") {
		t.Fatalf("second hunk must report both ambiguous targets: %s", failed.Content)
	}
	if got := readPatchTestFile(t, path); got != original {
		t.Fatalf("diagnostics applied an uncorrected patch: %q", got)
	}
	// The caller explicitly chooses the second occurrence in the original file.
	// The first hunk grows the file but must not shift this pre-patch coordinate.
	hunks[1]["start_line"] = 4
	applied := patchTestCall(runner, "session_recovery", root, FilePatch, args)
	if !applied.Ok {
		t.Fatalf("corrected patch failed: %s", applied.Content)
	}
	if got := readPatchTestFile(t, path); got != "new\nhead\nsame\ntail\nchanged\n" {
		t.Fatalf("corrected patch changed the wrong occurrence: %q", got)
	}
}

func TestFilePatchHunkRecoveryBounds(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.txt")
	const original = "head\nsame\nsame\nsame\nsame\nsame\nsame\nsame\nsame\n"
	writePatchTestFile(t, path, original)
	result := patchTestCall(NewBuiltinRunner(), "session_recovery", root, FilePatch, map[string]any{
		"scope": "project", "files": []map[string]any{{"path": "notes.txt", "action": "edit", "hunks": []map[string]any{
			{"start_line": 1, "old_lines": []string{"same", "same"}, "new_lines": []string{"changed"}},
		}}},
	})
	r := decodePatchRecovery(t, result).Recovery
	if r.ExactMatchCount != 7 || !slices.Equal(patchCandidateStarts(r.Candidates), []int{2, 3, 4, 5, 6}) || !r.CandidatesTruncated || len(r.Context) != 5 {
		t.Fatalf("overlapping exact matches must be counted but bounded: %s", result.Content)
	}
	longLine := strings.Repeat("界", 1000)
	writePatchTestFile(t, path, strings.Repeat(longLine+"\n", 7))
	result = patchTestCall(NewBuiltinRunner(), "session_recovery", root, FilePatch, map[string]any{
		"scope": "project", "files": []map[string]any{{"path": "notes.txt", "action": "edit", "hunks": []map[string]any{
			{"start_line": 4, "old_lines": []string{longLine + "different"}, "new_lines": []string{"changed"}},
		}}},
	})
	r = decodePatchRecovery(t, result).Recovery
	if r.ExactMatchCount != 0 || r.Mismatch == nil || !r.Mismatch.ExpectedTruncated || !r.Mismatch.ActualTruncated || len(r.Context) != 5 || len(result.Content) > 50<<10 {
		t.Fatalf("unbounded or unmarked diagnostic preview: %s", result.Content)
	}
	previews := []string{r.Mismatch.Expected, r.Mismatch.Actual}
	for _, line := range r.Context {
		if !line.Truncated {
			t.Fatal("truncated context must be marked")
		}
		previews = append(previews, line.Text)
	}
	for _, text := range previews {
		if !utf8.ValidString(text) || strings.ContainsRune(text, utf8.RuneError) || len(text) > 1024+len("...(truncated)") || !strings.HasSuffix(text, "...(truncated)") {
			t.Fatalf("invalid or unbounded UTF-8 preview: %q", text)
		}
	}
	result = patchTestCall(NewBuiltinRunner(), "session_recovery", root, FilePatch, map[string]any{
		"path": "notes.txt", "start_line": 4, "old_text": "界", "new_text": "changed",
	})
	payload := decodePatchRecovery(t, result)
	if payload.Recovery.Mismatch == nil || !payload.Recovery.Mismatch.ActualTruncated ||
		!strings.Contains(payload.Hint, "builtin_file_slice") || strings.Contains(payload.Hint, "recovery.mismatch.actual") {
		t.Fatalf("a truncated line cannot be reused as source: %s", result.Content)
	}
}

func TestPatchExactCandidateLines(t *testing.T) {
	// Compare the bounded linear scan with exhaustive matching on small inputs,
	// including overlapping patterns, blank lines, whitespace and Unicode.
	random := rand.New(rand.NewSource(1))
	alphabet := []string{"", "a", " a", "中文"}
	for trial := 0; trial < 500; trial++ {
		lines := make([]patchTextLine, random.Intn(30))
		for i := range lines {
			lines[i].text = alphabet[random.Intn(len(alphabet))]
		}
		old := make([]string, random.Intn(7))
		for i := range old {
			old[i] = alphabet[random.Intn(len(alphabet))]
		}
		var want []int
		if len(old) > 0 {
			for i := 0; i+len(old) <= len(lines); i++ {
				match := true
				for j, text := range old {
					if lines[i+j].text != text {
						match = false
						break
					}
				}
				if match {
					want = append(want, i+1)
				}
			}
		}
		got, count := patchExactCandidateLines(lines, old)
		if count != len(want) || !slices.Equal(got, want[:min(len(want), 5)]) {
			t.Fatalf("trial %d: candidates=%v count=%d want=%v", trial, got, count, want)
		}
	}
	// A large repetitive input must not trigger quadratic repeated-block scans.
	got, count := patchExactCandidateLines(make([]patchTextLine, 100000), make([]string, 50000))
	if count != 50001 || !slices.Equal(got, []int{1, 2, 3, 4, 5}) {
		t.Fatalf("large repetitive scan: candidates=%v count=%d", got, count)
	}
}

func TestFilePatchHunkRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, content, reason string
		start, lineCount      int
		old                   []string
		candidates            []int
		mismatchLine          int
		expected, actual      string
	}{
		{name: "one line offset", content: "header\nold\ntail\n", start: 1, lineCount: 3, old: []string{"old"}, candidates: []int{2}, mismatchLine: 1, expected: "old", actual: "header"},
		{name: "moved block", content: "head\nother\nold\nblock\ntail\n", start: 1, lineCount: 5, old: []string{"old", "block"}, candidates: []int{3}, mismatchLine: 1, expected: "old", actual: "head"},
		{name: "duplicate blocks", content: "head\nold\nblock\nold\nblock\n", start: 1, lineCount: 5, old: []string{"old", "block"}, candidates: []int{2, 4}, mismatchLine: 1, expected: "old", actual: "head"},
		{name: "whitespace is not a match", content: "  old\n", start: 1, lineCount: 1, old: []string{"old"}, mismatchLine: 1, expected: "old", actual: "  old"},
		{name: "deleted source line", content: "head\ntail\n", start: 2, lineCount: 2, old: []string{"deleted"}, mismatchLine: 2, expected: "deleted", actual: "tail"},
		{name: "first differing line", content: "head\nchanged\n", start: 1, lineCount: 2, old: []string{"head", "old"}, mismatchLine: 2, expected: "old", actual: "changed"},
		{name: "crlf and no final newline", content: "head\r\nold\r\nblock", start: 1, lineCount: 3, old: []string{"old", "block"}, candidates: []int{2}, mismatchLine: 1, expected: "old", actual: "head"},
		{name: "past eof", content: "old\n", start: 99, lineCount: 1, old: []string{"old"}, candidates: []int{1}, reason: "hunk_line_out_of_range"},
		{name: "range crosses eof", content: "old\nblock\n", start: 2, lineCount: 2, old: []string{"old", "block"}, candidates: []int{1}, reason: "hunk_line_out_of_range"},
		{name: "empty file", start: 1, old: []string{"old"}, reason: "hunk_line_out_of_range"},
		{name: "insertion past eof has no anchor", content: "old\n", start: 3, lineCount: 1, old: []string{}, reason: "hunk_line_out_of_range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "notes.txt")
			otherPath := filepath.Join(root, "other.txt")
			writePatchTestFile(t, path, tc.content)
			writePatchTestFile(t, otherPath, "unchanged\n")
			result := patchTestCall(NewBuiltinRunner(), "session_recovery", root, FilePatch, map[string]any{
				"scope": "project",
				"files": []map[string]any{
					{"path": "other.txt", "action": "replace", "expected_hash": patchContentHash([]byte("unchanged\n")), "content": "must not apply\n"},
					{"path": "notes.txt", "action": "edit", "hunks": []map[string]any{
						{"start_line": tc.start, "relocate": false, "old_lines": tc.old, "new_lines": []string{"replacement"}},
					}},
				},
			})
			payload := decodePatchRecovery(t, result)
			wantReason := tc.reason
			if wantReason == "" {
				wantReason = "hunk_lines_mismatch"
			}
			r := payload.Recovery
			if payload.Reason != wantReason || r.Path != "notes.txt" || r.Hunk != 1 || r.StartLine != tc.start || r.FileLineCount != tc.lineCount {
				t.Fatalf("incorrect recovery location: %s", result.Content)
			}
			if r.ExactMatchCount != len(tc.candidates) || !slices.Equal(patchCandidateStarts(r.Candidates), tc.candidates) || r.CandidatesTruncated {
				t.Fatalf("incorrect exact candidates: %s", result.Content)
			}
			if tc.mismatchLine == 0 {
				if r.Mismatch != nil {
					t.Fatalf("out-of-range hunk should not invent actual text: %s", result.Content)
				}
			} else if r.Mismatch == nil || r.Mismatch.Line != tc.mismatchLine || r.Mismatch.Expected != tc.expected || r.Mismatch.Actual != tc.actual || r.Mismatch.ExpectedTruncated || r.Mismatch.ActualTruncated {
				t.Fatalf("incorrect first mismatch: %s", result.Content)
			}
			if tc.lineCount > 0 && len(r.Context) == 0 {
				t.Fatal("nonempty file should include numbered context")
			}
			originalLines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(tc.content, "\r\n", "\n"), "\n"), "\n")
			for i, line := range r.Context {
				if line.Line < 1 || line.Line > tc.lineCount || line.Text != originalLines[line.Line-1] || line.Truncated || (i > 0 && line.Line != r.Context[i-1].Line+1) {
					t.Fatalf("incorrect numbered context: %+v", r.Context)
				}
			}
			if got := readPatchTestFile(t, path); got != tc.content {
				t.Fatalf("failed patch relocated or changed source: %q", got)
			}
			if got := readPatchTestFile(t, otherPath); got != "unchanged\n" {
				t.Fatalf("failed batch partially applied: %q", got)
			}
			assertNoPatchTempFiles(t, root)
		})
	}
}

func patchCandidateStarts(candidates []patchRecoveryCandidate) []int {
	starts := make([]int, 0, len(candidates))
	for _, candidate := range candidates {
		starts = append(starts, candidate.StartLine)
	}
	return starts
}

func TestFilePatchRecoveryNearCandidatesOnIndentationMismatch(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "notes.go")
	writePatchTestFile(t, path, "func run() int {\n\t\tif ok {\n\t\t\treturn 1\n\t\t}\n\treturn 0\n}\n")
	runner := NewBuiltinRunner()
	defer runner.Close()
	result := patchTestCall(runner, "near", root, FilePatch, map[string]any{
		"path":     "notes.go",
		"old_text": "  if ok {\n    return 1\n  }",
		"new_text": "  if ok {\n    return 2\n  }",
	})
	payload := decodePatchRecovery(t, result)
	r := payload.Recovery
	if r.ExactMatchCount != 0 || len(r.Candidates) != 0 {
		t.Fatalf("expected zero exact candidates: %s", result.Content)
	}
	if !slices.Equal(patchCandidateStarts(r.NearCandidates), []int{2}) || len(r.NearCandidates[0].Context) == 0 {
		t.Fatalf("missing nearCandidates on indentation mismatch: %s", result.Content)
	}
	if r.NearCandidates[0].Context[1].Text != "\t\tif ok {" {
		t.Fatalf("nearCandidates context did not show real tab lines: %+v", r.NearCandidates[0].Context)
	}
	if !strings.Contains(payload.Hint, "recovery.nearCandidates") {
		t.Fatalf("hint did not mention recovery.nearCandidates: %s", payload.Hint)
	}

	// Oversized recovery payload must still preserve nearCandidates in model previews.
	largeErr := map[string]any{
		"ok": false, "reason": "hunk_lines_mismatch", "detail": "indent mismatch",
		"padding": strings.Repeat("x", 20000),
		"recovery": map[string]any{
			"path": "notes.go", "hunk": 1, "fileLineCount": 6, "exactMatchCount": 0,
			"candidates":     []any{},
			"nearCandidates": r.NearCandidates,
		},
	}
	preview := ModelResultContent(FilePatch, false, jsonString(largeErr), "t1", "c1", true)
	decodedPreview := decodeToolResult(t, Result{Content: preview})
	previewRecovery := decodedPreview["recovery"].(map[string]any)
	near, ok := previewRecovery["nearCandidates"].([]any)
	if !ok || len(near) != 1 || near[0].(map[string]any)["startLine"] != float64(2) {
		t.Fatalf("truncated preview dropped nearCandidates: %s", preview)
	}
}
