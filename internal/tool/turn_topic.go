package tool

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

const FirstTurnTitleInstruction = "On this first user turn, call builtin_set_turn_topic with a short, specific conversation title in the user's language (alongside your first tool calls for multi-step work, or with the final answer for a direct reply)."

func TurnTopicDefinition() provider.ToolDef {
	return provider.ToolDef{
		Name:        SetTurnTopic,
		Description: "Mark the CURRENT user turn as the beginning of a new conversation topic. Set a short, specific title in the user's language when no topic exists or the user changes the task/topic. Later turns automatically inherit this topic until another marker; omit this tool for continuations, corrections, confirmations, or short follow-ups such as 'continue'. Returning to an older topic starts a new chronological segment. Do not proactively mark every turn. If the user explicitly asks to set the current turn's topic, call this tool in that same turn even for a continuation; saying you did it is not enough. This overrides only the default marking frequency; do not backdate a marker or rewrite earlier topics. Call this tool early when the topic is clear—alongside your first task tool calls for multi-step work—or alongside the full final answer (optionally with builtin_set_next_prompt and no task tools) for a direct reply; do not defer it to the end of a multi-step task. Never pair it with interim progress text alone (without task tools): in native turns, text plus only turn-metadata tools finishes the turn immediately without another model step (the complete answer is preserved and not truncated). Their records are omitted from model history; the current topic is supplied separately as metadata. Do not repeat a marker to recover missing history.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string","minLength":1,"maxLength":80,"description":"A short topic title in the user's language, ideally 2-12 Chinese characters or 2-6 words."}},"required":["title"],"additionalProperties":false}`),
		Capability:  store.ModeChat,
	}
}

func turnTopic(call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	var args struct {
		Title string `json:"title"`
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	title := strings.Join(strings.Fields(args.Title), " ")
	if title == "" || utf8.RuneCountInString(title) > 80 {
		return toolJSONError(out, "invalid_title", "title must contain 1 to 80 characters")
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"title": title})
	return out
}
