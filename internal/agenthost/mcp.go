// Package agenthost defines the private MCP interface shared by Codex and Antigravity.
package agenthost

// Keep the injected server separate from the user's external "pudding" MCP.
// Codex merges same-name configurations and Antigravity may prefer the external one.
const (
	Name          = "pudding_host"
	DiscoverTools = "discover_tools"
	RunTool       = "run_tool"
)

func IsGateway(server, tool string) bool {
	return server == Name && (tool == DiscoverTools || tool == RunTool)
}
