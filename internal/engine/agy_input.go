package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// agy supplies the display labels and wire values separately, including a
// sibling free-text field for each question that allows an "Other" answer.
type agyFormField struct {
	Type     string
	Title    string
	Enum     []string
	OneOf    []struct{ Const, Title string }
	AnyOf    []struct{ Const, Title string }
	Items    *agyFormField
	MinItems *int
	MaxItems *int
}

type agyFormOption struct {
	Title string `json:"title"`
	Value string `json:"value"`
}

type agyFormStep struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Required    bool            `json:"required"`
	Options     []agyFormOption `json:"options,omitempty"`
	CustomField string          `json:"customField,omitempty"`
	CustomLabel string          `json:"customLabel,omitempty"`
	Min         *int            `json:"min,omitempty"`
	Max         *int            `json:"max,omitempty"`
}

type agyForm struct {
	Type  string        `json:"type"`
	Title string        `json:"title"`
	Steps []agyFormStep `json:"steps"`
}

func agyQuestionForm(request acp.FormRequest) (*agyForm, error) {
	var schema struct {
		Type       string
		Properties map[string]agyFormField
		Required   []string
	}
	if err := json.Unmarshal(request.Schema, &schema); err != nil || schema.Type != "object" || len(schema.Properties) == 0 {
		return nil, errors.New("expected an Antigravity question form with fields")
	}
	form := &agyForm{Type: "form", Title: request.Message}
	keys := slices.Sorted(maps.Keys(schema.Properties))
	// agy names questions q1, q2, ... . Keep the original question numbering.
	slices.SortStableFunc(keys, func(a, b string) int {
		number := func(key string) int {
			n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(key, "q"), "_other"))
			return n
		}
		return number(a) - number(b)
	})
	paired := make(map[string]bool)
	for _, key := range keys {
		if paired[key] {
			continue
		}
		field := schema.Properties[key]
		step := agyFormStep{ID: key, Title: field.Title, Required: slices.Contains(schema.Required, key)}
		if step.Title == "" {
			step.Title = key
		}
		if key == "" || key == "type" || key == "title" {
			return nil, fmt.Errorf("unsupported question field %q", key)
		}
		choices := field.OneOf
		switch field.Type {
		case "string":
			step.Type = "text_input"
		case "array":
			if field.Items == nil {
				return nil, fmt.Errorf("missing choices for %s", key)
			}
			step.Type, step.Min, step.Max = "multi_select", field.MinItems, field.MaxItems
			field, choices = *field.Items, field.Items.AnyOf
		default:
			return nil, fmt.Errorf("unsupported Antigravity question field type %q", field.Type)
		}
		for _, choice := range choices {
			step.Options = append(step.Options, agyFormOption{Title: choice.Title, Value: choice.Const})
		}
		for _, choice := range field.Enum {
			step.Options = append(step.Options, agyFormOption{Title: choice, Value: choice})
		}
		if len(step.Options) > 0 {
			if step.Type == "text_input" {
				step.Type = "single_select"
			}
			other := key + "_other"
			if f, ok := schema.Properties[other]; ok && !step.Required && f.Type == "string" && len(f.OneOf)+len(f.Enum) == 0 && !slices.Contains(schema.Required, other) {
				step.CustomField, step.CustomLabel = other, f.Title
				paired[other] = true
			}
		} else if step.Type == "multi_select" {
			return nil, fmt.Errorf("missing choices for %s", key)
		}
		form.Steps = append(form.Steps, step)
	}
	return form, nil
}

// Send only fields from the originating ACP schema. The panel's title, summary,
// and user_input_result metadata belong to Pudding's transcript.
func (f *agyForm) answers(result json.RawMessage) (map[string]json.RawMessage, error) {
	var values map[string]json.RawMessage
	if json.Unmarshal(result, &values) != nil || values == nil {
		return nil, ErrEmptyInput
	}
	out := make(map[string]json.RawMessage)
	for _, step := range f.Steps {
		if raw, ok := values[step.CustomField]; step.CustomField != "" && ok {
			var other string
			if string(raw) == "null" || json.Unmarshal(raw, &other) != nil {
				return nil, ErrEmptyInput
			}
			out[step.CustomField] = raw
		}
		raw, ok := values[step.ID]
		if !ok && !step.Required {
			continue
		}
		if !ok || string(raw) == "null" {
			return nil, ErrEmptyInput
		}
		var selected []string
		if step.Type == "multi_select" {
			if json.Unmarshal(raw, &selected) != nil || (step.Min != nil && len(selected) < *step.Min) || (step.Max != nil && len(selected) > *step.Max) {
				return nil, ErrEmptyInput
			}
		} else {
			var value string
			if json.Unmarshal(raw, &value) != nil {
				return nil, ErrEmptyInput
			}
			selected = []string{value}
		}
		for _, value := range selected {
			if len(step.Options) > 0 && !slices.ContainsFunc(step.Options, func(option agyFormOption) bool { return option.Value == value }) {
				return nil, ErrEmptyInput
			}
		}
		out[step.ID] = raw
	}
	return out, nil
}

