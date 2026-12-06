package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/lsp"
)

const (
	defaultCodeResults       = 100
	maxCodeSymbols           = 200
	maxCodeDefinitions       = 20
	maxCodeReferences        = 500
	maxCodeDiagnostics       = 500
	maxCodeDiagnosticTargets = 32
	maxCodeQueryRunes        = 500
	maxCodeResultBytes       = 256 << 10
	maxCodeSymbolTextRunes   = 400
	maxCodeDiagnosticRunes   = 2000
	maxCodeMetadataRunes     = 200
	maxCodeBootstrapFiles    = 2048
	maxCodeBootstrapProjects = 32
	codeDiagnosticWait       = 750 * time.Millisecond
)

type codeSymbolsArgs struct {
	Scope      string `json:"scope"`
	Path       string `json:"path,omitempty"`
	Language   string `json:"language,omitempty"`
	Query      string `json:"query"`
	MaxResults int    `json:"max_results,omitempty"`
}

type codePositionArgs struct {
	Scope    string `json:"scope"`
	Path     string `json:"path"`
	Language string `json:"language,omitempty"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
}

type codeReferencesArgs struct {
	codePositionArgs
	IncludeDeclaration *bool `json:"include_declaration,omitempty"`
	MaxResults         int   `json:"max_results,omitempty"`
}

type codeDiagnosticsArgs struct {
	Scope    string   `json:"scope"`
	Paths    []string `json:"paths"`
	Language string   `json:"language,omitempty"`
	Severity []string `json:"severity,omitempty"`
}

type rawCodeSymbol struct {
	Name          string         `json:"name"`
	Kind          int            `json:"kind"`
	ContainerName string         `json:"containerName,omitempty"`
	Location      rawLSPLocation `json:"location"`
}

type codeSymbol struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	ContainerName string `json:"containerName,omitempty"`
	codeLocation
}

type codeDiagnostic struct {
	codeLocation
	Severity   string `json:"severity"`
	Code       string `json:"code,omitempty"`
	Source     string `json:"source,omitempty"`
	SourceKind string `json:"sourceKind"`
	Message    string `json:"message"`
}

func (r *BuiltinRunner) codeSymbols(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	var args codeSymbolsArgs
	if err := decodeToolArgumentObject(call.Args, &args); err != nil {
		return toolArgumentFailure(out, err)
	}
	if strings.TrimSpace(args.Scope) != managedScopeProject {
		return toolJSONError(out, "invalid_scope", "code tools require project scope")
	}
	args.Query = strings.TrimSpace(args.Query)
	if args.Query == "" {
		return toolJSONError(out, "invalid_arguments", "query is required")
	}
	if utf8.RuneCountInString(args.Query) > maxCodeQueryRunes {
		return toolJSONError(out, "invalid_arguments", "query must not exceed 500 characters")
	}
	maxResults, err := boundedCodeResults(args.MaxResults, maxCodeSymbols)
	if err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	target, err := r.resolveCodeTarget(call, args.Path, args.Language, true)
	if err != nil {
		return codeTargetError(out, err)
	}
	if unavailable := r.codeServiceUnavailable(out); unavailable != nil {
		return *unavailable
	}
	if _, failed := r.refreshCodeDocuments(ctx, out, call, target); failed != nil {
		return *failed
	}
	var rawSymbols []rawCodeSymbol
	bootstrapTruncated := false
	if target.language == "typescript" {
		var err error
		bootstrapTruncated, err = r.syncCodeSymbolSeeds(ctx, target)
		if err != nil {
			if strings.Contains(err.Error(), "language_root_not_found") {
				return toolJSONError(out, "language_root_not_found", err.Error())
			}
			return codeServiceError(out, err)
		}
		rawSymbols, err = r.typeScriptWorkspaceSymbols(ctx, target, args.Query)
		if err != nil {
			return codeServiceError(out, err)
		}
	} else if err := r.codeLanguageService(ctx).Request(ctx, target.spec, "workspace/symbol", map[string]any{"query": args.Query}, &rawSymbols); err != nil {
		return codeServiceError(out, err)
	}
	converter := newCodeLocationConverter(call.ProjectDirs, "utf-16")
	processEncoding, err := r.codeLanguageService(ctx).PositionEncoding(ctx, target.spec)
	if err != nil {
		return codeServiceError(out, err)
	}
	converter.encoding = processEncoding
	symbols := make([]codeSymbol, 0, min(len(rawSymbols), maxResults))
	external := 0
	for _, raw := range rawSymbols {
		location, ok := converter.convert(raw.Location)
		if !ok {
			external++
			continue
		}
		symbols = append(symbols, codeSymbol{
			Name:          truncateDiagnosticText(raw.Name, maxCodeSymbolTextRunes),
			Kind:          codeSymbolKind(raw.Kind),
			ContainerName: truncateDiagnosticText(raw.ContainerName, maxCodeSymbolTextRunes),
			codeLocation:  location,
		})
	}
	sort.Slice(symbols, func(i, j int) bool {
		left, right := symbols[i], symbols[j]
		if left.RelativePath != right.RelativePath {
			return left.RelativePath < right.RelativePath
		}
		if left.Line != right.Line {
			return left.Line < right.Line
		}
		if left.Column != right.Column {
			return left.Column < right.Column
		}
		return left.Name < right.Name
	})
	truncated := bootstrapTruncated || len(symbols) > maxResults
	if len(symbols) > maxResults {
		symbols = symbols[:maxResults]
	}
	payload := codeBasePayload(target)
	payload["query"] = args.Query
	payload["symbols"] = symbols
	payload["resultCount"] = len(symbols)
	payload["externalResultCount"] = external
	payload["truncated"] = truncated
	symbols, sizeTruncated := boundCodePayloadItems(payload, "symbols", "resultCount", symbols)
	payload["truncated"] = truncated || sizeTruncated
	return withResultSummary(toolJSON(out, true, payload), SummaryReturnedItems, len(symbols))
}

func (r *BuiltinRunner) syncCodeSymbolSeeds(ctx context.Context, target resolvedCodeTarget) (bool, error) {
	searchRoot := target.path
	if info, err := os.Stat(searchRoot); err != nil || !info.IsDir() {
		searchRoot = target.languageRoot
	}
	// A seed can belong to a config script's inferred project. Ask tsserver for
	// each discovered project's members, then seed only files it has not covered.
	// This also discovers referenced configs without parsing JSONC/extends here.
	covered := map[string]bool{}
	seedCount := 0
	truncated := false
	filesScanned := 0
	err := filepath.WalkDir(searchRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if walkErr != nil {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if path != searchRoot {
				if _, skip := fileSearchSkipDirs[entry.Name()]; skip {
					return filepath.SkipDir
				}
			}
			return nil
		}
		filesScanned++
		if filesScanned > maxCodeBootstrapFiles {
			truncated = true
			return filepath.SkipAll
		}
		language, documentID := codeLanguageForPath(path)
		pathKey := codeSymbolPathKey(path, runtime.GOOS)
		if language != target.language || covered[pathKey] {
			return nil
		}
		if seedCount >= maxCodeBootstrapProjects {
			truncated = true
			return filepath.SkipAll
		}
		text, _, readErr := readCodeDocument(path)
		if readErr != nil {
			return nil
		}
		document := lsp.Document{URI: codeFileURI(path), LanguageID: documentID, Text: text}
		service := r.codeLanguageService(ctx)
		if _, err := service.SyncDocument(ctx, target.spec, document); err != nil {
			return err
		}
		seedCount++
		var response struct {
			Success bool
			Message string
			Body    struct{ FileNames []string }
		}
		if err := service.Request(ctx, target.spec, "workspace/executeCommand", map[string]any{
			"command":   "typescript.tsserverRequest",
			"arguments": []any{"projectInfo", map[string]any{"file": document.URI, "needFileNameList": true}, map[string]any{"executionTarget": 0}},
		}, &response); err != nil {
			return err
		}
		if !response.Success {
			return fmt.Errorf("TypeScript projectInfo failed: %s", response.Message)
		}
		covered[pathKey] = true
		for _, member := range response.Body.FileNames {
			covered[codeSymbolPathKey(member, runtime.GOOS)] = true
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if seedCount == 0 {
		return false, errors.New("language_root_not_found: no TypeScript or JavaScript source file found in the language root")
	}
	return truncated, nil
}

// Only the coverage key is folded; filesystem reads retain the original path.
// Traversal already uses a resolved root and skips symlinks. tsserver may return
// Windows members with different casing or separators, so normalize both sides.
func codeSymbolPathKey(name, goos string) string {
	if goos == "windows" {
		name = strings.ReplaceAll(name, `\`, "/")
		return strings.ToLower(filepath.ToSlash(filepath.Clean(name)))
	}
	return filepath.Clean(name)
}

func (r *BuiltinRunner) codeDefinition(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	args, result := decodeCodePositionArgs(out, call.Args)
	if result != nil {
		return *result
	}
	target, document, lines, state, failed := r.prepareCodePosition(ctx, out, call, args)
	if failed != nil {
		return *failed
	}
	position, err := codePosition(lines, args.Line, args.Column, state.PositionEncoding)
	if err != nil {
		return toolJSONError(out, "invalid_position", err.Error())
	}
	var raw json.RawMessage
	params := map[string]any{"textDocument": map[string]string{"uri": document.URI}, "position": position}
	if err := r.codeLanguageService(ctx).Request(ctx, target.spec, "textDocument/definition", params, &raw); err != nil {
		return codeServiceError(out, err)
	}
	rawLocations, err := parseLocationResponse(raw)
	if err != nil {
		return toolJSONError(out, "language_server_protocol_error", err.Error())
	}
	locations, external, truncated := convertCodeLocations(call.ProjectDirs, state.PositionEncoding, rawLocations, maxCodeDefinitions)
	payload := codeBasePayload(target)
	payload["locations"] = locations
	payload["locationCount"] = len(locations)
	payload["externalResultCount"] = external
	payload["truncated"] = truncated
	locations, sizeTruncated := boundCodePayloadItems(payload, "locations", "locationCount", locations)
	payload["truncated"] = truncated || sizeTruncated
	if len(locations) == 0 && external > 0 {
		payload["hint"] = "Definition is outside authorized project roots."
	}
	return withResultSummary(toolJSON(out, true, payload), SummaryReturnedItems, len(locations))
}

func (r *BuiltinRunner) codeReferences(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	var args codeReferencesArgs
	if err := decodeToolArgumentObject(call.Args, &args); err != nil {
		return toolArgumentFailure(out, err)
	}
	if result := validateCodePositionArgs(out, args.codePositionArgs); result != nil {
		return *result
	}
	maxResults, err := boundedCodeResults(args.MaxResults, maxCodeReferences)
	if err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	target, document, lines, state, failed := r.prepareCodePosition(ctx, out, call, args.codePositionArgs)
	if failed != nil {
		return *failed
	}
	position, err := codePosition(lines, args.Line, args.Column, state.PositionEncoding)
	if err != nil {
		return toolJSONError(out, "invalid_position", err.Error())
	}
	includeDeclaration := true
	if args.IncludeDeclaration != nil {
		includeDeclaration = *args.IncludeDeclaration
	}
	var rawLocations []rawLSPLocation
	params := map[string]any{
		"textDocument": map[string]string{"uri": document.URI},
		"position":     position,
		"context":      map[string]bool{"includeDeclaration": includeDeclaration},
	}
	if err := r.codeLanguageService(ctx).Request(ctx, target.spec, "textDocument/references", params, &rawLocations); err != nil {
		return codeServiceError(out, err)
	}
	locations, external, truncated := convertCodeLocations(call.ProjectDirs, state.PositionEncoding, rawLocations, maxResults)
	payload := codeBasePayload(target)
	payload["locations"] = locations
	payload["locationCount"] = len(locations)
	payload["externalResultCount"] = external
	payload["truncated"] = truncated
	locations, sizeTruncated := boundCodePayloadItems(payload, "locations", "locationCount", locations)
	payload["truncated"] = truncated || sizeTruncated
	return withResultSummary(toolJSON(out, true, payload), SummaryReturnedItems, len(locations))
}

func (r *BuiltinRunner) codeDiagnostics(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	var args codeDiagnosticsArgs
	if err := decodeToolArgumentObject(call.Args, &args); err != nil {
		return toolArgumentFailure(out, err)
	}
	if strings.TrimSpace(args.Scope) != managedScopeProject {
		return toolJSONError(out, "invalid_scope", "code tools require project scope")
	}
	if len(args.Paths) == 0 || len(args.Paths) > maxCodeDiagnosticTargets {
		return toolJSONError(out, "invalid_arguments", "paths must contain between 1 and 32 files")
	}
	severity, err := codeSeverityFilter(args.Severity)
	if err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if unavailable := r.codeServiceUnavailable(out); unavailable != nil {
		return *unavailable
	}
	type diagnosticTarget struct {
		target   resolvedCodeTarget
		document lsp.Document
		state    lsp.DocumentState
	}
	targets := make([]diagnosticTarget, 0, len(args.Paths))
	var checkedPaths, unsupportedPaths []string
	for _, path := range args.Paths {
		target, err := r.resolveCodeTarget(call, path, args.Language, false)
		if errors.Is(err, errUnsupportedCodeFile) {
			unsupportedPaths = append(unsupportedPaths, path)
			continue
		}
		if err != nil {
			return codeTargetError(out, err)
		}
		if len(targets) > 0 && targets[0].target.spec.Key != target.spec.Key {
			return toolJSONError(out, "mixed_language_targets", "all diagnostic paths must use the same language root and server")
		}
		targets = append(targets, diagnosticTarget{target: target})
		checkedPaths = append(checkedPaths, path)
	}
	if len(targets) == 0 {
		return toolJSON(out, false, map[string]any{
			"ok":               false,
			"reason":           "language_not_supported",
			"detail":           "None of the requested files are supported. Use Go, TypeScript/TSX, or JavaScript/JSX files.",
			"unsupportedPaths": unsupportedPaths,
		})
	}
	refreshed, failed := r.refreshCodeDocuments(ctx, out, call, targets[0].target)
	if failed != nil {
		return *failed
	}
	// Synchronize the whole batch before requesting any diagnostics. Otherwise
	// the first file can be checked against an old overlay of a later file.
	batchChanged := false
	for index := range targets {
		item := &targets[index]
		text, _, err := readCodeDocument(item.target.path)
		if err != nil {
			return codeDocumentError(out, err)
		}
		item.document = lsp.Document{URI: codeFileURI(item.target.path), LanguageID: item.target.documentLanguageID, Text: text}
		state, err := r.codeLanguageService(ctx).SyncDocument(ctx, item.target.spec, item.document)
		if err != nil {
			return codeServiceError(out, err)
		}
		item.state = codeStateAfterRefresh(state, refreshed)
		batchChanged = batchChanged || item.state.Changed
	}
	if batchChanged {
		for index := range targets {
			state := &targets[index].state
			state.Changed = true
			if previous, ok := refreshed[state.URI]; ok {
				state.PreviousDiagnosticGeneration = min(state.PreviousDiagnosticGeneration, previous.PreviousDiagnosticGeneration)
			}
		}
	}
	diagnostics := make([]codeDiagnostic, 0)
	fresh := true
	truncated := false
	for _, target := range targets {
		items, itemFresh, err := r.codeDocumentDiagnostics(ctx, target.target, target.document.URI, target.state)
		if err != nil {
			return codeServiceError(out, err)
		}
		fresh = fresh && itemFresh
		converter := newCodeLocationConverter(call.ProjectDirs, target.state.PositionEncoding)
		for _, item := range items {
			level := codeDiagnosticSeverity(item.Severity)
			if len(severity) > 0 && !severity[level] {
				continue
			}
			location, ok := converter.convert(rawLSPLocation{URI: target.document.URI, Range: item.Range})
			if !ok {
				continue
			}
			if len(diagnostics) >= maxCodeDiagnostics {
				truncated = true
				continue
			}
			diagnostics = append(diagnostics, codeDiagnostic{
				codeLocation: location,
				Severity:     level,
				Code:         truncateDiagnosticText(diagnosticCode(item.Code), maxCodeMetadataRunes),
				Source:       truncateDiagnosticText(item.Source, maxCodeMetadataRunes),
				SourceKind:   "lsp",
				Message:      truncateDiagnosticText(item.Message, maxCodeDiagnosticRunes),
			})
		}
	}
	sort.Slice(diagnostics, func(i, j int) bool {
		left, right := diagnostics[i], diagnostics[j]
		if left.RelativePath != right.RelativePath {
			return left.RelativePath < right.RelativePath
		}
		if left.Line != right.Line {
			return left.Line < right.Line
		}
		return left.Column < right.Column
	})
	payload := codeBasePayload(targets[0].target)
	if len(unsupportedPaths) > 0 {
		payload["checkedPaths"] = checkedPaths
		payload["unsupportedPaths"] = unsupportedPaths
	}
	payload["diagnostics"] = diagnostics
	payload["diagnosticCount"] = len(diagnostics)
	payload["fresh"] = fresh
	payload["truncated"] = truncated
	diagnostics, sizeTruncated := boundCodePayloadItems(payload, "diagnostics", "diagnosticCount", diagnostics)
	payload["truncated"] = truncated || sizeTruncated
	return withResultSummary(toolJSON(out, true, payload), SummaryReturnedItems, len(diagnostics))
}

func (r *BuiltinRunner) prepareCodePosition(ctx context.Context, out Result, call Call, args codePositionArgs) (resolvedCodeTarget, lsp.Document, []string, lsp.DocumentState, *Result) {
	if unavailable := r.codeServiceUnavailable(out); unavailable != nil {
		return resolvedCodeTarget{}, lsp.Document{}, nil, lsp.DocumentState{}, unavailable
	}
	target, err := r.resolveCodeTarget(call, args.Path, args.Language, false)
	if err != nil {
		result := codeTargetError(out, err)
		return resolvedCodeTarget{}, lsp.Document{}, nil, lsp.DocumentState{}, &result
	}
	refreshed, failed := r.refreshCodeDocuments(ctx, out, call, target)
	if failed != nil {
		return resolvedCodeTarget{}, lsp.Document{}, nil, lsp.DocumentState{}, failed
	}
	text, lines, err := readCodeDocument(target.path)
	if err != nil {
		result := codeDocumentError(out, err)
		return resolvedCodeTarget{}, lsp.Document{}, nil, lsp.DocumentState{}, &result
	}
	document := lsp.Document{URI: codeFileURI(target.path), LanguageID: target.documentLanguageID, Text: text}
	state, err := r.codeLanguageService(ctx).SyncDocument(ctx, target.spec, document)
	if err != nil {
		result := codeServiceError(out, err)
		return resolvedCodeTarget{}, lsp.Document{}, nil, lsp.DocumentState{}, &result
	}
	return target, document, lines, codeStateAfterRefresh(state, refreshed), nil
}

func (r *BuiltinRunner) codeDocumentDiagnostics(ctx context.Context, target resolvedCodeTarget, uri string, state lsp.DocumentState) ([]lsp.Diagnostic, bool, error) {
	if target.language == "typescript" {
		items, err := r.typeScriptDocumentDiagnostics(ctx, target, uri)
		return items, err == nil, err
	}
	var report struct {
		Kind  string           `json:"kind"`
		Items []lsp.Diagnostic `json:"items"`
	}
	err := r.codeLanguageService(ctx).Request(ctx, target.spec, "textDocument/diagnostic", map[string]any{
		"textDocument": map[string]string{"uri": uri},
	}, &report)
	if err == nil && report.Kind != "unchanged" {
		return report.Items, true, nil
	}
	var responseErr *lsp.ResponseError
	if err != nil && (!errors.As(err, &responseErr) || responseErr.Code != -32601) {
		return nil, false, err
	}
	afterGeneration := uint64(0)
	if state.Changed {
		afterGeneration = state.PreviousDiagnosticGeneration
	}
	waitCtx, cancel := context.WithTimeout(ctx, codeDiagnosticWait)
	defer cancel()
	snapshot, ok, waitErr := r.codeLanguageService(ctx).PublishedDiagnostics(waitCtx, target.spec, uri, afterGeneration)
	if errors.Is(waitErr, context.DeadlineExceeded) {
		return nil, false, nil
	}
	if waitErr != nil {
		return nil, false, waitErr
	}
	return snapshot.Diagnostics, ok && (!state.Changed || snapshot.Generation > state.PreviousDiagnosticGeneration), nil
}

func decodeCodePositionArgs(out Result, raw json.RawMessage) (codePositionArgs, *Result) {
	var args codePositionArgs
	if err := decodeToolArgumentObject(raw, &args); err != nil {
		result := toolArgumentFailure(out, err)
		return args, &result
	}
	return args, validateCodePositionArgs(out, args)
}

func validateCodePositionArgs(out Result, args codePositionArgs) *Result {
	if strings.TrimSpace(args.Scope) != managedScopeProject {
		result := toolJSONError(out, "invalid_scope", "code tools require project scope")
		return &result
	}
	if strings.TrimSpace(args.Path) == "" || args.Line < 1 || args.Column < 1 {
		result := toolJSONError(out, "invalid_arguments", "path, line, and column are required")
		return &result
	}
	return nil
}

func codeTargetError(out Result, err error) Result {
	var unavailable *languageServerUnavailableError
	if errors.As(err, &unavailable) {
		return codeUnavailableError(out, unavailable)
	}
	if errors.Is(err, errProjectDirsRequired) || errors.Is(err, errProjectAbsolutePathRequired) || errors.Is(err, errProjectPathNotAllowed) || errors.Is(err, errProjectFilePathRequired) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return filePathError(out, managedScopeProject, err)
	}
	reason := "language_root_not_found"
	if strings.HasPrefix(err.Error(), "language_ambiguous:") {
		reason = "language_ambiguous"
	} else if strings.HasPrefix(err.Error(), "language_not_supported:") {
		reason = "language_not_supported"
	}
	return toolJSONError(out, reason, err.Error())
}

func (r *BuiltinRunner) codeServiceUnavailable(out Result) *Result {
	if r.languageService != nil {
		return nil
	}
	result := toolJSONError(out, "language_server_unavailable", "language service is not configured")
	return &result
}

func codeUnavailableError(out Result, unavailable *languageServerUnavailableError) Result {
	hint := unavailable.hint
	if hint == "" {
		hint = "Reinstall Pudding or configure " + unavailable.server + ", then retry. Pudding does not download language servers at runtime."
	}
	payload := map[string]any{
		"ok":       false,
		"reason":   "language_server_unavailable",
		"language": unavailable.language,
		"server":   unavailable.server,
		"checked":  unavailable.checked,
		"hint":     hint,
	}
	return withResultSummary(toolJSON(out, false, payload), SummaryReturnedFields, len(payload))
}

func codeServiceError(out Result, err error) Result {
	reason := "language_server_protocol_error"
	switch {
	case errors.Is(err, context.Canceled):
		reason = "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "language_server_timeout"
	case errors.Is(err, lsp.ErrCapacity):
		reason = "language_server_capacity"
	case errors.Is(err, lsp.ErrClosed):
		reason = "language_server_unavailable"
	case errors.Is(err, lsp.ErrRequestNotSent), errors.Is(err, lsp.ErrProcessClosed), strings.Contains(err.Error(), "language server exited"):
		reason = "language_server_crashed"
	case strings.Contains(err.Error(), "initialize language server"):
		reason = "language_server_initialize_failed"
	case strings.Contains(err.Error(), "start language server"):
		reason = "language_server_start_failed"
	}
	return toolJSONError(out, reason, err.Error())
}

func codeDocumentError(out Result, err error) Result {
	reason := "language_server_protocol_error"
	if strings.Contains(err.Error(), "document_too_large") {
		reason = "document_too_large"
	}
	return toolJSONError(out, reason, err.Error())
}

func codeBasePayload(target resolvedCodeTarget) map[string]any {
	return map[string]any{
		"ok":           true,
		"server":       target.spec.Key.ServerKind,
		"language":     target.language,
		"languageRoot": target.languageRoot,
		"rootFallback": target.rootFallback,
	}
}

func boundedCodeResults(value, maximum int) (int, error) {
	if value == 0 {
		return defaultCodeResults, nil
	}
	if value < 1 || value > maximum {
		return 0, fmt.Errorf("max_results must be between 1 and %d", maximum)
	}
	return value, nil
}

func boundCodePayloadItems[T any](payload map[string]any, itemKey, countKey string, items []T) ([]T, bool) {
	payload[itemKey] = items
	payload[countKey] = len(items)
	encoded, err := json.Marshal(payload)
	if err != nil || len(encoded) <= maxCodeResultBytes {
		return items, false
	}
	payload["truncated"] = true
	low, high := 0, len(items)
	for low < high {
		middle := (low + high + 1) / 2
		payload[itemKey] = items[:middle]
		payload[countKey] = middle
		encoded, err = json.Marshal(payload)
		if err == nil && len(encoded) <= maxCodeResultBytes {
			low = middle
		} else {
			high = middle - 1
		}
	}
	items = items[:low]
	payload[itemKey] = items
	payload[countKey] = len(items)
	return items, true
}

func convertCodeLocations(projectDirs []string, encoding string, raw []rawLSPLocation, limit int) ([]codeLocation, int, bool) {
	converter := newCodeLocationConverter(projectDirs, encoding)
	locations := make([]codeLocation, 0, min(len(raw), limit))
	external := 0
	for _, item := range raw {
		location, ok := converter.convert(item)
		if !ok {
			external++
			continue
		}
		locations = append(locations, location)
	}
	locations = sortAndDedupeLocations(locations)
	truncated := len(locations) > limit
	if truncated {
		locations = locations[:limit]
	}
	return locations, external, truncated
}

func codeSeverityFilter(values []string) (map[string]bool, error) {
	filter := map[string]bool{}
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		switch value {
		case "error", "warning", "information", "hint":
			filter[value] = true
		default:
			return nil, fmt.Errorf("unsupported severity %q", value)
		}
	}
	return filter, nil
}

func codeDiagnosticSeverity(value int) string {
	switch value {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "information"
	case 4:
		return "hint"
	default:
		return "information"
	}
}

func codeSymbolKind(value int) string {
	kinds := []string{"", "file", "module", "namespace", "package", "class", "method", "property", "field", "constructor", "enum", "interface", "function", "variable", "constant", "string", "number", "boolean", "array", "object", "key", "null", "enumMember", "struct", "event", "operator", "typeParameter"}
	if value > 0 && value < len(kinds) {
		return kinds[value]
	}
	return "unknown"
}
