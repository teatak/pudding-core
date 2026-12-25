package tool

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/plugin"
)

const (
	// ModelPreviewBytes is the target for inline MCP previews, including UTF-8 and JSON escaping.
	ModelPreviewBytes      = 8000
	modelResultMaxChars    = 12000
	modelResultHeadChars   = 6000
	modelResultTailChars   = 2000
	modelSearchMaxMatches  = 20
	resultPageDefaultChars = 4000
	resultPageMaxChars     = 8000
)

// ResultReference points to an immutable canonical tool result, never a live
// filesystem path or a provider-side cache. The lookup is scoped by sessionID.
type ResultReference struct {
	TurnID string `json:"turn_id"`
	CallID string `json:"call_id"`
}

// MCPListPreview shortens only the primary array of a saved list result.
// Leave status, cursors, diagnostics and any other fields intact. Never guess
// which records are primary if the declared count is ambiguous.
func MCPListPreview(result Result, ref ResultReference) string {
	if len(result.Content) <= ModelPreviewBytes || result.SummaryKind != SummaryReturnedItems ||
		!result.Ok || result.SummaryCount < 1 || ref.CallID == "" || ref.TurnID == "" || len(result.MCPResult) != 0 {
		return result.Content
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(result.Content), &fields) != nil || fields["result_ref"] != nil || fields["preview_only"] != nil || fields["read_more"] != nil {
		return result.Content
	}
	var key string
	var rows []json.RawMessage
	for name, raw := range fields {
		if len(raw) == 0 || raw[0] != '[' {
			continue
		}
		var records []json.RawMessage
		if json.Unmarshal(raw, &records) != nil || len(records) != result.SummaryCount {
			continue
		}
		if key != "" {
			return result.Content
		}
		key, rows = name, records
	}
	if key == "" {
		return result.Content
	}
	fields["result_ref"] = resultJSON(ref)
	fields["preview_only"] = resultJSON(true)
	fields[key] = json.RawMessage("[]")
	readMore := func(offset int) json.RawMessage {
		return resultJSON(map[string]any{"tool": HistoryGetMessage, "arguments": map[string]any{
			"result_ref": ref, "field": key, "unit": "items", "offset": offset,
		}})
	}
	fields["read_more"] = readMore(len(rows))
	space := ModelPreviewBytes - len(jsonString(fields))
	if space < 0 {
		return result.Content
	}
	for i, row := range rows {
		space -= len(resultJSON(row)) + 1
		if space < 0 {
			fields[key] = resultJSON(rows[:i])
			fields["read_more"] = readMore(i)
			return jsonString(fields)
		}
	}
	return result.Content
}

// Compact browser metadata before native and MCP previews measure their budgets.
func modelResultMetadata(name, content string) string {
	if id, _ := BuiltinPluginIDForTool(name); id == plugin.BuiltinBrowserID {
		return modelBrowserMetadata(name, content)
	}
	return content
}

// MCPResultPreview formats a direct tool call after history is saved.
func MCPResultPreview(result Result, ref ResultReference, canRead bool) string {
	name := NormalizeLegacyContentTool(result.Name)
	result.Content = modelResultMetadata(name, result.Content)
	switch name {
	case ComputerAct:
		return modelResultView(name, result.Ok, result.Content, ref, canRead, true)
	case BrowserOpen, BrowserWait, BrowserScroll:
		if result.SummaryKind != SummaryReadChars {
			return result.Content
		}
		fallthrough
	case ComputerListApps, ComputerObserve, BrowserObserve, FilePatch:
		return modelResultView(name, true, result.Content, ref, canRead, true)
	case FileSearch, CommandSession, HistoryGetMessage:
		// Search and command polling have their own presentation. Explicit
		// history readback must keep the requested original data.
		return result.Content
	}
	if canRead && result.SummaryKind == SummaryReturnedItems {
		return MCPListPreview(result, ref)
	}
	return result.Content
}

func modelResultJSON(name string, ok bool, content, turnID, callID string, canRead bool) string {
	return modelResultView(name, ok, modelResultMetadata(name, content), ResultReference{TurnID: turnID, CallID: callID}, canRead, false)
}

