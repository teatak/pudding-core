package tool

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

func TestBuiltinToolSchemasUseProviderCompatibleRoots(t *testing.T) {
	defs := append(BuiltinDefinitions(),
		RequestCapabilityDefinition(),
		PluginLoadDefinition(),
		PluginUnloadDefinition([]string{plugin.BuiltinBrowserID}),
	)
	for _, def := range defs {
		t.Run(def.Name, func(t *testing.T) {
			var schema map[string]json.RawMessage
			if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			if string(schema["type"]) != `"object"` {
				t.Fatalf("tool input schema must have an object root: %s", def.InputSchema)
			}
			// Claude rejects root combinators, including through OpenAI-compatible
			// gateways. Nested unions remain valid; validate cross-field rules at execution.
			for _, keyword := range []string{"oneOf", "anyOf", "allOf"} {
				if _, present := schema[keyword]; present {
					t.Errorf("tool input schema has unsupported top-level %s", keyword)
				}
			}
		})
	}
}

func TestBuiltinToolsBelongToCoreOrPlugin(t *testing.T) {
	for _, def := range BuiltinDefinitions() {
		_, pluginTool := BuiltinPluginIDForTool(def.Name)
		pluginTool = pluginTool || IsPluginAPITool(def.Name)
		coreTool := IsCoreTool(def.Name)
		if pluginTool == coreTool {
			t.Fatalf("tool %s core=%v app=%v; want exactly one owner", def.Name, coreTool, pluginTool)
		}
	}
}

func TestBuiltinPluginDefinitionsListOwnedTools(t *testing.T) {
	definitions := make(map[string]provider.ToolDef)
	for _, def := range BuiltinDefinitions() {
		definitions[def.Name] = def
	}
	seen := make(map[string]bool)
	for _, def := range plugin.BuiltinDefinitions() {
		requiredMode := store.NormalizeAgentMode(store.AgentMode(def.RequiredMode))
		for _, ref := range def.Tools {
			owner, ok := BuiltinPluginIDForTool(ref.Name)
			if !ok || owner != def.ID {
				t.Fatalf("app %s lists unowned tool %s", def.ID, ref.Name)
			}
			toolDef, ok := definitions[ref.Name]
			if !ok {
				t.Fatalf("app %s lists undefined tool %s", def.ID, ref.Name)
			}
			if mode := store.NormalizeAgentMode(toolDef.Capability); mode != requiredMode {
				t.Fatalf("app %s requires %s but tool %s requires %s", def.ID, requiredMode, ref.Name, mode)
			}
			seen[ref.Name] = true
		}
	}
	if len(seen) != len(builtinPluginTools) {
		t.Fatalf("app definitions list %d tools, ownership map has %d", len(seen), len(builtinPluginTools))
	}
}

func TestCoreDefinitionsUseSmallStableCodeSurface(t *testing.T) {
	defs := BuiltinDefinitions()
	for _, removed := range []string{"builtin_project_inspect", "builtin_project_instructions", "builtin_git_status", "builtin_git_diff", "builtin_git_log"} {
		if HasDefinition(defs, removed) {
			t.Fatalf("removed project helper still exposed as a tool: %s", removed)
		}
	}
	first := CoreDefinitionsForMode(store.ModeCode, defs)
	second := CoreDefinitionsForMode(store.ModeCode, defs)
	if !reflect.DeepEqual(first, second) {
		t.Fatal("core tool definitions are not stable")
	}
	expected := []string{
		SessionList, SessionRead, SessionSend,
		AssistantProject, AssistantTaskDispatch, AssistantTaskList, AssistantTaskSend, AssistantRename, AssistantMemory, AssistantUserName,
		ScheduledTask, TimeGetCurrent, HistorySearch, HistoryGetMessage, SkillRead, WeatherGet, SetTurnTopic,
		RequestCapability, SetNextPrompt, PlanUpdate, CommandRun, CommandSession, MediaRead,
		FileList, AttachmentExport, AttachmentPresent, FileStat, FileSearch, FileSlice,
		FileWrite, FilePatch, FileDelete, FileMove, FileCopy,
		GitStage, GitUnstage, GitCommit,
		CodeSymbols, CodeDefinition, CodeReferences, CodeDiagnostics, CodeRename,
	}
	for _, name := range expected {
		if !HasDefinition(first, name) {
			t.Fatalf("Code Core missing %s", name)
		}
	}
	for _, name := range []string{WebSearch, WebFetch, CameraCapture, DesktopScreenshot, BrowserOpen, RESTRequest, SkillValidate, PluginSave} {
		if HasDefinition(first, name) {
			t.Fatalf("App tool %s leaked into Code Core", name)
		}
	}
	// Assistant-only tools, including project preparation, are removed by the
	// engine from ordinary and child sessions.
	if len(first) != len(expected) {
		t.Fatalf("Code Core tool count = %d, want exactly %d approved tools", len(first), len(expected))
	}
}

