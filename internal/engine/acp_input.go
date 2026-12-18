package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

const acpAskQuestion = "acp.ask_question"

func isACPQuestion(name string) bool {
	return name == acpAskQuestion || name == agyAskQuestion
}

// ACP choice labels can differ from wire values. Some agents also supply
// a sibling free-text field for each question allowing an "Other" answer.
type acpFormField struct {
	Type     string
	Title    string
	Enum     []string
	OneOf    []struct{ Const, Title string }
	AnyOf    []struct{ Const, Title string }
	Items    *acpFormField
	MinItems *float64
	MaxItems *float64
	Minimum  *float64
	Maximum  *float64
}

type acpFormOption struct {
	Title string `json:"title,omitempty"`
	Value any    `json:"value"`
}

type acpFormStep struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Required    bool            `json:"required"`
	Options     []acpFormOption `json:"options,omitempty"`
	CustomField string          `json:"customField,omitempty"`
	CustomLabel string          `json:"customLabel,omitempty"`
	Min         *float64        `json:"min,omitempty"`
	Max         *float64        `json:"max,omitempty"`
	Integer     bool            `json:"integer,omitempty"`
}

type acpForm struct {
	Type  string        `json:"type"`
	Title string        `json:"title"`
	Steps []acpFormStep `json:"steps"`
}

func acpQuestionForm(request acp.FormRequest) (*acpForm, error) {
	var schema struct {
		Type       string
		Properties map[string]acpFormField
		Required   []string
	}
	if err := json.Unmarshal(request.Schema, &schema); err != nil || schema.Type != "object" || len(schema.Properties) == 0 {
		return nil, errors.New("expected an ACP question form with fields")
	}
	form := &acpForm{Type: "form", Title: request.Message}
	keys := slices.Sorted(maps.Keys(schema.Properties))
	// Keep numbered questions in order (q0, q1, …, q10).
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
		step := acpFormStep{ID: key, Title: field.Title, Required: slices.Contains(schema.Required, key)}
		if step.Title == "" {
			step.Title = key
		}
		if key == "" || key == "type" || key == "title" {
			return nil, fmt.Errorf("unsupported question field %q", key)
		}
		choices := field.OneOf
		switch field.Type {
		case "boolean":
			step.Type = "single_select"
			step.Options = []acpFormOption{{Value: true}, {Value: false}}
		case "integer", "number":
			step.Type, step.Min, step.Max = "number_input", field.Minimum, field.Maximum
			step.Integer = field.Type == "integer"
		case "string":
			step.Type = "text_input"
		case "array":
			if field.Items == nil {
				return nil, fmt.Errorf("missing choices for %s", key)
			}
			step.Type, step.Min, step.Max = "multi_select", field.MinItems, field.MaxItems
			field, choices = *field.Items, field.Items.AnyOf
		default:
			return nil, fmt.Errorf("unsupported ACP question field type %q", field.Type)
		}
		for _, choice := range choices {
			step.Options = append(step.Options, acpFormOption{Title: choice.Title, Value: choice.Const})
		}
		for _, choice := range field.Enum {
			step.Options = append(step.Options, acpFormOption{Title: choice, Value: choice})
		}
		if len(choices)+len(field.Enum) > 0 {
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
func (f *acpForm) answers(result json.RawMessage) (map[string]json.RawMessage, error) {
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
		if !step.accepts(raw) {
			return nil, ErrEmptyInput
		}
		out[step.ID] = raw
	}
	return out, nil
}

func (step acpFormStep) accepts(raw json.RawMessage) bool {
	inRange := func(n float64) bool {
		return (step.Min == nil || n >= *step.Min) && (step.Max == nil || n <= *step.Max)
	}
	isOption := func(value any) bool {
		return slices.ContainsFunc(step.Options, func(option acpFormOption) bool { return option.Value == value })
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	switch step.Type {
	case "text_input":
		_, ok := value.(string)
		return ok
	case "number_input":
		n, ok := value.(float64)
		return ok && inRange(n) && (!step.Integer || n == math.Trunc(n))
	case "single_select":
		return isOption(value)
	case "multi_select":
		selected, ok := value.([]any)
		if !ok || !inRange(float64(len(selected))) {
			return false
		}
		for _, choice := range selected {
			if !isOption(choice) {
				return false
			}
		}
		return true
	}
	return false
}

type pendingACPForm struct {
	schema  *acpForm
	content map[string]json.RawMessage
	steer   *pendingSteer
}

func (e *Engine) requestACPInput(ctx context.Context, sessionID, turnID, callID string, form *acpForm) (acp.FormResponse, error) {
	cancelled := acp.FormResponse{Action: "cancel"}
	args, err := json.Marshal(form)
	if err != nil {
		return cancelled, err
	}
	call := tool.Call{SessionID: sessionID, TurnID: turnID, CallID: callID, Name: tool.RequestUserInput, Args: args}
	p := &pendingUserInput{UserInputRequest: UserInputRequest{
		ID: turnID + ":" + call.CallID, SessionID: sessionID, TurnID: turnID, Title: form.Title, Args: args, Status: "waiting", nativeForm: true,
	}, ctx: ctx, wake: make(chan struct{}, 1), acp: &pendingACPForm{schema: form}}
	display := e.showUserInput(ctx, call, p)
	e.mu.Lock()
	settleUserInputWait(p, time.Now())
	if !display.Ok && p.Status == "waiting" {
		p.Status = "failed"
		e.mu.Unlock()
		return cancelled, fmt.Errorf("could not display ACP question: %s", display.Content)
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
		return acp.FormResponse{Action: "accept", Content: p.acp.content}, nil
	}
	return cancelled, nil
}

func (e *Engine) applyACPInput(sessionID, turnID, callID string) error {
	e.mu.Lock()
	p := e.inputRequests[sessionID+":"+turnID+":"+callID]
	var answer *pendingSteer
	if p != nil && p.acp != nil {
		answer = p.acp.steer
	}
	e.mu.Unlock()
	if answer != nil {
		return e.applyTurnSteers(turnID, []pendingSteer{*answer})
	}
	return nil
}

func (e *Engine) answerACPInput(ctx context.Context, req *UserInputRequest, in UserInputAction) (*UserInputReply, error) {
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
	content, err := p.acp.schema.answers(form.Result)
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
	p.Status, p.acp.content = "answered", content
	if !stored.Duplicate {
		p.acp.steer = &pendingSteer{messageID: stored.UserMessage.ID, event: stored.Event}
	}
	p.wake <- struct{}{}
	return &UserInputReply{Request: p.UserInputRequest, SubmitResult: &SubmitResult{
		TurnID: req.TurnID, ClientMessageID: clientID, UserMessageID: stored.UserMessage.ID, Duplicate: stored.Duplicate,
	}}, nil
}
