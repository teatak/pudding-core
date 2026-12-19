package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// Only these operations can run without a model turn. Use the same projection
// for the Live declaration and for checking untrusted arguments at execution.
type liveOperation struct {
	description string
	fields      string
	actions     []string
}

var liveOperations = map[string]liveOperation{
	tool.TimeGetCurrent:    {"Read this computer's current date and time. Omit timezone for local time.", "timezone", nil},
	tool.WeatherGet:        {"Get actual current weather or up to three days of forecasts. Ask for the city if unclear.", "location lang days", nil},
	tool.HistorySearch:     {"Find earlier text in this conversation by keyword.", "query", nil},
	tool.HistoryGetMessage: {"Read one text message by its exact ID from this conversation.", "message_id", nil},
	tool.AssistantMemory:   {"Search personal memories. Only specify project_id for an explicitly named project.", "action query memory_id project_id", []string{"search"}},
	tool.AssistantTaskList: {"Check the status, pending approvals, questions and results of previously assigned work.", "task_id", nil},
	tool.ScheduledTask:     {"List existing reminders and schedules for this conversation.", "action", []string{"list"}},
	tool.AssistantProject:  {"Find projects by name, or list sessions for an exact project_id. Clarify ambiguous names.", "action query project_id", []string{"list", "sessions"}},
	tool.SessionList:       {"Find conversations by title. Only search other projects when explicitly requested.", "query project_id all_projects", nil},
	tool.SessionRead:       {"Read recent text of one conversation explicitly identified by the user. Resolve ambiguity first.", "session_id", nil},
	tool.WebSearch:         {"Search the web for a single fact, with sources.", "query", nil},
	tool.WebFetch:          {"Read a short excerpt from a specific public web page.", "url", nil},
	tool.CameraCapture:     {"Take ONE camera photo only on explicit request. Set inspect=true only when asked to look at or describe it. Otherwise it is displayed locally in the call and chat.", "", nil},
	tool.DesktopScreenshot: {"Take ONE screenshot only on explicit request. Set inspect=true only when asked to look at or describe it. Otherwise it is displayed locally in the call and chat.", "display", nil},
	tool.MediaRead:         {"Look at a requested existing image in this conversation. Omit attachmentKey for the most recent image. Never recapture.", "attachmentKey", nil},
	tool.ArtifactList:      {"Find Studio items by kind.", "kind", nil},
	tool.PageRead:          {"Read a short excerpt of a specific mounted page.", "item_id offset", nil},
	tool.SheetRead:         {"Read a few rows or cells of a specific mounted sheet.", "item_id column_ids row_ids offset", nil},
}

func (e *Engine) AssistantLiveTools(ctx context.Context, sessionID string) ([]provider.ToolDef, error) {
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defs, err := e.sessionToolDefinitions(ctx, sessionID, initialMode(sess), true)
	if err != nil {
		return nil, err
	}
	var out []provider.ToolDef
	for _, def := range defs {
		op, ok := liveOperations[def.Name]
		if !ok || def.PluginID != "" {
			continue
		}
		if def.Name == tool.WebSearch || def.Name == tool.WebFetch {
			source, ok := e.config.(tool.WebConfigSource)
			if !ok {
				continue
			}
			feature := "search"
			if def.Name == tool.WebFetch {
				feature = "fetch"
			}
			provider, key, err := source.ResolveWebTool(ctx, feature)
			if err != nil || provider == "" || key == "" {
				continue
			}
		}
		var schema struct {
			Properties map[string]map[string]any `json:"properties"`
			Required   []string                  `json:"required,omitempty"`
		}
		if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
			return nil, err
		}
		fields := strings.Fields(op.fields)
		for key, p := range schema.Properties {
			if !slices.Contains(fields, key) {
				delete(schema.Properties, key)
				continue
			}
			if key == "action" {
				p["enum"] = op.actions
			}
		}
		if def.Name == tool.MediaRead {
			schema.Required = nil
		}
		if def.Name == tool.HistoryGetMessage || def.Name == tool.WeatherGet {
			schema.Required = fields[:1]
		}
		if def.Name == tool.CameraCapture || def.Name == tool.DesktopScreenshot {
			schema.Properties["inspect"] = map[string]any{"type": "boolean", "description": "Return one image to the voice model for requested visual analysis."}
		}
		def.Description = op.description
		schemaJSON := map[string]any{"type": "object", "properties": schema.Properties}
		if len(schema.Required) > 0 {
			schemaJSON["required"] = schema.Required
		}
		def.InputSchema = mustJSON(schemaJSON)
		out = append(out, def)
	}
	return out, nil
}

var errLiveOperation = errors.New("unavailable voice operation")

