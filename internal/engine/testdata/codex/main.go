// This fixture speaks Codex App Server JSON-RPC and never executes tools.
package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
)

func main() {
	if os.Getenv("ACCESS_TOKEN") != "fixture-active-account" {
		os.Exit(2)
	}
	const thread, turn = "fixture-thread", "fixture-turn"
	encoder := json.NewEncoder(os.Stdout)
	reply := func(id any, result any) { _ = encoder.Encode(map[string]any{"id": id, "result": result}) }
	notify := func(method string, params any) {
		_ = encoder.Encode(map[string]any{"method": method, "params": params})
	}
	complete := func(status string) {
		notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]string{"id": turn, "status": status}})
	}
	text := func(value string) {
		notify("item/agentMessage/delta", map[string]string{"threadId": thread, "turnId": turn, "itemId": "response", "delta": value})
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	resumed := false
	for scanner.Scan() {
		var msg struct {
			ID     any
			Method string
			Params struct {
				Input []struct{ Text string }
			}
			Result struct{ Decision string }
		}
		if json.Unmarshal(scanner.Bytes(), &msg) != nil {
			os.Exit(2)
		}
		switch msg.Method {
		case "initialize":
			reply(msg.ID, map[string]any{})
		case "thread/start", "thread/resume":
			resumed = msg.Method == "thread/resume"
			reply(msg.ID, map[string]any{"thread": map[string]string{"id": thread}})
		case "turn/start":
			input := msg.Params.Input[len(msg.Params.Input)-1].Text
			reply(msg.ID, map[string]any{"turn": map[string]string{"id": turn, "status": "inProgress"}})
			switch {
			case strings.HasSuffix(input, "permission-test"):
				_ = encoder.Encode(map[string]any{"id": "permission", "method": "item/commandExecution/requestApproval",
					"params": map[string]string{"threadId": thread, "turnId": turn, "itemId": "fixture-item", "command": "echo fixture", "reason": "Fixture approval"}})
			case strings.HasSuffix(input, "crash") && !resumed:
				complete("failed")
			default:
				text("fixture reply " + input)
				complete("completed")
			}
		case "turn/interrupt":
			reply(msg.ID, map[string]any{})
			complete("interrupted")
		case "":
			if msg.ID == "permission" && msg.Result.Decision != "cancel" {
				text("approval decision " + msg.Result.Decision)
				complete("completed")
			}
		}
	}
}