// modelResultView builds a deterministic model-only view. Canonical history
// and UI results remain unchanged. Only shorten results when a reader is in the
// request's tool set; skill instructions and explicit readback pages stay intact.
func modelResultView(name string, ok bool, content string, ref ResultReference, canRead, mcp bool) string {
	if name == BrowserScreenshot && ok {
		content = modelBrowserScreenshotResult(content)
	}
	if IsPluginLoad(name) || name == SkillRead {
		return SkillReferenceOnly(name, ok, content)
	}
	if name == HistoryGetMessage {
		return content
	}
	canRead = canRead && ref.TurnID != "" && ref.CallID != ""
	if name == BrowserObserve && ok {
		if tree, formatted := modelBrowserObservation(content, ref, canRead, mcp); formatted {
			return tree
		}
	}
	if (name == BrowserOpen || name == BrowserWait || name == BrowserScroll) && ok && strings.Contains(content, `"textMode"`) {
		if view, formatted := modelBrowserInlineText(content, ref, canRead, mcp); formatted {
			return view
		}
	}
	if name == ComputerListApps && ok && canRead && len(content) > ModelPreviewBytes {
		if apps, formatted := modelComputerApps(content, ref); formatted {
			return apps
		}
	}
	if (name == ComputerObserve && ok) || name == ComputerAct {
		if tree, formatted := modelComputerObservation(content, ref, canRead); formatted {
			return tree
		}
	}
	var fields map[string]json.RawMessage
	// The scratch diff is for the transcript. The model already has the edit
	// and only needs the outcome and changed ranges, as for project patches.
	if name == FilePatch && ok && json.Unmarshal([]byte(content), &fields) == nil && fields["diff"] != nil {
		delete(fields, "diff")
		content = jsonString(fields)
	}
	if name == FileSlice || name == FileSearch {
		if json.Unmarshal([]byte(content), &fields) == nil && fields != nil {
			switch name {
			case FileSlice:
				var numbered string
				if value := fields["numberedContent"]; len(value) > 0 && value[0] == '"' && json.Unmarshal(value, &numbered) == nil {
					delete(fields, "content")
				}
			case FileSearch:
				var matches []map[string]json.RawMessage
				if json.Unmarshal(fields["matches"], &matches) == nil {
					for _, match := range matches {
						if numberSearchExcerpt(match) {
							continue
						}
						var text, excerpt string
						if json.Unmarshal(match["text"], &text) == nil && json.Unmarshal(match["excerpt"], &excerpt) == nil && text == excerpt {
							delete(match, "excerpt")
						}
					}
					if canRead && len(matches) > modelSearchMaxMatches {
						matches = matches[:modelSearchMaxMatches]
						fields["result_ref"] = resultJSON(ref)
						fields["preview_only"] = resultJSON(true)
						fields["shown_matches"] = resultJSON(len(matches))
					}
					fields["matches"] = resultJSON(matches)
				}
			}
			content = jsonString(fields)
		}
	}
	if !canRead || utf8.RuneCountInString(content) <= modelResultMaxChars {
		return content
	}
	// Keep outcome metadata separate from excerpts so an error near the middle
	// cannot turn into apparent success. Excerpts are explicitly not full JSON or
	// complete source lines; read the original result before relying on omissions.
	preview := map[string]any{
		"ok": ok, "result_ref": ref, "preview_only": true,
		"view_chars": utf8.RuneCountInString(content),
	}
	if fields == nil {
		_ = json.Unmarshal([]byte(content), &fields)
	}
	copyResultMetadata(preview, fields)
	if name == CommandRun || name == CommandSession {
		if result, hasOutput := modelCommandResultPreview(name, content, ok, ref, false); hasOutput {
			return result
		}
	}
	if (name == FilePatch || name == CodeRename) && ok {
		for _, key := range []string{"status", "fileCount", "additions", "deletions", "destructive", "warnings", "widgetID", "draftHash"} {
			if value, exists := fields[key]; exists && len(value) <= 1024 {
				preview[key] = value
			}
		}
		var files []patchFileView
		if json.Unmarshal(fields["files"], &files) == nil {
			budget := modelResultHeadChars
			if name == CodeRename {
				// Keep the applied outcome and language-service status before
				// optional changed-file ranges, including large error details.
				budget = min(budget, max(0, modelResultMaxChars-utf8.RuneCountInString(jsonString(preview))-256))
			}
			shown := modelPatchFilePreviewsWithinBudget(files, budget)
			preview["files"] = shown
			preview["shown_files"] = len(shown)
		}
		return jsonString(preview)
	}
	var recovery map[string]json.RawMessage
	if json.Unmarshal(fields["recovery"], &recovery) == nil && recovery != nil {
		// Keep the exact candidate coordinates even when diagnostic source lines
		// require a preview. The canonical result remains the source for readback.
		coordinates := make(map[string]json.RawMessage)
		for _, key := range []string{"path", "hunk", "startLine", "fileLineCount", "exactMatchCount", "candidatesTruncated", "nearCandidatesTruncated", "mismatch", "context"} {
			if value, exists := recovery[key]; exists && len(value) <= 1024 {
				coordinates[key] = value
			}
		}
		copyCandidates := func(field string) {
			var candidates []map[string]json.RawMessage
			if json.Unmarshal(recovery[field], &candidates) != nil {
				return
			}
			candidates = candidates[:min(len(candidates), patchRecoveryMaxCandidates)]
			for _, candidate := range candidates {
				for key, value := range candidate {
					if (key != "startLine" && key != "context") || len(value) > 1024 {
						delete(candidate, key)
					}
				}
			}
			coordinates[field] = resultJSON(candidates)
		}
		copyCandidates("candidates")
		copyCandidates("nearCandidates")
		if len(coordinates) > 0 {
			preview["recovery"] = coordinates
		}
		if name == FilePatch {
			return jsonString(preview)
		}
	}
	runes := []rune(content)
	preview["head"] = string(runes[:modelResultHeadChars])
	preview["tail"] = string(runes[len(runes)-modelResultTailChars:])
	return jsonString(preview)
}

