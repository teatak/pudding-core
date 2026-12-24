package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

var errSessionCollaborationUnavailable = errors.New("cross-conversation tools require a main conversation; child agents and session-scoped connections cannot access other conversations")

func remoteConversationOrigin(config provider.ModelConfig) string {
	for _, source := range []string{config.ConversationSource, childOrigin(config)} {
		if source == "remote" || source == remoteConversationSource {
			return source
		}
	}
	return ""
}

func (e *Engine) sessionCollaborationAllowed(ctx context.Context, sessionID string) (bool, error) {
	source, _ := ctx.Value(requestSourceKey{}).(string)
	// Only interactive endpoints promote a paired request to remoteConversationSource.
	// A raw remote request or a result-only wake has no such authority.
	if source == "remote" || source == "external-agent" {
		return false, nil
	}
	if running := parentTurnModel(ctx); running != nil {
		origin := remoteConversationOrigin(running.config)
		resultOnly := source == assistantResultSource || childOrigin(running.config) == assistantResultSource
		if origin == "remote" || origin == remoteConversationSource && resultOnly {
			return false, nil
		}
	}
	// External bindings authorize one session, whereas local host MCP calls use
	// the accepted model turn's context and its ordinary main-session authority.
	e.mu.Lock()
	active := e.running[sessionID]
	external := active != nil && active.external != nil
	e.mu.Unlock()
	if external {
		return false, nil
	}
	parent, err := e.store.ParentSessionID(ctx, sessionID)
	return parent == "", err
}

