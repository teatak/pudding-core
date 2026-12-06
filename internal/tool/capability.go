package tool

import (
	"encoding/json"
	"strings"

	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

const (
	RequestCapability       = "builtin_request_capability"
	legacyRequestCapability = "request_capability"
)

// IsRequestCapability accepts live requests from clients with either tool name.
// Retire the old name in the first maintenance release at least six calendar months
// after the first stable Desktop release with the new name. See docs/agent-modes-design.md.
func IsRequestCapability(name string) bool {
	return name == RequestCapability || name == legacyRequestCapability
}

type CapabilityRequest struct {
	TargetMode       store.AgentMode `json:"targetMode"`
	Reason           string          `json:"reason"`
	ProjectDirs      []string        `json:"projectDirs,omitempty"`
	NeedsProjectDir  bool            `json:"needsProjectDir,omitempty"`
	SuggestedDirName string          `json:"suggestedDirName,omitempty"`
	Risk             string          `json:"risk,omitempty"`
}

func RequestCapabilityDefinition() provider.ToolDef {
	return provider.ToolDef{
		Name:        RequestCapability,
		Description: "Request Work capability for browser and connected-service operations, or Code capability for files, commands, tests, and Git. Code includes Work, so requesting Work while already in Code is allowed as a no-op and returns an already_available notice without changing mode or requesting approval. Code can use a session-isolated temporary workspace without a Project. When already in Code mode, request Code only when a specific additional absolute project directory is needed. The user may approve only for the current turn or save directory access for this conversation across restarts until revoked or the conversation is deleted. This does not persist command execution approvals.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"targetMode":{"type":"string","enum":["work","code"],"description":"Use work for browser or connected-service operations, and code for files, commands, tests, or Git. Code already includes Work; a Code-to-Work request only reports that Work is already available and keeps Code active."},"reason":{"type":"string","description":"Why the requested capability is needed."},"projectDirs":{"type":"array","items":{"type":"string"},"description":"Code mode only: optional absolute project directories requested. Use attached local folder paths exactly when the user provided them. Leave empty to use Pudding's session-isolated temporary workspace. When already in Code mode, call only with specific additional directories; do not call with an empty list to confirm existing access. Do not request /tmp or /private/tmp for temporary files: use $TMPDIR inside a command or builtin_temp_workspace(action=\"open\") for files shared across tools."},"needsProjectDir":{"type":"boolean","description":"Code mode only: set true to suggest choosing a project directory when no concrete directory is known; the user may still continue with the temporary workspace."},"suggestedDirName":{"type":"string","description":"Code mode only: optional short suggested folder name shown by the directory picker."},"risk":{"type":"string","description":"Potential side effects or privacy/local file risks."}},"required":["targetMode","reason"],"additionalProperties":false}`),
		Capability:  store.ModeChat,
	}
}

func DefinitionsForMode(mode store.AgentMode, defs []provider.ToolDef) []provider.ToolDef {
	return CoreDefinitionsForMode(mode, defs)
}

func ToolDefAllowedForMode(mode store.AgentMode, def provider.ToolDef) bool {
	mode = store.NormalizeAgentMode(mode)
	if !store.ValidAgentMode(mode) {
		mode = store.ModeChat
	}
	if def.Name == RequestCapability {
		return true
	}
	required := store.NormalizeAgentMode(def.Capability)
	if required == "" {
		required = store.ModeCode
	}
	return store.AgentModeRank(mode) >= store.AgentModeRank(required)
}

func RequiredModeForName(name string) store.AgentMode {
	name = NormalizeLegacyContentTool(name)
	if IsSubtaskTool(name) {
		return store.ModeWork
	}
	if name == RequestCapability || name == PluginLoad || name == PluginUnload {
		return store.ModeChat
	}
	if strings.HasPrefix(name, pluginMCPToolPrefix) {
		return store.ModeWork
	}
	if name == RequestUserInput {
		return store.ModeChat
	}
	for _, def := range BuiltinDefinitions() {
		if def.Name == name {
			mode := store.NormalizeAgentMode(def.Capability)
			if mode != "" {
				return mode
			}
			break
		}
	}
	return store.ModeCode
}

func NameAllowedForMode(mode store.AgentMode, name string) bool {
	mode = store.NormalizeAgentMode(mode)
	if !store.ValidAgentMode(mode) {
		mode = store.ModeChat
	}
	if name == RequestCapability || name == PluginLoad || name == PluginUnload {
		return true
	}
	return store.AgentModeRank(mode) >= store.AgentModeRank(RequiredModeForName(name))
}

func HasDefinition(defs []provider.ToolDef, name string) bool {
	for _, def := range defs {
		if def.Name == name {
			return true
		}
	}
	return false
}