type modelPatchFilePreview struct {
	patchFileView
	LineRangesTruncated  bool `json:"lineRangesTruncated,omitempty"`
	RelocationsTruncated bool `json:"relocationsTruncated,omitempty"`
}

func modelPatchFilePreviews(files []patchFileView) []modelPatchFilePreview {
	return modelPatchFilePreviewsWithinBudget(files, modelResultHeadChars)
}

func modelPatchFilePreviewsWithinBudget(files []patchFileView, maxChars int) []modelPatchFilePreview {
	shown := make([]modelPatchFilePreview, 0, len(files))
	budget := maxChars / max(1, len(files))
	for _, file := range files {
		item := modelPatchFilePreview{patchFileView: file}
		// Reserve room for changed ranges as well as relocation coordinates.
		for len(item.Relocations) > 0 && utf8.RuneCountInString(jsonString(item.Relocations)) > budget/2 {
			item.Relocations = item.Relocations[:len(item.Relocations)-1]
			item.RelocationsTruncated = true
		}
		low, high := 0, len(file.LineRanges)
		for low < high {
			count := (low + high + 1) / 2
			item.LineRanges = file.LineRanges[:count]
			item.LineRangesTruncated = count < len(file.LineRanges)
			if utf8.RuneCountInString(jsonString(item)) <= budget {
				low = count
			} else {
				high = count - 1
			}
		}
		item.LineRanges = file.LineRanges[:low]
		item.LineRangesTruncated = low < len(file.LineRanges)
		candidate := append(shown, item)
		if utf8.RuneCountInString(jsonString(candidate)) > maxChars {
			break
		}
		shown = candidate
	}
	return shown
}

// Budget the serialized strings as well as decoded text: quotes, backslashes,
// control characters and newlines must not inflate the model preview.
func modelCommandExcerptChars(runes []rune, budget int, tail bool) int {
	low, high := 0, min(len(runes), budget)
	for low < high {
		count := (low + high + 1) / 2
		excerpt := runes[:count]
		if tail {
			excerpt = runes[len(runes)-count:]
		}
		if utf8.RuneCountInString(jsonString(string(excerpt))) <= budget {
			low = count
		} else {
			high = count - 1
		}
	}
	return low
}

func numberSearchExcerpt(match map[string]json.RawMessage) bool {
	var start, end, line int
	var excerpt string
	if json.Unmarshal(match["lineStart"], &start) != nil || json.Unmarshal(match["lineEnd"], &end) != nil || json.Unmarshal(match["line"], &line) != nil || start < 1 || end < start || line < start || line > end {
		return false
	}
	value := match["excerpt"]
	if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &excerpt) != nil {
		return false
	}
	lines := strings.Split(excerpt, "\n")
	if len(lines) != end-start+1 {
		return false
	}
	var numbered strings.Builder
	for index, text := range lines {
		if index > 0 {
			numbered.WriteByte('\n')
		}
		numbered.WriteString(strconv.Itoa(start + index))
		numbered.WriteString(": ")
		numbered.WriteString(text)
	}
	match["numberedExcerpt"] = resultJSON(numbered.String())
	delete(match, "excerpt")
	// Search text is a shorter preview of the matching excerpt line. Remove it
	// only when the numbered body includes that evidence, including blank lines.
	var text string
	if json.Unmarshal(match["text"], &text) == nil && strings.HasPrefix(lines[line-start], text) {
		delete(match, "text")
	}
	return true
}

func resultJSON(value any) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

