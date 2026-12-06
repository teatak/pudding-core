// This fixture speaks Codex App Server JSON-RPC and never executes tools.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/teatak/pudding-core/internal/codexruntime"
)

func main() {
	checkToken := func() {
		var access strings.Builder
		if os.Getenv("ACCESS_TOKEN") != "" || codexruntime.WriteAccessToken(&access) != nil || access.String() != "fixture-active-account" {
			os.Exit(2)
		}
	}
	checkToken()
	const thread = "fixture-thread"
	turns := 0
	turn := "fixture-turn"
	sessionApproved := map[string]bool{}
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
	pendingCommand := ""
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
			checkToken()
			turns++
			turn = fmt.Sprintf("fixture-turn-%d", turns)
			continued := resumed || turns > 1
			input := msg.Params.Input[len(msg.Params.Input)-1].Text
			if strings.HasPrefix(input, "Collaboration request from another conversation.") {
				header, payload, ok := strings.Cut(input, "\n")
				var request struct {
					SourceSessionID string `json:"source_session_id"`
					SourceTurnID    string `json:"source_turn_id"`
					Prompt          string `json:"prompt"`
				}
				if !ok || !strings.Contains(header, "existing permissions") || json.Unmarshal([]byte(payload), &request) != nil || request.SourceSessionID == "" || request.SourceTurnID == "" || request.Prompt == "" {
					os.Exit(4)
				}
				input = request.Prompt
			}
			reply(msg.ID, map[string]any{"turn": map[string]string{"id": turn, "status": "inProgress"}})
			switch {
			case input == "subsession fresh question":
				clean := !continued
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
			case input == "subsession first question" && !continued:
				usage(10000, 10000)
				usage(12000, 22000)
				usage(15000, 37000)
				text("first answer from Codex")
				complete("completed")
			case input == "subsession follow-up" && continued:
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
				if continued && retrying {
					text("retried the original request on the resumed Codex thread")
					complete("completed")
				} else {
					complete("failed")
				}
			case strings.HasSuffix(input, "permission-test"):
				const cmd = "echo fixture"
				if sessionApproved[cmd] {
					text("approval reused in session")
					complete("completed")
					continue
				}
				pendingCommand = cmd
				_ = encoder.Encode(map[string]any{
					"id":     "permission",
					"method": "item/commandExecution/requestApproval",
					"params": map[string]any{
						"kind":           "command",
						"threadId":       thread,
						"turnId":         turn,
						"itemId":         "fixture-item",
						"command":        "/bin/sh -lc 'echo fixture'",
						"commandActions": []map[string]string{{"type": "unknown", "command": cmd}},
						"availableDecisions": []any{
							"accept",
							map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": []string{"echo", "fixture"}}},
							"cancel",
						},
						"reason": "Fixture approval",
					},
				})
			case strings.HasSuffix(input, "crash") && !continued:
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
				if msg.Result.Decision == "acceptForSession" && pendingCommand != "" {
					sessionApproved[pendingCommand] = true
				}
				pendingCommand = ""
				text("approval decision " + msg.Result.Decision)
				complete("completed")
			}
		}
	}
}
