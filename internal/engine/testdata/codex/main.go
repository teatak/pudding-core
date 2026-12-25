// This fixture speaks Codex App Server JSON-RPC. Orchestration exercises
// the test server's real Pudding tools over its private host endpoint.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/engine/testdata/host"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "hold-stdout" {
		time.Sleep(20 * time.Second)
		return
	}
	// The app-server must not inherit the parent CLI's history database.
	if !filepath.IsAbs(os.Getenv("CODEX_HOME")) || os.Getenv("CODEX_SQLITE_HOME") != "" {
		os.Exit(18)
	}
	i := slices.Index(os.Args, "agents.enabled=false")
	if i < 1 || os.Args[i-1] != "-c" {
		panic("the ChatGPT plan must disable Codex native subagents")
	}
	var workAccount bool
	checkToken := func() {
		var access strings.Builder
		if os.Getenv("ACCESS_TOKEN") != "" || codexruntime.WriteAccessToken(&access) != nil || (access.String() != "fixture-active-account" && access.String() != "fixture-work-account") {
			os.Exit(2)
		}
		workAccount = access.String() == "fixture-work-account"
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
	var hostURL string
	var sharedTask string
	var ephemeral, planned, executedHere bool
	pendingCommand := ""
	const fixtureCommand = "/bin/sh -lc 'echo fixture'"
	for scanner.Scan() {
		var msg struct {
			ID     any
			Method string
			Params struct {
				ThreadID                               string `json:"threadId"`
				Model, Effort, Sandbox, ApprovalPolicy string
				Ephemeral                              bool
				Config                                 struct {
					Servers map[string]struct{ URL string } `json:"mcp_servers"`
				}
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
			result := map[string]any{"thread": map[string]string{"id": thread}}
			hostURL = msg.Params.Config.Servers["pudding_host"].URL
			if len(msg.Params.Config.Servers) > 0 && (len(msg.Params.Config.Servers) != 1 || hostURL == "") {
				os.Exit(21)
			}
			ephemeral = msg.Params.Ephemeral
			if ephemeral || msg.Params.Sandbox == "read-only" && msg.Params.ApprovalPolicy == "never" {
				if ephemeral && resumed || msg.Params.Sandbox != "read-only" || msg.Params.ApprovalPolicy != "never" {
					os.Exit(9)
				}
				result["sandbox"] = map[string]any{"type": "readOnly", "networkAccess": false}
				result["approvalPolicy"] = "never"
			}
			if resumed && msg.Params.ThreadID != thread {
				os.Exit(3)
			}
			reply(msg.ID, result)
		case "turn/start":
			checkToken()
			if msg.Params.Model == "work-model" && !workAccount {
				os.Exit(25)
			}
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
			case strings.HasSuffix(input, "account probe"):
				text(fmt.Sprintf("work=%t continued=%t", workAccount, continued))
				complete("completed")
			case strings.HasPrefix(input, "Review a single proposed operation"):
				if !ephemeral || continued || hostURL != "" || len(msg.Params.Input) != 1 || msg.Params.Effort != "low" {
					os.Exit(17)
				}
				text("ASK\nHost access needs confirmation.")
				usage(20, 20)
				complete("completed")
			case strings.Contains(input, "<git_diff>"):
				text("fixture reply " + msg.Params.Effort + " " + input)
				complete("completed")
			case strings.HasSuffix(input, host.InspectPlan):
				// The interrupt left the first request on this thread. The
				// revision adds only the new guidance and replacement plan.
				var guidance int
				for _, part := range msg.Params.Input {
					if strings.Contains(part.Text, "handoff fixture") {
						os.Exit(16)
					}
					if part.Text == "Only inspect now" {
						guidance++
					}
				}
				if !ephemeral || !continued || guidance != 1 {
					os.Exit(16)
				}
				receipt, err := host.VerifyNotes(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN"), "original")
				if err != nil {
					panic(err)
				}
				if err := host.SubmitReview(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN"), receipt); err != nil {
					panic(err)
				}
				complete("completed")
			case strings.HasPrefix(input, "Implementation plan from the planner"):
				var all string
				for _, part := range msg.Params.Input {
					all += part.Text
				}
				revision := strings.HasSuffix(input, host.ReworkPlan)
				if hostURL == "" || msg.Params.Model != "fixture-model" || msg.Params.Effort != "low" || !revision && !strings.HasSuffix(input, host.Plan) {
					os.Exit(10)
				}
				if sharedTask != "" {
					if ephemeral || !planned || !continued || msg.Params.ThreadID != thread {
						os.Exit(22)
					}
					all = host.SharedInput(sharedTask, all)
					executedHere = true
					usage(100, 200)
				} else {
					if !ephemeral || continued != revision {
						os.Exit(10)
					}
					usage(100, 100)
				}
				text("private executor text")
				receipt, err := host.Execute(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN"), all)
				if err != nil {
					panic(err)
				}
				if strings.Contains(all, "handoff fixture steer") || strings.Contains(all, "handoff fixture revise") || strings.Contains(all, "handoff fixture cancel") {
					continue // only turn/interrupt may finish these cases
				}
				if receipt != "" {
					if err := host.SubmitReview(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN"), receipt); err != nil {
						panic(err)
					}
				}
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]string{"type": "agentMessage", "id": "final", "text": "private executor text"}})
				complete("completed")
			case strings.HasPrefix(input, "handoff fixture "):
				// The API test uses a temporary HOME with a separate .codex profile.
				rel, err := filepath.Rel(os.Getenv("HOME"), os.Getenv("CODEX_HOME"))
				if err != nil || !filepath.IsLocal(rel) || rel == "." || rel == ".codex" {
					os.Exit(19)
				}
				if ephemeral || hostURL == "" || continued || (msg.Params.Model != "fixture-model" && msg.Params.Model != "fixture-planner") {
					os.Exit(13)
				}
				if strings.HasSuffix(input, " shared") {
					if msg.Params.Effort != "high" || msg.Params.ThreadID != thread {
						os.Exit(23)
					}
					sharedTask = input
				}
				if strings.HasSuffix(input, " same") && (msg.Params.Effort != "low" || strings.Contains(msg.Params.Input[0].Text, "builtin_handoff_execution")) {
					os.Exit(24)
				}
				if strings.HasPrefix(input, "handoff fixture direct") {
					if err := host.Direct(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN")); err != nil {
						panic(err)
					}
					usage(100, 100)
					text("direct verified result")
					complete("completed")
					continue
				}
				if err := host.SubmitPlan(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN")); err != nil {
					panic(err)
				}
				planned = true
				usage(100, 100)
				text("irrelevant acknowledgement")
				complete("completed")
			case input == "Only inspect now" && planned && continued:
				if sharedTask != "" && (!executedHere || msg.Params.Effort != "high" || msg.Params.ThreadID != thread) {
					os.Exit(25)
				}
				receipt := msg.Params.Input[len(msg.Params.Input)-2].Text
				if !strings.Contains(receipt, "Pudding execution receipt.") || !strings.Contains(receipt, `"status":"blocked"`) {
					os.Exit(15)
				}
				text("reviewed new instructions")
				complete("completed")
			case strings.HasPrefix(input, "Pudding execution receipt."):
				if !planned || !continued || strings.Contains(input, "private executor text") {
					os.Exit(14)
				}
				if sharedTask != "" && (!executedHere || msg.Params.Effort != "high" || msg.Params.ThreadID != thread) {
					os.Exit(26)
				}
				executedHere = false
				if strings.Contains(input, "fixture gap") {
					answer, err := host.ReviewGap(hostURL, os.Getenv("PUDDING_MCP_HOST_TOKEN"), input)
					if err != nil {
						panic(err)
					}
					if answer != "" {
						text(answer)
					}
					complete("completed")
					continue
				}
				if !strings.Contains(input, `"status":"completed"`) || !strings.Contains(input, "fixture verified") {
					os.Exit(14)
				}
				if sharedTask != "" {
					usage(120, 320)
				} else {
					usage(120, 220)
				}
				text("reviewed verified result")
				complete("completed")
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
			case input == "ignore-shutdown":
				// Killing only the app-server would leave this descendant
				// holding the transport open until its own exit.
				child := exec.Command(os.Args[0], "hold-stdout")
				child.Stdout = os.Stdout
				if err := child.Start(); err != nil {
					panic(err)
				}
				text("partial")
				_ = child.Wait()
				return
			case strings.HasSuffix(input, "edit-twice"), strings.HasSuffix(input, "edit-again"):
				path, err := filepath.Abs("demo.txt")
				if err != nil {
					panic(err)
				}
				start, err := os.ReadFile(path)
				if err != nil {
					panic(err)
				}
				// App Server may deliver item/started after apply_patch has
				// written the file. The native diff is cumulative per turn.
				prior := string(start)
				values := []string{"new\n", "final\n"}
				if strings.HasSuffix(input, "edit-again") {
					values = []string{"last\n"}
				}
				for i, next := range values {
					if err := os.WriteFile(path, []byte(next), 0600); err != nil {
						panic(err)
					}
					hunk := "@@ -1 +1 @@\n-" + prior + "+" + next
					item := map[string]any{"type": "fileChange", "id": fmt.Sprintf("edit-%d", i), "status": "inProgress",
						"changes": []any{map[string]any{"path": path, "kind": map[string]string{"type": "update"}, "diff": hunk}}}
					params := map[string]any{"threadId": thread, "turnId": turn, "item": item}
					notify("item/started", params)
					item["status"] = "completed"
					notify("item/completed", params)
					patch := fmt.Sprintf("diff --git a/demo.txt b/demo.txt\nindex %s..%s\n--- a/demo.txt\n+++ b/demo.txt\n@@ -1 +1 @@\n-%s+%s",
						plumbing.ComputeHash(plumbing.BlobObject, start), plumbing.ComputeHash(plumbing.BlobObject, []byte(next)), start, next)
					notify("turn/diff/updated", map[string]string{"threadId": thread, "turnId": turn, "diff": patch})
					prior = next
				}
				text("fixture edited file")
				complete("completed")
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
						"command":        fixtureCommand,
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
			case strings.HasPrefix(input, "Handle the widget action request "):
				// Echo all blocks, so a missing or repeated notice is observable.
				var prompt strings.Builder
				for _, part := range msg.Params.Input {
					prompt.WriteString(part.Text)
				}
				text(prompt.String())
				complete("completed")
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
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]string{
					"id": "fixture-item", "type": "commandExecution", "command": fixtureCommand, "status": "completed",
				}})
				text("approval decision " + msg.Result.Decision)
				complete("completed")
			}
		}
	}
}