func copyResultMetadata(out map[string]any, fields map[string]json.RawMessage) {
	copyRenameResultMetadata(out, fields)
	// Log truncation must not hide the bounded diagnostics extracted before it.
	var diagnostics []map[string]json.RawMessage
	if json.Unmarshal(fields["diagnostics"], &diagnostics) == nil && len(diagnostics) > 0 {
		shown := make([]map[string]json.RawMessage, 0, min(3, len(diagnostics)))
		for _, diagnostic := range diagnostics[:min(3, len(diagnostics))] {
			item := make(map[string]json.RawMessage)
			for _, key := range []string{"path", "relativePath", "rawPath", "unresolved", "line", "column", "severity", "code", "source", "message"} {
				if value := diagnostic[key]; len(value) > 0 && len(value) <= 1024 {
					item[key] = value
				}
			}
			if raw := diagnostic["message"]; len(raw) > 1024 {
				var message string
				if json.Unmarshal(raw, &message) == nil {
					short, _ := truncateUTF8Bytes(message, 1000)
					item["message"] = resultJSON(short)
					item["messageTruncated"] = resultJSON(true)
				}
			}
			shown = append(shown, item)
		}
		out["diagnostics"] = shown
		out["shown_diagnostics"] = len(shown)
	}
	var failures []commandTestFailure
	if json.Unmarshal(fields["testFailures"], &failures) == nil && len(failures) > 0 {
		failures = failures[:min(3, len(failures))]
		for i := range failures {
			failures[i].Excerpt = ""
			failures[i].Message = truncateDiagnosticText(failures[i].Message, 300)
		}
		out["testFailures"], out["shown_test_failures"] = failures, len(failures)
	}
	if value := fields["nextCursor"]; len(value) > 0 && len(value) <= 8194 {
		out["nextCursor"] = value
	}
	// Two bounded artifact descriptors must survive the model's log preview.
	if value := fields["outputFiles"]; len(value) > 0 && len(value) <= 8192 {
		out["outputFiles"] = value
	}
	for _, key := range []string{
		"scope", "path", "root", "projectRoot", "relativePath", "checkedPaths", "unsupportedPaths", "cwd", "start", "end", "lines", "origin", "order", "nextStart", "nextEnd",
		"complete", "skipped", "mutationPaths", "contentHash", "processID", "running", "status", "yielded", "nextOffset", "oldestOffset", "tailOffset", "hasMore", "background",
		"outputMode", "includeIgnored", "recursive", "returnedCount", "fileCount", "diagnosticsTruncated", "testFailureCount", "testFailuresTruncated", "testExecutionStatus", "contextLines", "summaryOnly",
		"reason", "error", "detail", "hint", "errorKind", "field", "expected", "allowedFields", "offset", "receivedBytes", "metric", "actual", "limit", "unit", "count", "allowedScopes", "projectRoots",
		"command", "exitCode", "signal", "timedOut", "cancelled", "execution", "sandboxKind", "sandboxDenied", "shell", "durationMs", "truncated", "stdoutTruncated", "stderrTruncated", "verificationKind", "verificationStatus", "verificationWarning", "diagnosticCount", "matchCount", "resultsCapped", "shown_matches",
	} {
		if value, exists := fields[key]; exists && len(value) <= 1024 {
			out[key] = value
		}
	}
}

// Rename can succeed on disk while the subsequent language-service refresh
// fails. Keep both facts together even when file ranges or server errors force
// a model-only preview; the canonical result remains available through result_ref.
func copyRenameResultMetadata(out map[string]any, fields map[string]json.RawMessage) {
	var operation string
	if json.Unmarshal(fields["operation"], &operation) != nil || operation != "rename" {
		return
	}
	for _, key := range []string{"operation", "oldName", "newName", "editCount", "language", "server", "languageServiceSynced"} {
		// Symbol names are bounded to 256 runes; 2048 bytes also allows JSON
		// escaping without silently dropping a valid name from the preview.
		if value := fields[key]; len(value) > 0 && len(value) <= 2048 {
			out[key] = value
		}
	}
	copyString := func(target map[string]any, source map[string]json.RawMessage, key string, budget int) {
		var value string
		if json.Unmarshal(source[key], &value) != nil {
			return
		}
		runes := []rune(value)
		count := modelCommandExcerptChars(runes, budget, false)
		target[key] = string(runes[:count])
		if count < len(runes) {
			target[key+"Truncated"] = true
		}
	}
	copyString(out, fields, "languageRoot", 512)
	var synced bool
	if json.Unmarshal(fields["languageServiceSynced"], &synced) != nil || synced {
		return
	}
	out["languageServiceSyncWarning"] = "Rename is already applied. Do not repeat it. The next code query will retry language-service synchronization."
	var failure map[string]json.RawMessage
	if json.Unmarshal(fields["languageServiceSyncError"], &failure) != nil {
		return
	}
	short := map[string]any{"ok": false}
	copyString(short, failure, "reason", 128)
	copyString(short, failure, "errorKind", 128)
	copyString(short, failure, "detail", 1024)
	copyString(short, failure, "hint", 256)
	out["languageServiceSyncError"] = short
}
