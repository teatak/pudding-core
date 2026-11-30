package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Exercise the scoped host endpoint exactly as the ACP peer sees it. Finish
// the dispatching turn so the first answer must wake the parent; wait in the
// second turn so the follow-up must return through the tool itself.
type fixtureCollaboration struct{ url, token, child string }

func (f *fixtureCollaboration) call(tool string, args any, dest any) error {
	raw, err := json.Marshal(map[string]any{"id": 1, "jsonrpc": "2.0", "method": "tools/call", "params": map[string]any{"name": "pudding_call", "arguments": map[string]any{"tool": "builtin_subsession_" + tool, "arguments": args}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", f.url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var msg struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
		Error json.RawMessage
	}
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		return err
	}
	if msg.Result.IsError || len(msg.Result.Content) == 0 {
		return fmt.Errorf("%s: %s %+v", tool, msg.Error, msg.Result.Content)
	}
	if dest != nil {
		return json.Unmarshal([]byte(msg.Result.Content[0].Text), dest)
	}
	return nil
}
func (f *fixtureCollaboration) prompt(text string) (string, bool) {
	if strings.HasSuffix(text, "delegate to fixture Codex") {
		var child struct{ ID string }
		err := f.call("dispatch", map[string]string{"title": "Codex", "provider": "local_agent:codex", "model": "fixture-model", "prompt": "subsession first question"}, &child)
		if err != nil {
			return err.Error(), true
		}
		f.child = child.ID
		return "waiting for Codex", true
	}
	if f.child != "" && strings.HasSuffix(text, "ask Codex after account switch") {
		if err := f.call("send", map[string]string{"session_id": f.child, "prompt": "subsession follow-up"}, nil); err != nil {
			return err.Error(), true
		}
		return "follow-up was accepted", true
	}
	if f.child != "" && strings.HasSuffix(text, "reset fixture Codex") {
		var list struct {
			Children []struct {
				ID   string `json:"session_id"`
				Turn string `json:"latest_turn_id"`
			}
		}
		if err := f.call("list", map[string]string{}, &list); err != nil {
			return err.Error(), true
		}
		if len(list.Children) != 1 || list.Children[0].ID != f.child {
			return "missing Codex child", true
		}
		if err := f.call("send", map[string]any{"session_id": f.child, "reset_context": true, "expected_turn_id": list.Children[0].Turn, "prompt": "subsession fresh question"}, nil); err != nil {
			return err.Error(), true
		}
		var wait struct{ Results []string }
		if err := f.call("wait", map[string]string{}, &wait); err != nil {
			return err.Error(), true
		}
		return strings.Join(wait.Results, " "), true
	}
	if f.child != "" && strings.Contains(text, "first answer from Codex") {
		err := f.call("send", map[string]string{"session_id": f.child, "prompt": "subsession follow-up"}, nil)
		if err != nil {
			return err.Error(), true
		}
		var wait struct{ Results []string }
		if err = f.call("wait", map[string]string{}, &wait); err != nil {
			return err.Error(), true
		}
		if len(wait.Results) != 1 || !strings.Contains(wait.Results[0], f.child) || !strings.Contains(wait.Results[0], "second answer from resumed Codex") {
			return fmt.Sprintf("unexpected follow-up: %v", wait.Results), true
		}
		return "agy received both Codex answers", true
	}
	return "", false
}
