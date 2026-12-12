package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/teatak/pudding-core/internal/engine/testdata/host"
)

// Finish the dispatching turn so the first result is delivered with the next
// user message. The follow-up returns through wait in that same turn.
type fixtureCollaboration struct{ url, token, child string }

func (f *fixtureCollaboration) call(tool string, args any, dest any) error {
	blocks, err := host.Call(f.url, f.token, "builtin_subagent_"+tool, args)
	if err != nil {
		return err
	}
	if dest != nil {
		return json.Unmarshal([]byte(blocks[0]), dest)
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
