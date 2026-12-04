// This fixture speaks Codex App Server JSON-RPC and never executes tools.
package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"

	"github.com/teatak/pudding-core/internal/codexruntime"
)

func main() {
	var access strings.Builder
	if os.Getenv("ACCESS_TOKEN") != "" || codexruntime.WriteAccessToken(&access) != nil || access.String() != "fixture-active-account" {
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
	usage := func(last, total int) {
		tokens := func(n int) map[string]int {
			return map[string]int{"totalTokens": n, "inputTokens": n * 9 / 10, "cachedInputTokens": n / 5,
				"cacheWriteInputTokens": n / 10, "outputTokens": n / 10, "reasoningOutputTokens": n / 20}
		}
		notify("thread/tokenUsage/updated", map[string]any{"threadId": thread, "turnId": turn,
			"tokenUsage": map[string]any{"last": tokens(last), "total": tokens(total), "modelContextWindow": 100000}})
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	resumed := false
	for scanner.Scan() {
		var msg struct {
			ID     any
			Method string
			Params struct {
				ThreadID string `json:"threadId"`
				Input    []struct{ Text string }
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
			if resumed && msg.Params.ThreadID != thread {
				os.Exit(3)
			}
			reply(msg.ID, map[string]any{"thread": map[string]string{"id": thread}})
		case "turn/start":
			input := msg.Params.Input[len(msg.Params.Input)-1].Text
			reply(msg.ID, map[string]any{"turn": map[string]string{"id": turn, "status": "inProgress"}})
			switch {
			case input == "subsession fresh question":
				clean := !resumed
				for _, part := range msg.Params.Input {
					if strings.Contains(part.Text, "subsession first question") || strings.Contains(part.Text, "second answer from resumed Codex") {
						clean = false
					}
				}
				if clean {
					text("fresh Codex context")
					complete("completed")
				} else {
					complete("failed")
				}
			case input == "subsession first question" && !resumed:
				usage(10000, 10000)
				usage(12000, 22000)
				usage(15000, 37000)
				text("first answer from Codex")
				complete("completed")
			case input == "subsession follow-up" && resumed:
				usage(15000, 37000) // replay the last known snapshot
				usage(4000, 41000)
				usage(4000, 41000)
				usage(4000, 45000) // same-sized new call
				text("second answer from resumed Codex")
				complete("completed")
			case input == "subsession retry":
				retrying := false
				for _, part := range msg.Params.Input {
					if strings.HasPrefix(part.Text, "Original request for this retry") {
						retrying = true
					}
				}
				if resumed && retrying {
					text("retried the original request on the resumed Codex thread")
					complete("completed")
				} else {
					complete("failed")
				}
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