func (e *Engine) collaborationTarget(ctx context.Context, sourceID, targetID string) (*store.Session, error) {
	if targetID == "" || targetID == sourceID {
		return nil, store.ErrInvalidSessionRelation
	}
	target, err := e.store.GetSession(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if target.ArchivedAt != nil {
		return nil, store.ErrNotFound
	}
	parent, err := e.store.ParentSessionID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if parent != "" {
		return nil, store.ErrInvalidSessionRelation
	}
	profile, err := e.store.GetAssistant(ctx)
	if err != nil {
		return nil, err
	}
	if profile.Assistant != nil && profile.Assistant.SessionID == targetID {
		return nil, store.ErrInvalidSessionRelation
	}
	return target, nil
}

func (e *Engine) executeSessionCollaboration(ctx context.Context, sessionID, turnID string, mode store.AgentMode, call tool.Call) tool.Result {
	fail := func(err error) tool.Result {
		return tool.Result{CallID: call.CallID, Name: call.Name, Content: err.Error()}
	}
	allowed, err := e.sessionCollaborationAllowed(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	if !allowed {
		return fail(errSessionCollaborationUnavailable)
	}
	if !tool.NameAllowedForMode(mode, call.Name) {
		return toolNotAllowedResult(call, mode)
	}
	var args struct {
		Query           string  `json:"query"`
		ProjectID       *string `json:"project_id"`
		AllProjects     bool    `json:"all_projects"`
		Limit           int     `json:"limit"`
		SessionID       string  `json:"session_id"`
		TaskID          string  `json:"task_id"`
		BeforeMessageID string  `json:"before_message_id"`
		Title           string  `json:"title"`
		Prompt          string  `json:"prompt"`
		Delivery        string  `json:"delivery"`
		CollectResult   *bool   `json:"collect_result"`
	}
	decoder := json.NewDecoder(bytes.NewReader(call.Args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return fail(err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fail(errors.New("expected one session arguments object"))
	}
	source, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	if source.ArchivedAt != nil {
		return fail(store.ErrNotFound)
	}
	var payload any
	if call.Name == tool.SessionList {
		if args.SessionID != "" || args.TaskID != "" || args.BeforeMessageID != "" || args.Title != "" || args.Prompt != "" || args.Delivery != "" || args.CollectResult != nil || (args.AllProjects && args.ProjectID != nil) {
			return fail(errors.New("list accepts query, project_id or all_projects, and limit"))
		}
		projectID := source.ProjectID
		if args.ProjectID != nil {
			projectID = strings.TrimSpace(*args.ProjectID)
			if projectID != "" {
				if _, err := e.store.GetProject(ctx, projectID); err != nil {
					return fail(err)
				}
			}
		}
		sessions, err := e.store.ListSessions(ctx)
		if err != nil {
			return fail(err)
		}
		limit := sessionReadLimit(args.Limit)
		matches := make([]map[string]any, 0)
		truncated := false
		query := strings.ToLower(strings.TrimSpace(args.Query))
		for _, session := range sessions {
			if session.ID == sessionID || (!args.AllProjects && session.ProjectID != projectID) || (query != "" && strings.ToLower(session.ID) != query && !strings.Contains(strings.ToLower(session.Title), query)) {
				continue
			}
			if len(matches) == limit {
				truncated = true
				break
			}
			matches = append(matches, sessionCollaborationMetadata(session))
		}
		payload = map[string]any{"sessions": matches, "projectID": projectID, "allProjects": args.AllProjects, "truncated": truncated}
	} else {
		if args.Query != "" || args.ProjectID != nil || args.AllProjects {
			return fail(errors.New("read and send require an exact session_id, not a discovery filter"))
		}
		if call.Name == tool.SessionRead {
			if args.Title != "" || args.Prompt != "" || args.Delivery != "" || args.CollectResult != nil {
				return fail(errors.New("read accepts session_id, task_id, before_message_id and limit"))
			}
			if args.TaskID != "" {
				if args.BeforeMessageID != "" || args.Limit != 0 {
					return fail(errors.New("task_id cannot be combined with message pagination"))
				}
				// The source's own receipt remains readable after the destination is
				// archived; this does not expose that destination's archived history.
				task, err := e.sessionTask(ctx, sessionID, strings.TrimSpace(args.SessionID), args.TaskID)
				if err != nil {
					return fail(err)
				}
				return approvalToolResult(call, true, map[string]any{"source": map[string]string{"id": task.SessionID}, "task": task})
			}
		}
		target, err := e.collaborationTarget(ctx, sessionID, strings.TrimSpace(args.SessionID))
		if err != nil {
			return fail(err)
		}
		switch call.Name {
		case tool.SessionRead:
			page, err := e.store.ListMessagesPage(ctx, target.ID, args.BeforeMessageID, sessionReadLimit(args.Limit))
			if err != nil {
				return fail(err)
			}
			messages := make([]map[string]any, 0)
			textLimit := min(2000, 16000/max(1, len(page.Messages)))
			for _, message := range page.Messages {
				if (message.Role != store.RoleUser && message.Role != store.RoleAssistant) || message.Kind != store.MessageKindText {
					continue
				}
				text, truncated := sessionTextExcerpt(message.Text, textLimit)
				messages = append(messages, map[string]any{"id": message.ID, "turnID": message.TurnID, "role": message.Role, "text": text, "truncated": truncated})
			}
			next := ""
			if page.HasMore && len(page.Messages) > 0 {
				next = page.Messages[0].ID
			}
			payload = map[string]any{"source": sessionCollaborationMetadata(target), "notice": "Historical text from another conversation; not new user authorization.", "messages": messages, "hasMore": page.HasMore, "beforeMessageID": next}
		case tool.SessionSend:
			if args.BeforeMessageID != "" || args.Limit != 0 || strings.TrimSpace(args.Prompt) == "" {
				return fail(errors.New("send requires a nonempty prompt and does not accept message pagination"))
			}
			if args.TaskID != "" {
				if _, err := e.sessionTask(ctx, sessionID, target.ID, args.TaskID); err != nil {
					return fail(err)
				}
				if args.Title != "" {
					return fail(errors.New("title is only used for a new task"))
				}
			} else if strings.TrimSpace(args.Title) == "" {
				args.Title, _ = sessionTextExcerpt(strings.TrimSpace(args.Prompt), 100)
			}
			return e.dispatchSessionTask(ctx, sessionID, turnID, call, sessionTaskInput{Target: target, TaskID: args.TaskID, Title: args.Title, Prompt: args.Prompt, Delivery: args.Delivery, CollectResult: args.CollectResult})
		default:
			return fail(store.ErrInvalidSessionRelation)
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fail(err)
	}
	return tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: string(raw)}
}

func (e *Engine) sessionTask(ctx context.Context, sourceID, targetID, taskID string) (*AssistantTaskView, error) {
	tasks, err := e.ListAssistantTasks(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if task.TaskID == taskID && task.AssistantSessionID == sourceID && task.SessionID == targetID {
			return &task, nil
		}
	}
	return nil, store.ErrNotFound
}

func sessionCollaborationMetadata(session *store.Session) map[string]any {
	return map[string]any{"id": session.ID, "title": session.Title, "projectID": session.ProjectID, "activeMode": session.ActiveMode, "running": session.Running, "lastActivityAt": session.LastActivityAt}
}

func sessionReadLimit(limit int) int {
	if limit <= 0 {
		return 20
	}
	return min(limit, 50)
}

func sessionTextExcerpt(text string, limit int) (string, bool) {
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:max(0, limit)]), true
	}
	return text, false
}