func TestFilePatchSchemaAllowsContentLocationByDefault(t *testing.T) {
	def := definitionByName(t, BuiltinDefinitions(), FilePatch)
	var schema map[string]any
	if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	properties := schema["properties"].(map[string]any)
	scopes := properties["scope"].(map[string]any)["enum"]
	if !reflect.DeepEqual(scopes, []any{"project", "temp", "widget"}) {
		t.Fatalf("unexpected patch scopes: %v", scopes)
	}
	file := properties["files"].(map[string]any)["items"].(map[string]any)
	hunk := file["properties"].(map[string]any)["hunks"].(map[string]any)["items"].(map[string]any)
	if required, ok := hunk["required"]; ok {
		t.Fatalf("content-only hunks must not require a position or a single content format: %v", required)
	}
	hunkProperties := hunk["properties"].(map[string]any)
	for _, field := range []string{"old_text", "new_text", "old_lines", "new_lines"} {
		if _, ok := hunkProperties[field]; !ok {
			t.Fatalf("hunk schema missing %s", field)
		}
	}
	for name, option := range map[string]any{"diff": properties["relocate"], "hunk": hunkProperties["relocate"]} {
		if option.(map[string]any)["default"] != true {
			t.Fatalf("%s must advertise relocation enabled by default: %v", name, option)
		}
	}
	if hunkProperties["start_line"].(map[string]any)["minimum"] != float64(1) {
		t.Fatal("explicit line hints must remain one-based")
	}
}

func TestFileToolDescriptionsExplainLineSafePatchWorkflow(t *testing.T) {
	descriptions := make(map[string]string)
	for _, definition := range BuiltinDefinitions() {
		descriptions[definition.Name] = definition.Description
	}
	if !strings.Contains(descriptions[FileSlice], "nextStart") || !strings.Contains(descriptions[FileSlice], "partial slice") {
		t.Fatalf("file slice must explain continuation and partial reads: %q", descriptions[FileSlice])
	}
	if !strings.Contains(descriptions[FileSlice], "numberedContent") || !strings.Contains(descriptions[FileSlice], "old_lines") {
		t.Fatalf("file slice must explain how to construct patch hunks: %q", descriptions[FileSlice])
	}
	if !strings.Contains(descriptions[FilePatch], "builtin_file_slice.numberedContent") || !strings.Contains(descriptions[FilePatch], "include_hash=true") || !strings.Contains(descriptions[FilePatch], "fresh numbered slice") {
		t.Fatalf("file patch must explain the line-safe workflow: %q", descriptions[FilePatch])
	}
}

func TestHistoryReadSchemaExposesFocusedSnapshotSelectors(t *testing.T) {
	def := definitionByName(t, BuiltinDefinitions(), HistoryGetMessage)
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
		OneOf []json.RawMessage `json:"oneOf"`
	}
	if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.OneOf) != 0 || !strings.Contains(def.Description, "exactly one selector") {
		t.Fatalf("history selector schema must use provider-compatible flat properties: schema=%s description=%q", def.InputSchema, def.Description)
	}
	for _, selector := range []string{"message_id", "turn_id", "result_ref"} {
		if !strings.Contains(def.Description, selector) {
			t.Fatalf("history description omits selector %s", selector)
		}
	}
	if !reflect.DeepEqual(schema.Properties["unit"].Enum, []string{"chars", "lines", "items"}) {
		t.Fatal("history unit schema and implementation disagree")
	}
	for _, name := range []string{"message_id", "turn_id", "result_ref", "field", "query", "offset", "limit", "session_id"} {
		if _, ok := schema.Properties[name]; !ok {
			t.Fatalf("missing history selector: %s", name)
		}
	}
}