// The audio model cannot choose a mode, a plugin, a file source or a write
// action. Reject unexpected keys before decoding into case-insensitive structs.
func (e *Engine) CallAssistantLiveTool(ctx context.Context, sessionID, name, speech string, args json.RawMessage) (tool.Result, bool, error) {
	op, ok := liveOperations[name]
	if !ok || strings.TrimSpace(speech) == "" {
		return tool.Result{}, false, errLiveOperation
	}
	input := map[string]json.RawMessage{}
	if len(args) > 0 && (json.Unmarshal(args, &input) != nil || input == nil) {
		return tool.Result{}, false, errLiveOperation
	}
	var inspect bool
	if name == tool.CameraCapture || name == tool.DesktopScreenshot {
		if raw, ok := input["inspect"]; ok {
			if json.Unmarshal(raw, &inspect) != nil {
				return tool.Result{}, false, errLiveOperation
			}
			delete(input, "inspect")
		}
	}
	fields := strings.Fields(op.fields)
	for k := range input {
		if !slices.Contains(fields, k) {
			return tool.Result{}, false, errLiveOperation
		}
	}
	if len(op.actions) > 0 {
		var action string
		if json.Unmarshal(input["action"], &action) != nil || !slices.Contains(op.actions, action) {
			return tool.Result{}, false, errLiveOperation
		}
	}
	if name == tool.PageRead || name == tool.SheetRead {
		var id string
		if json.Unmarshal(input["item_id"], &id) != nil || id == "" {
			return tool.Result{}, false, errLiveOperation
		}
		mounts, err := e.store.ListStudioMounts(ctx, sessionID)
		if err != nil {
			return tool.Result{}, false, err
		}
		if !slices.ContainsFunc(mounts, func(m *store.StudioMount) bool { return m.ItemID == id }) {
			return tool.Result{}, false, errLiveOperation
		}
	}
	switch name {
	case tool.WeatherGet:
		var location string
		if json.Unmarshal(input["location"], &location) != nil || strings.TrimSpace(location) == "" {
			return tool.Result{}, false, errLiveOperation
		}
	case tool.DesktopScreenshot:
		var display int
		if raw, ok := input["display"]; ok && (json.Unmarshal(raw, &display) != nil || display < 0) {
			return tool.Result{}, false, errLiveOperation
		}
		input["display"] = mustJSON(display)
	case tool.MediaRead:
		var key string
		if raw, ok := input["attachmentKey"]; ok && json.Unmarshal(raw, &key) != nil {
			return tool.Result{}, false, errLiveOperation
		}
		if key == "" {
			messages, err := e.store.ListMessages(ctx, sessionID, 32)
			if err != nil {
				return tool.Result{}, false, err
			}
			for i := len(messages) - 1; i >= 0 && key == ""; i-- {
				images := store.AttachmentsFromParts(messages[i].Parts)
				for j := len(images) - 1; j >= 0; j-- {
					if tool.MediaReadSupportsImage(images[j].MIME) {
						key = images[j].AttachmentKey
						break
					}
				}
			}
			if key == "" {
				return tool.Result{}, false, store.ErrNotFound
			}
		}
		input = map[string]json.RawMessage{"attachmentKey": mustJSON(key), "source": mustJSON("attachment"), "purpose": mustJSON("reference")}
		inspect = true
	case tool.WebSearch:
		input["max_results"] = mustJSON(3)
	case tool.WebFetch:
		input["max_chars"] = mustJSON(1600)
	case tool.HistorySearch, tool.SessionRead, tool.SheetRead:
		input["limit"] = mustJSON(5)
	case tool.PageRead:
		input["limit"] = mustJSON(1200)
	}
	result, err := e.runDirectTool(ctx, sessionID, "", name, mustJSON(input), speech)
	return result, inspect, err
}

// Live media must work while a handoff is running or awaiting approval. Dispatch
// through the ordinary session policy and plugin checks, then commit a completed
// entry atomically. Never replace e.running, consume steers or drain the queue.
func (e *Engine) runLiveMedia(ctx context.Context, mode store.AgentMode, allowed []provider.ToolDef, call tool.Call, clientID, speech string) (tool.Result, error) {
	var parts turnPartAccumulator
	dispatch := func(op tool.Call) tool.Result {
		parts.AppendTool(provider.ToolCallChunk{Index: len(parts.parts), CallID: op.CallID, Name: op.Name, ArgsDelta: string(op.Args)})
		result, next, _ := e.dispatchToolCall(ctx, mode, allowed, nil, op)
		mode = next
		if result.CallID == "" {
			result.CallID = op.CallID
		}
		if result.ModelOutput == nil {
			if def, ok := providerToolDefinition(allowed, op.Name); ok {
				result.ModelOutput = def.ModelOutput
			}
		}
		// The result owns the chat attachment. Live delivers requested frames
		// separately; don't inject them into the background model's context.
		parts.AppendToolResult(result)
		return result
	}
	var result tool.Result
	if call.Name != tool.MediaRead && !tool.HasDefinition(allowed, call.Name) && e.plugins != nil {
		// Capture is optional and lazy. Never expose a general loader to Live.
		result = dispatch(tool.Call{SessionID: call.SessionID, TurnID: call.TurnID, CallID: store.NewID("call"), Name: tool.PluginLoad, Args: mustJSON(map[string]string{"plugin_id": plugin.BuiltinCaptureID})})
		if result.Ok {
			var err error
			allowed, err = e.toolDefinitions(ctx, call.SessionID, mode)
			if err != nil {
				return tool.Result{}, err
			}
			result = dispatch(call)
		}
	} else {
		result = dispatch(call)
	}
	note, err := e.store.RecordAssistantCall(context.WithoutCancel(ctx), store.WidgetNoticeInput{
		SessionID: call.SessionID, ClientMessageID: clientID, Text: speech, AssistantParts: parts.UncommittedParts(),
	})
	if err != nil {
		return tool.Result{}, err
	}
	if note.Event != nil {
		e.hub.Publish(*note.Event)
	}
	return result, nil
}

// Live only needs to know where the user must act, never the approval payload
// or form contents. Resolution stays with the ordinary desktop UI.
func (e *Engine) AssistantTurnWait(sessionID, turnID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.approvals {
		if !p.resolving && p.req.SessionID == sessionID && p.req.TurnID == turnID {
			return "approval_required"
		}
	}
	for _, p := range e.inputRequests {
		if p.SessionID == sessionID && p.TurnID == turnID && (p.Status == "waiting" || p.Status == "awaiting_user" || p.Status == "timeout") {
			return "input_required"
		}
	}
	return ""
}