type pendingAgyForm struct {
	schema  *agyForm
	content map[string]json.RawMessage
	steer   *pendingSteer
}

func (e *Engine) requestAgyInput(ctx context.Context, sessionID, turnID string, request acp.FormRequest) (acp.FormResponse, error) {
	cancelled := acp.FormResponse{Action: "cancel"}
	if e.tools == nil || request.ToolCallID == "" {
		return cancelled, errors.New("no input panel for this Antigravity question")
	}
	form, err := agyQuestionForm(request)
	if err != nil {
		return cancelled, err
	}
	args, err := json.Marshal(form)
	if err != nil {
		return cancelled, err
	}
	call := tool.Call{SessionID: sessionID, TurnID: turnID, CallID: "acp:" + request.ToolCallID, Name: tool.RequestUserInput, Args: args}
	p := &pendingUserInput{UserInputRequest: UserInputRequest{
		ID: turnID + ":" + call.CallID, SessionID: sessionID, TurnID: turnID, Title: form.Title, Args: args, Status: "waiting", nativeForm: true,
	}, ctx: ctx, wake: make(chan struct{}, 1), agy: &pendingAgyForm{schema: form}}
	display := e.showUserInput(ctx, call, p)
	e.mu.Lock()
	settleUserInputWait(p, time.Now())
	if !display.Ok && p.Status == "waiting" {
		p.Status = "failed"
		e.mu.Unlock()
		return cancelled, fmt.Errorf("could not display Antigravity question: %s", display.Content)
	}
	e.mu.Unlock()
	select {
	case <-p.wake:
	case <-ctx.Done():
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	settleUserInputWait(p, time.Now())
	if p.Status == "answered" {
		return acp.FormResponse{Action: "accept", Content: p.agy.content}, nil
	}
	return cancelled, nil
}

func (e *Engine) applyAgyInput(sessionID, turnID, callID string) error {
	e.mu.Lock()
	p := e.inputRequests[sessionID+":"+turnID+":"+callID]
	var answer *pendingSteer
	if p != nil && p.agy != nil {
		answer = p.agy.steer
	}
	e.mu.Unlock()
	if answer != nil {
		return e.applyTurnSteers(turnID, []pendingSteer{*answer})
	}
	return nil
}

func (e *Engine) answerAgyInput(ctx context.Context, req *UserInputRequest, in UserInputAction) (*UserInputReply, error) {
	if !IsDesktopRequest(ctx) {
		if err := e.CheckLocalAgentConversation(ctx, req.SessionID); err != nil {
			return nil, err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.inputRequests[req.SessionID+":"+req.ID]
	if p == nil || p.ctx.Err() != nil || p.Status != "waiting" {
		return nil, ErrTurnNotActive
	}
	var form store.ContentPart
	for _, part := range in.Parts {
		if part.Type == store.ContentPartFormResult {
			form = part
			break
		}
	}
	content, err := p.agy.schema.answers(form.Result)
	if err != nil {
		return nil, err
	}
	clientID := "input-flow-" + req.ID
	form.Title, form.Schema = p.Title, p.Args
	stored, err := e.store.AppendTurnSteer(ctx, store.AppendTurnSteerInput{
		SessionID: req.SessionID, TurnID: req.TurnID, ClientMessageID: clientID,
		UserMessageID: store.NewID("msg"), UserText: in.Text, UserParts: []store.ContentPart{form},
	})
	if err != nil {
		return nil, err
	}
	p.Status, p.agy.content = "answered", content
	if !stored.Duplicate {
		p.agy.steer = &pendingSteer{messageID: stored.UserMessage.ID, event: stored.Event}
	}
	p.wake <- struct{}{}
	return &UserInputReply{Request: p.UserInputRequest, SubmitResult: &SubmitResult{
		TurnID: req.TurnID, ClientMessageID: clientID, UserMessageID: stored.UserMessage.ID, Duplicate: stored.Duplicate,
	}}, nil
}
