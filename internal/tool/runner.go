// Package tool owns tool declarations and execution.
package tool

import (
	"context"
	"encoding/json"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/modeloutput"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

// ReadOnlyRoot grants read-only file access to one real directory outside
// ProjectDirs (such as the active Codex account's built-in skills/.system).
// Engine-owned only; never populated from model arguments.
type ReadOnlyRoot struct {
	Root        string
	BoundaryDir string
}

type Call struct {
	SessionID           string
	TurnID              string
	CallID              string
	Name                string
	ToolKind            string // Agent-reported presentation only. Never used to authorize or dispatch a call.
	Args                json.RawMessage
	Mode                store.AgentMode
	ProjectDirs         []string
	ReadOnlyRoots       []ReadOnlyRoot // Engine-owned read-only roots for file read tools; never tool input.
	CommandSandbox      CommandSandboxMode
	CommandArtifactDir  string // Engine-resolved current-session artifacts; never tool input.
	CommandScratchDir   string // Runner-owned session temp root, shared with file tools.
	CommandDiagnostics  bool   // Engine-owned developer opt-in; never tool input or authorization.
	CommandStateKey     string
	CommandProjectRoots []string             // Registered project only. ProjectDirs can also include temporary grants.
	CommandGrant        *CommandSessionGrant // Engine-owned prepared invocation, never tool input.
	powerShellRead      *powerShellRead      // One validated, sandbox-only invocation. Never decoded from tool arguments.
	FileCopyGrant       *FileCopyPlan        // Engine-approved exact endpoints; never tool input.
	ScratchPatch        bool                 // Set by the engine only after the entire batch resolves inside this session's scratch.
}

type CommandSandboxMode string

const (
	// The zero value requests the project sandbox so production runners fail closed.
	CommandSandboxEnforce CommandSandboxMode = ""
	CommandSandboxBypass  CommandSandboxMode = "bypass"
	// Only commandRun may translate this to a pinned, shell-free invocation.
	CommandSandboxHostQuery CommandSandboxMode = "host_query"
)

type Result struct {
	Approval    *event.ToolApproval `json:"-"`
	MCPResult   json.RawMessage     `json:"mcpResult,omitempty"`
	ModelOutput *modeloutput.Spec
	CallID      string
	Name        string
	Ok          bool
	Content     string
	// Attachments are user-visible tool artifacts persisted with the tool result.
	Attachments []store.Attachment
	// ContextAttachments are appended to canonical turn output and replayed to the model.
	ContextAttachments []store.Attachment
	SummaryKind        string
	SummaryCount       int
	// EndpointPluginID identifies the plugin selected for a shared REST or GraphQL call.
	EndpointPluginID string `json:"-"`
}

const (
	SummaryReturnedFields  = "returned_fields"
	SummaryReturnedItems   = "returned_items"
	SummaryReadChars       = "read_chars"
	SummaryReadFiles       = "read_files"
	SummaryChangedLines    = "changed_lines"
	SummaryCancelled       = "cancelled"
	SummaryHandoffSteered  = "handoff_steered"
	SummaryHandoffDecision = "handoff_decision"
)

type Runner interface {
	Definitions(ctx context.Context, sessionID string) ([]provider.ToolDef, error)
	Call(ctx context.Context, call Call) Result
}

type PluginScopedDefinitionRunner interface {
	DefinitionsForPlugins(ctx context.Context, sessionID string, pluginIDs []string) ([]provider.ToolDef, error)
}

type ApprovalDetailsProvider interface {
	ApprovalDetails(ctx context.Context, call Call) (map[string]any, error)
}

type SessionResourceCleaner interface {
	CloseSession(sessionID string)
}

// ProjectResourceCleaner discards project build caches on root changes, merges and removal.
type ProjectResourceCleaner interface {
	RevokeCommandProject(projectID string) error
}

type ResourceCloser interface {
	Close() error
}

type CommandProcessScope uint8

const (
	AllCommandProcesses CommandProcessScope = iota
	ExplicitBackgroundProcesses
)

type BackgroundProcessController interface {
	ListCommandProcesses(sessionID string, scope CommandProcessScope) []BackgroundProcessSnapshot
	RunningCommandCount(sessionID string, scope CommandProcessScope) int
	ReadBackgroundProcess(sessionID, processID string, offset int64, maxBytes, tailBytes int) (BackgroundProcessLogSnapshot, error)
	StopBackgroundProcess(sessionID, processID string) (BackgroundProcessSnapshot, error)
}
