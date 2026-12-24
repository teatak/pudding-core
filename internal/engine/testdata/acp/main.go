// A self-contained ACP peer used to exercise the real process transport.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/engine/testdata/host"
)

func main() {
	if slices.Equal(os.Args[1:], []string{"--sdk"}) && os.Getenv("QODER_AGENT_SDK_DAEMON") == "1" {
		dec := json.NewDecoder(os.Stdin)
		for _, step := range []struct{ method, result string }{
			{"initialize", `{"daemon_protocol_version":2,"capabilities":["daemon_queries_v1"]}`},
			{"get_usage_info", `{"usage":{"userQuota":{"total":100,"remaining":0},"expiresAt":1800000000000}}`},
			{"shutdown", `{}`},
		} {
			var req struct {
				Type    string
				ID      string `json:"request_id"`
				Request struct{ Type string }
			}
			if dec.Decode(&req) != nil || req.Type != "control_request" || req.Request.Type != "daemon."+step.method {
				os.Exit(2)
			}
			fmt.Printf(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":%s}}`+"\n", req.ID, step.result)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "conversations" {
		if len(os.Args) != 6 || strings.Join(os.Args[2:5], " ") != "clean --yes --" {
			os.Exit(2)
		}
		id := os.Args[5]
		if logPath := os.Getenv("PUDDING_TEST_AGY_CLEAN_LOG"); logPath != "" {
			f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				panic(err)
			}
			fmt.Fprintln(f, id)
			f.Close()
		}
		switch os.Getenv("PUDDING_TEST_AGY_CLEAN_RESULT") {
		case "active":
			fmt.Println("Skipped 1 active conversation(s) currently open in another process.")
		case "missing":
			fmt.Fprintf(os.Stderr, "Error: conversation %q not found\n", id)
			os.Exit(1)
		default:
			fmt.Println("Deleted 1 conversation(s), reclaimed 1 KB.")
		}
		return
	}
	enc := json.NewEncoder(os.Stdout)
	reply := func(id any, result any) { _ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result}) }
	notify := func(id string, update any) {
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": id, "update": update}})
	}
	logPath := os.Getenv("PUDDING_TEST_ACP_RPC_LOG")
	if logPath == "" {
		logPath = "rpc.log"
	}
	log, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	defer log.Close()
	sessionID, model, effort, hostName := "", "", "", ""
	steering := os.Getenv("PUDDING_TEST_ACP_STEERING")
	qoder := len(os.Args) > 1 && os.Args[1] == "--acp"
	qoderHosted := slices.Equal(os.Args[1:], []string{"--acp", "--strict-mcp-config", "--tools", ""})
	qoderText := len(os.Args) == 6 && (os.Args[2] == "--model=flash" || os.Args[2] == "--model=pro" || os.Args[2] == "--model=removed") && slices.Equal(os.Args[3:], []string{"--strict-mcp-config", "--tools", ""})
	qoderProProbe := slices.Equal(os.Args[1:], []string{"--acp", "--model=pro"}) || qoderText && os.Args[2] == "--model=pro"
	if qoder && (len(os.Args) != 2 && !qoderHosted && !qoderProProbe && !qoderText || os.Getenv("PUDDING_HOSTED_AGY") != "") {
		os.Exit(24)
	}
	mode := "default"
	configOptions := func() []any {
		if qoder {
			options := []any{
				map[string]any{"id": "fast", "type": "boolean", "currentValue": true},
				map[string]any{"id": "variant", "category": "model", "type": "select", "currentValue": model, "options": []map[string]string{{"value": "flash", "name": "Quick", "description": "Vision · 0.18x Credit"}, {"value": "pro", "name": "Pro"}}},
			}
			if qoderProProbe {
				options = append(options, map[string]any{"id": "reasoning_effort", "category": "thought_level", "type": "select", "currentValue": effort,
					"options": []map[string]string{{"value": "high", "name": "High"}, {"value": "none", "name": "None"}}})
			}
			return options
		}
		levels := []map[string]string{{"value": "low", "name": "Low"}, {"value": "high", "name": "High"}}
		if model == "pro" {
			levels = append(levels, map[string]string{"value": "max", "name": "Maximum"})
		}
		return []any{
			map[string]any{"id": "model", "type": "select", "currentValue": model, "options": []map[string]string{{"value": "flash", "name": "Flash"}, {"value": "pro", "name": "Pro"}}},
			map[string]any{"id": "thought_level", "type": "select", "currentValue": effort, "options": levels},
			map[string]any{"id": "mode", "type": "select", "currentValue": mode, "options": []map[string]string{{"value": "default"}, {"value": "auto"}, {"value": "plan"}}},
		}
	}
	var collaboration fixtureCollaboration
	var planningSession string
	var sharedTask string
	var executedHere bool
	var failReview bool
	var pending any
	var pendingCommand bool
	var pendingHandoff, revise bool
	handoffUsage := map[string]int{"inputTokens": 10, "cachedReadTokens": 3, "outputTokens": 7, "thoughtTokens": 5, "totalTokens": 17}
	var formSupported bool
	var sessionForm bool
	failedToolOnCancel := false
	slowExit := false
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		var m struct {
			ID     any
			Method string
			Params json.RawMessage
			Result json.RawMessage
			Error  json.RawMessage
		}
		if json.Unmarshal(scanner.Bytes(), &m) != nil {
			os.Exit(2)
		}
		fmt.Fprintln(log, string(scanner.Bytes()))
		var p struct {
			SessionID          string `json:"sessionId"`
			ClientCapabilities struct {
				Elicitation struct{ Form json.RawMessage }
			}
			ConfigID   string `json:"configId"`
			Value      string
			Prompt     []struct{ Type, Text string }
			Meta       struct{ Steering struct{ IdleBehavior string } } `json:"_meta"`
			MCPServers []struct {
				Name string
				Env  []struct{ Name, Value string }
			} `json:"mcpServers"`
		}
		_ = json.Unmarshal(m.Params, &p)
		switch m.Method {
		case "initialize":
			formSupported = len(p.ClientCapabilities.Elicitation.Form) != 0
			cap := map[string]any{"loadSession": true, "promptCapabilities": map[string]bool{"image": true, "embeddedContext": true}, "sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}}}
			if qoder {
				cap["sessionCapabilities"].(map[string]any)["delete"] = map[string]any{}
			}
			if _, err := os.Stat("load-only"); err == nil {
				delete(cap["sessionCapabilities"].(map[string]any), "resume")
			}
			init := map[string]any{"protocolVersion": 1, "agentCapabilities": cap}
			if steering == "prompt" || steering == "native" {
				cap["_meta"] = map[string]any{"fixture": map[string]bool{"promptQueueing": true}}
			}
			if steering == "native" {
				init["_meta"] = map[string]any{"steering": map[string]bool{"supported": true}}
			}
			reply(m.ID, init)
		case "session/new", "session/resume", "session/load":
			hostName = ""
			if len(p.MCPServers) > 0 {
				hostName = p.MCPServers[0].Name
				for _, env := range p.MCPServers[0].Env {
					switch env.Name {
					case "PUDDING_MCP_HOST_URL":
						collaboration.url = env.Value
					case "PUDDING_MCP_HOST_TOKEN":
						collaboration.token = env.Value
					}
				}
			}
			if m.Method != "session/new" {
				if _, err := os.Stat("restore-auth-fails"); err == nil {
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32000, "message": "authentication required"}})
					continue
				}
				if _, err := os.Stat("resume-needs-load"); err == nil && m.Method == "session/resume" {
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32603, "message": "Failed to read session " + p.SessionID + "; retry, or load it with session/load"}})
					continue
				}
				if _, err := os.Stat("restore-fails"); err == nil {
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32002, "message": "Session not found: " + p.SessionID}})
					continue
				}
			}
			sessionID = p.SessionID
			if sessionID == "" {
				sessionID = fmt.Sprintf("00000000-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff)
			}
			if m.Method == "session/load" {
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "OLD REPLAY"}})
			}
			model, effort = "flash", "high"
			if qoderProProbe {
				model = "pro"
			}
			presets := []map[string]string{
				{"modelId": "flash-high", "name": "Flash (High)"}, {"modelId": "flash-low", "name": "Flash (Low)"},
				{"modelId": "pro-high", "name": "Pro (High)"}, {"modelId": "pro-low", "name": "Pro (Low)"}, {"modelId": "pro-max", "name": "Pro (Max)"},
			}
			reply(m.ID, map[string]any{"sessionId": sessionID, "configOptions": configOptions(), "models": map[string]any{"currentModelId": "flash-high", "availableModels": presets}})
		case "session/set_config_option":
			if p.Value == "invalid" {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32602, "message": "unsupported option: invalid"}})
				continue
			}
			if p.ConfigID == "mode" {
				mode = p.Value
			}
			if qoder && p.ConfigID != "variant" {
				os.Exit(25)
			}
			if p.ConfigID == "model" || p.ConfigID == "variant" {
				model = p.Value
			}
			if p.ConfigID == "thought_level" {
				effort = p.Value
			}
			reply(m.ID, map[string]any{"configOptions": configOptions()})
		case "":
			if m.ID == "edit-permission" && pending != nil {
				var result struct{ Outcome struct{ OptionID string } }
				if err := json.Unmarshal(m.Result, &result); err != nil {
					panic(err)
				}
				status := "failed"
				if result.Outcome.OptionID == "allow-this" {
					if err := os.WriteFile("added.txt", []byte("new\n"), 0600); err != nil {
						panic(err)
					}
					status = "completed"
				}
				// The preview arrived before approval. Completion carries only status.
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "create", "status": status})
				if status == "completed" {
					// A peer may report edits only after writing, without a separate start.
					for i, text := range []string{"middle\n", "final\n"} {
						before, err := os.ReadFile("demo.txt")
						if err != nil {
							panic(err)
						}
						if err := os.WriteFile("demo.txt", []byte(text), 0600); err != nil {
							panic(err)
						}
						notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": fmt.Sprintf("modify-%d", i), "kind": "edit", "status": "completed",
							"content": []any{map[string]string{"type": "diff", "path": "demo.txt", "oldText": string(before), "newText": text}}})
					}
				}
				reply(pending, map[string]string{"stopReason": "end_turn"})
				pending = nil
				continue
			}
			if m.ID == "native-question" && pending != nil {
				result := m.Result
				status := "completed"
				if len(m.Error) > 0 {
					status, result = "failed", m.Error
				}
				if !sessionForm {
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "panel", "status": status, "rawOutput": result})
				}
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "Panel response: " + string(result)}})
				reply(pending, map[string]string{"stopReason": "end_turn"})
				pending = nil
				continue
			}
			if pending != nil && len(m.Result) > 0 {
				if pendingCommand {
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "fixture-call", "status": "completed"})
					pendingCommand = false
				}
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": string(m.Result)}})
				reply(pending, map[string]string{"stopReason": "end_turn"})
				pending = nil
			}
		case "session/prompt", "_session/steering":
			text := ""
			for _, part := range p.Prompt {
				text += part.Text
			}
			if m.Method == "_session/steering" {
				if steering != "native" || pending == nil || p.SessionID != sessionID || p.Meta.Steering.IdleBehavior != "promptRequired" {
					os.Exit(36)
				}
				switch text {
				case "steer-refuse":
					reply(m.ID, map[string]string{"outcome": "failed"})
					continue
				case "steer-idle":
					reply(m.ID, map[string]string{"outcome": "promptRequired"})
				default:
					reply(m.ID, map[string]string{"outcome": "injected"})
					notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "ACCEPTED_" + text}})
					if text == "steer-hold" {
						continue
					}
				}
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "steering-command", "status": "completed"})
				reply(pending, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 7, "outputTokens": 3}})
				pending = nil
				continue
			}
			if text == "steer-idle" && pending == nil {
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "ACCEPTED_" + text}})
				reply(m.ID, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 5, "outputTokens": 2}})
				continue
			}
			if text == "steer-refuse" {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32600, "message": "busy"}})
				continue
			}
			if strings.HasPrefix(text, "Review a single proposed operation") {
				expectedEffort := "low"
				if qoder {
					expectedEffort = "high" // This peer has no low option.
				}
				if hostName != "" || collaboration.url != "" || model != "flash" || effort != expectedEffort {
					os.Exit(17)
				}
				if strings.HasSuffix(text, "try-tool") {
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "forbidden", "name": "run_command", "status": "pending"})
				}
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "ALLOW"}})
				reply(m.ID, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 12, "cachedReadTokens": 2, "outputTokens": 4, "thoughtTokens": 3, "totalTokens": 16}})
				continue
			}
			if strings.Contains(text, "Implementation plan from the planner") {
				expectedEffort := "low"
				if qoderHosted {
					expectedEffort = "high" // No reasoning setting in this ACP catalog.
				}
				if qoder != qoderHosted || mode != "default" || effort != expectedEffort || model != "flash" || os.WriteFile("forbidden.txt", []byte("wrong"), 0600) == nil {
					os.Exit(16)
				}
				if sharedTask != "" {
					if sessionID != planningSession || p.SessionID != planningSession {
						os.Exit(21)
					}
					text = host.SharedInput(sharedTask, text)
				}
				var receipt string
				var err error
				if strings.HasSuffix(text, host.InspectPlan) {
					if !executedHere || strings.Count(text, "Only inspect now") != 1 || strings.Contains(text, "handoff fixture") {
						os.Exit(26)
					}
					receipt, err = host.VerifyNotes(collaboration.url, collaboration.token, "original")
				} else {
					receipt, err = host.Execute(collaboration.url, collaboration.token, text)
					executedHere = true
				}
				if err != nil {
					panic(err)
				}
				// Late text or ACP updates must not replace a submitted review.
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "late-read", "name": "read_file", "status": "in_progress", "rawInput": map[string]string{"path": "notes.txt"}})
				if receipt != "" {
					if qoderHosted {
						notify(sessionID, map[string]any{
							"sessionUpdate": "tool_call", "toolCallId": "send-review", "title": "mcp_call", "status": "in_progress",
							"rawInput": map[string]any{"toolName": "mcp__pudding_host__run_tool", "arguments": map[string]any{
								"tool": "builtin_submit_review", "arguments": json.RawMessage(receipt),
							}},
						})
					}
					if err := host.SubmitReview(collaboration.url, collaboration.token, receipt); err != nil {
						panic(err)
					}
				}
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "private executor text"}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "late-read", "status": "completed", "rawOutput": "verified"})
				if qoderHosted && receipt != "" {
					// Qoder keeps generating after the MCP reply until the client stops this prompt.
					status := "completed"
					if strings.Contains(receipt, `"status":"blocked"`) {
						status = "failed"
					}
					notify(sessionID, map[string]string{"sessionUpdate": "tool_call_update", "toolCallId": "send-review", "status": status})
					pending, pendingHandoff = m.ID, true
					continue
				}
				reply(m.ID, map[string]any{"stopReason": "end_turn", "usage": handoffUsage})
				continue
			}
			if strings.Contains(text, "Pudding execution receipt.") {
				if sharedTask != "" && (!executedHere || effort != "high" || p.SessionID != planningSession) {
					os.Exit(22)
				}
				executedHere = false
				if mode != "default" || os.WriteFile("forbidden.txt", []byte("wrong"), 0600) == nil {
					os.Exit(17)
				}
				if strings.Contains(text, "declined approval") {
					if err := host.CheckReadOnly(collaboration.url, collaboration.token); err != nil {
						panic(err)
					}
				}
				if failReview {
					failReview = false
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32603, "message": "lost review"}})
					continue
				}
				answer := "review failed"
				if sessionID == planningSession && !strings.Contains(text, "private executor text") {
					switch {
					case strings.Contains(text, "fixture gap"):
						var err error
						answer, err = host.ReviewGap(collaboration.url, collaboration.token, text)
						if err != nil {
							panic(err)
						}
					case strings.Contains(text, `"status":"completed"`) && strings.Contains(text, "fixture verified"):
						answer = "reviewed verified result"
					case strings.Contains(text, "Only inspect now"):
						if revise {
							if _, err := host.Call(collaboration.url, collaboration.token, "builtin_handoff_execution", map[string]string{"plan": host.InspectPlan}); err != nil {
								panic(err)
							}
						} else {
							answer = "reviewed new instructions"
						}
					case strings.Contains(text, `"status":"blocked"`):
						answer = "reviewed blocker"
					case strings.Contains(text, "codex_account_changed"):
						answer = "account changed"
					}
				}
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": answer}})
				reply(m.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			if strings.Contains(text, "handoff fixture ") {
				if strings.Contains(text, "Original request for this retry") {
					if !strings.Contains(text, "fixture verified") || strings.Contains(text, "private executor text") {
						_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32603, "message": "incorrect retry context"}})
						continue
					}
					notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "reviewed saved receipt"}})
					reply(m.ID, map[string]any{"stopReason": "end_turn"})
					continue
				}
				failReview = strings.Contains(text, "handoff fixture retry")
				revise = strings.Contains(text, "handoff fixture revise")
				planningSession = sessionID
				if strings.HasSuffix(text, " shared") {
					if model != "flash" || effort != "high" {
						os.Exit(23)
					}
					sharedTask = p.Prompt[len(p.Prompt)-1].Text
				}
				if strings.HasSuffix(text, " same") {
					if effort != "low" || strings.Contains(text, "builtin_handoff_execution") {
						os.Exit(24)
					}
				} else if qoder != qoderHosted || mode != "default" || !strings.Contains(text, "builtin_handoff_execution") || os.WriteFile("forbidden.txt", []byte("wrong"), 0600) == nil {
					os.Exit(9)
				}
				if strings.Contains(text, "handoff fixture direct") {
					if err := host.Direct(collaboration.url, collaboration.token); err != nil {
						panic(err)
					}
					notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "direct verified result"}})
					reply(m.ID, map[string]any{"stopReason": "end_turn"})
					continue
				}
				if err := host.SubmitPlan(collaboration.url, collaboration.token); err != nil {
					panic(err)
				}
				if qoderHosted {
					// Hold the prompt open until Pudding acknowledges the accepted plan.
					notify(sessionID, map[string]any{
						"sessionUpdate": "tool_call", "toolCallId": "send-plan", "title": "mcp_call", "status": "completed",
						"rawInput": map[string]any{"toolName": "mcp__pudding_host__run_tool", "arguments": map[string]any{
							"tool": "builtin_handoff_execution", "arguments": map[string]any{},
						}},
					})
					pending, pendingHandoff = m.ID, true
					continue
				}
				if strings.HasSuffix(text, "unfinished") {
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "late", "name": "run_command", "status": "in_progress"})
				}
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "irrelevant acknowledgement"}})
				reply(m.ID, map[string]any{"stopReason": "end_turn", "usage": map[string]int{
					"inputTokens": 10, "cachedReadTokens": 3, "outputTokens": 7, "thoughtTokens": 5, "totalTokens": 17,
				}})
				continue
			}
			if strings.HasSuffix(text, "ask-panel") || strings.HasSuffix(text, "session-panel") {
				sessionForm = strings.HasSuffix(text, "session-panel")
				if !sessionForm {
					update := map[string]any{"sessionUpdate": "tool_call", "toolCallId": "panel", "status": "pending", "rawInput": map[string]any{"questions": []map[string]string{{"question": "Choose a color"}, {"question": "Choose shapes"}}}}
					if qoder {
						// A standard peer need not supply a machine-readable name.
						update["title"] = "Choose an option"
					} else {
						update["name"] = "ask_question"
					}
					notify(sessionID, update)
				}
				if !formSupported {
					notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "Choose a color\nChoose shapes"}})
					reply(m.ID, map[string]string{"stopReason": "end_turn"})
					continue
				}
				pending = m.ID
				// The schema and IDs match the single- and multi-choice form emitted by agy.
				schema := json.RawMessage(`{"type":"object","properties":{"q1":{"type":"string","title":"Choose a color","oneOf":[{"const":"1","title":"Red"},{"const":"2","title":"Blue"}]},"q1_other":{"type":"string","title":"Other"},"q2":{"type":"array","title":"Choose shapes","items":{"anyOf":[{"const":"1","title":"Circle"},{"const":"2","title":"Square"}]}},"q2_other":{"type":"string","title":"Other"}}}`)
				params := map[string]any{"sessionId": sessionID, "mode": "form", "message": "Two questions", "requestedSchema": schema}
				if !sessionForm {
					params["toolCallId"] = "panel"
				}
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "native-question", "method": "elicitation/create", "params": params})
				continue
			}
			if strings.HasSuffix(text, "ask-colour") || strings.HasSuffix(text, "undelivered-question") {
				question := "Which colour?"
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "colour", "name": "ask_question", "status": "in_progress",
					"rawInput": map[string]any{"questions": []map[string]any{{"question": question, "options": []string{"Red", "Blue"}}}}})
				if strings.HasSuffix(text, "ask-colour") {
					notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": question + "\n[1] Red\n[2] Blue"}})
				}
				reply(m.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			if len(p.Prompt) == 1 && p.Prompt[0].Type == "text" && text == "1" {
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "colour", "name": "ask_question", "status": "completed"})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "Selected Red"}})
				reply(m.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			if strings.HasSuffix(text, "inspect-approval-settings") {
				data, _ := json.Marshal(map[string]any{
					"mode": mode, "args": os.Args[2:], "pid": os.Getpid(), "session": sessionID,
					"override": os.Getenv("AGY_CLI_AUTO_COMPACT_OVERRIDE"),
				})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": string(data)}})
				reply(m.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			if output, handled := collaboration.prompt(text); handled {
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": output}})
				reply(m.ID, map[string]string{"stopReason": "end_turn"})
				continue
			}
			if len(p.Prompt) > 0 && p.Prompt[len(p.Prompt)-1].Text == "steering-start" {
				pending = m.ID
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "steering-command", "name": "run_command", "status": "in_progress"})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "STEERING_READY"}})
				continue
			}
			if pending != nil && strings.HasPrefix(text, "steer-") {
				if steering == "native" {
					os.Exit(37)
				}
				// agy completes the previous RPC as soon as a running prompt is
				// steered, before the existing command and new response finish.
				reply(pending, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 10, "outputTokens": 2}})
				pending = m.ID
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "ACCEPTED_" + text}})
				if text == "steer-finish" {
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "steering-command", "status": "completed"})
					reply(pending, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 7, "outputTokens": 3}})
					pending = nil
				}
				continue
			}
			if strings.HasSuffix(text, "native-file-edits") {
				pending = m.ID
				call := map[string]any{"toolCallId": "create", "kind": "edit", "title": "New file", "rawInput": map[string]string{"file_path": "added.txt", "content": "new\n"}}
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "create", "kind": "edit", "status": "pending",
					"content": []any{map[string]string{"type": "diff", "path": "added.txt", "newText": "new\n"}}})
				options := []any{map[string]string{"optionId": "allow-this", "kind": "allow_once"}, map[string]string{"optionId": "deny-this", "kind": "reject_once"}}
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "edit-permission", "method": "session/request_permission", "params": map[string]any{"sessionId": sessionID, "toolCall": call, "options": options}})
				continue
			}
			if strings.HasSuffix(text, "permission-test") || strings.HasSuffix(text, "host-permission-tools") || strings.HasSuffix(text, "host-permission-call") || strings.HasSuffix(text, "host-permission-lazy-tools") || strings.HasSuffix(text, "host-permission-lazy-call") {
				pending = m.ID
				name := "pudding_fake_native"
				kind := ""
				title := "mcp_" + hostName + "_run_tool"
				var rawInput any = map[string]string{"command": "echo fixture"}
				switch {
				case qoder && (strings.HasSuffix(text, "command-permission-test") || strings.HasSuffix(text, "edit-permission-test") || strings.HasSuffix(text, "read-permission-test")):
					pendingCommand = true
					name, kind, title = "", "execute", "echo fixture"
					rawInput = map[string]string{"command": title, "description": "test command"}
					if strings.HasSuffix(text, "edit-permission-test") {
						kind, title = "edit", "Write test.txt"
						rawInput = map[string]string{"file_path": "test.txt", "content": "hello"}
					} else if strings.HasSuffix(text, "read-permission-test") {
						kind, title = "read", "Read log"
						rawInput = map[string]string{"path": logPath}
						if strings.HasSuffix(text, "outside-read-permission-test") {
							rawInput = map[string]string{"path": os.Args[0]}
						} else if strings.HasSuffix(text, "unknown-read-permission-test") {
							rawInput = map[string]string{"path": logPath, "extraPermission": "network"}
						}
					}
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "fixture-call", "title": title, "kind": kind, "status": "pending", "rawInput": rawInput})
				case strings.HasSuffix(text, "command-permission-test"):
					pendingCommand = true
					name, title = "run_command", "Run fixture command"
					rawInput = map[string]any{"CommandLine": "echo fixture", "WaitMsBeforeAsync": 100, "toolSummary": title}
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "fixture-call", "name": name, "status": "pending", "rawInput": rawInput})
				case strings.HasSuffix(text, "host-permission-tools"):
					name = "mcp_" + hostName + "_discover_tools"
				case strings.HasSuffix(text, "host-permission-call"):
					name = "mcp_" + hostName + "_run_tool"
				case strings.HasSuffix(text, "host-permission-lazy-tools"):
					name, title = "call_mcp_tool", "call_mcp_tool"
					rawInput = map[string]any{"ServerName": hostName, "ToolName": "discover_tools", "Arguments": map[string]any{}}
				case strings.HasSuffix(text, "host-permission-lazy-call"):
					name, title = "call_mcp_tool", "call_mcp_tool"
					rawInput = map[string]any{"ServerName": hostName, "ToolName": "run_tool", "Arguments": map[string]any{}}
				}
				options := []any{map[string]string{"optionId": "allow-this", "name": "Allow this operation", "kind": "allow_once"}, map[string]string{"optionId": "deny-this", "name": "Deny this operation", "kind": "reject_once"}}
				if qoder {
					if strings.HasSuffix(text, "remember-read-permission-test") {
						options = options[1:]
					}
					options = append([]any{map[string]string{"optionId": "always", "name": "Always allow", "kind": "allow_always"}}, options...)
				}
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "permission", "method": "session/request_permission", "params": map[string]any{"sessionId": sessionID, "toolCall": map[string]any{"toolCallId": "fixture-call", "title": title, "name": name, "kind": kind, "rawInput": rawInput}, "options": options}})
				continue
			}
			if text == "crash" {
				os.Exit(7)
			}
			slowExit = strings.HasSuffix(text, "slow-exit")
			if strings.HasSuffix(text, "ignore-shutdown") {
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "partial"}})
				// Simulate an agent that no longer reads cancellation or EOF.
				time.Sleep(20 * time.Second)
				return
			}
			if strings.HasSuffix(text, "hold") {
				pending = m.ID
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "HOLD_READY"}})
				continue
			}
			if strings.HasSuffix(text, "tool-update-raw-input") {
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-1", "name": "read_file", "title": "Read file", "kind": "read", "status": "pending"})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": "Inspecting target file"}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-1", "status": "in_progress", "rawInput": map[string]any{"path": "OLD.md", "obsolete": true}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-1", "status": "in_progress", "rawInput": map[string]any{"path": "README.md", "startLine": 1}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-1", "status": "in_progress", "rawInput": nil})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-1", "status": "completed"})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "done"}})
				reply(m.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			if strings.HasSuffix(text, "tool-update-cancel") || strings.HasSuffix(text, "tool-update-cancel-failed") {
				pending = m.ID
				failedToolOnCancel = strings.HasSuffix(text, "tool-update-cancel-failed")
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-cancel", "name": "read_file", "status": "pending"})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": "Still working"}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-cancel", "status": "in_progress", "rawInput": map[string]any{"path": "draft.md", "obsolete": true}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-cancel", "status": "in_progress", "rawInput": map[string]any{"path": "final.md"}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-cancel", "status": "in_progress", "rawInput": nil})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-cancel", "kind": "read"})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "CANCEL_READY"}})
				continue
			}
			if strings.HasSuffix(text, "tool-late-failure") {
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "slow-command", "name": "run_command", "status": "in_progress", "rawInput": map[string]string{"command": "search"}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "quick-read", "name": "read_file", "status": "completed", "rawInput": map[string]string{"path": "README.md"}})
				notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "Answer before background command finishes"}})
				notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "slow-command", "status": "failed", "rawOutput": "terminated"})
				reply(m.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			notify(sessionID, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": "Thinking"}})
			notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": model + "/" + effort + ": " + text}})
			notify(sessionID, map[string]any{"sessionUpdate": "usage_update", "used": 123, "size": 10000})
			reply(m.ID, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 20, "outputTokens": 7, "thoughtTokens": 3}})
		case "session/cancel":
			if pendingHandoff {
				reply(pending, map[string]any{"stopReason": "cancelled", "usage": handoffUsage})
				pending, pendingHandoff = nil, false
				continue
			}
			if pending != nil {
				if failedToolOnCancel {
					notify(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-cancel", "status": "failed", "rawOutput": nil})
					failedToolOnCancel = false
				}
				reply(pending, map[string]string{"stopReason": "cancelled"})
				pending = nil
			}
		case "session/delete":
			if !qoder || p.SessionID != sessionID || hostName != "" && !(qoderHosted && hostName == "pudding_host") {
				os.Exit(27)
			}
			reply(m.ID, map[string]any{})
		case "session/close":
			reply(m.ID, map[string]any{})
		}
	}
	if slowExit {
		if err := os.WriteFile("stdin-closed", nil, 0600); err != nil {
			panic(err)
		}
		time.Sleep(20 * time.Second)
	}
}