func TestFileSearchDescriptionMatchesContextLinesLimit(t *testing.T) {
	def := definitionByName(t, BuiltinDefinitions(), FileSearch)
	var schema struct {
		Properties map[string]struct {
			Minimum     int    `json:"minimum"`
			Maximum     int    `json:"maximum"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	field := schema.Properties["context_lines"]
	if field.Minimum != 0 || field.Maximum != maxFileSearchContextLines || !strings.Contains(field.Description, "0-5") || !strings.Contains(field.Description, "builtin_file_slice") || !strings.Contains(def.Description, "0-5") {
		t.Fatal("context_lines range and recovery must be explicit in the model-facing definition")
	}
}

func TestPlanUpdateIsAvailableInWorkAndCodeOnly(t *testing.T) {
	defs := BuiltinDefinitions()
	if !IsCoreTool(PlanUpdate) {
		t.Fatal("PlanUpdate must be registered as a core tool")
	}
	if HasDefinition(CoreDefinitionsForMode(store.ModeChat, defs), PlanUpdate) {
		t.Fatal("PlanUpdate must not be exposed in Chat Core")
	}
	for _, mode := range []store.AgentMode{store.ModeWork, store.ModeCode} {
		if !HasDefinition(CoreDefinitionsForMode(mode, defs), PlanUpdate) {
			t.Fatalf("PlanUpdate missing from %s Core", mode)
		}
	}
}

func TestMediaReadSchemaExposesFileSourceOnlyInCode(t *testing.T) {
	defs := BuiltinDefinitions()
	for _, mode := range []store.AgentMode{store.ModeChat, store.ModeWork, store.ModeCode} {
		def := definitionByName(t, CoreDefinitionsForMode(mode, defs), MediaRead)
		var schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if got := schema.Properties["purpose"].Enum; len(got) != 2 || got[0] != MediaPurposeReference || got[1] != MediaPurposeObservation {
			t.Fatalf("%s image purposes missing: %v", mode, got)
		}
	}
	for _, mode := range []store.AgentMode{store.ModeChat, store.ModeWork} {
		def := definitionByName(t, CoreDefinitionsForMode(mode, defs), MediaRead)
		if strings.Contains(string(def.InputSchema), `"file"`) || strings.Contains(string(def.InputSchema), `"scope"`) {
			t.Fatalf("%s media schema exposed file access: %s", mode, def.InputSchema)
		}
	}
	def := definitionByName(t, CoreDefinitionsForMode(store.ModeCode, defs), MediaRead)
	if !strings.Contains(string(def.InputSchema), `"file"`) || !strings.Contains(string(def.InputSchema), `"scope"`) {
		t.Fatalf("Code media schema is missing file access: %s", def.InputSchema)
	}
}

func TestAttachmentPresentAdvertisesOnlyCallableScopes(t *testing.T) {
	ctx := context.Background()
	host := acp.WithArtifactSession(ctx, "00000000-0000-4000-8000-000000000001")
	runner := NewBuiltinRunner()
	for _, tc := range []struct {
		ctx  context.Context
		mode store.AgentMode
		want []string
	}{
		{ctx, store.ModeChat, nil}, {ctx, store.ModeWork, nil}, {ctx, store.ModeCode, []string{"project", "temp"}},
		{host, store.ModeChat, []string{"antigravity"}}, {host, store.ModeWork, []string{"antigravity"}},
		{host, store.ModeCode, []string{"project", "temp", "antigravity"}},
	} {
		defs, err := runner.Definitions(tc.ctx, "session")
		if err != nil {
			t.Fatal(err)
		}
		defs = CoreDefinitionsForMode(tc.mode, defs)
		if tc.want == nil {
			if HasDefinition(defs, AttachmentPresent) {
				t.Fatalf("unbound %s session offers image delivery", tc.mode)
			}
			continue
		}
		var schema struct {
			Properties struct{ Scope struct{ Enum []string } }
		}
		if err := json.Unmarshal(definitionByName(t, defs, AttachmentPresent).InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(schema.Properties.Scope.Enum, tc.want) {
			t.Fatalf("%s scopes = %v, want %v", tc.mode, schema.Properties.Scope.Enum, tc.want)
		}
	}
}

func TestCoreDefinitionsIncludeRuntimeRequestUserInputOnly(t *testing.T) {
	defs := []provider.ToolDef{
		{Name: RequestUserInput, Capability: store.ModeChat},
		{Name: "canvas_markdown", Capability: store.ModeChat},
		{Name: "external_tool", Capability: store.ModeWork},
	}
	got := CoreDefinitionsForMode(store.ModeCode, defs)
	if !HasDefinition(got, RequestUserInput) {
		t.Fatalf("runtime Chat Core tool missing: %v", toolNames(got))
	}
	if HasDefinition(got, "canvas_markdown") || HasDefinition(got, "external_tool") {
		t.Fatalf("non-Core dynamic tools leaked into Core: %v", toolNames(got))
	}
}

func TestDefaultCodeToolSchemaReduction(t *testing.T) {
	defs := BuiltinDefinitions()
	defaults := append(CoreDefinitionsForMode(store.ModeCode, defs), PluginLoadDefinition())
	full := []provider.ToolDef{RequestCapabilityDefinition(), PluginLoadDefinition()}
	for _, def := range defs {
		if ToolDefAllowedForMode(store.ModeCode, def) {
			full = append(full, def)
		}
	}
	defaultJSON, _ := json.Marshal(defaults)
	fullJSON, _ := json.Marshal(full)
	reduction := 1 - float64(len(defaultJSON))/float64(len(fullJSON))
	t.Logf("Code tool schema: core=%d tools/%d bytes full=%d tools/%d bytes reduction=%.1f%%", len(defaults), len(defaultJSON), len(full), len(fullJSON), reduction*100)
	if reduction < 0.25 {
		t.Fatalf("Code Core schema reduction %.1f%%, want >= 25%%", reduction*100)
	}
}

func toolNames(defs []provider.ToolDef) []string {
	names := make([]string, len(defs))
	for index, def := range defs {
		names[index] = def.Name
	}
	return names
}

func definitionByName(t *testing.T, defs []provider.ToolDef, name string) provider.ToolDef {
	t.Helper()
	for _, def := range defs {
		if def.Name == name {
			return def
		}
	}
	t.Fatalf("definition %s not found", name)
	return provider.ToolDef{}
}
