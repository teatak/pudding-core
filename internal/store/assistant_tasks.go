package store

import (
	"context"
	"errors"
	"time"
)

var ErrAssistantTaskContextChanged = errors.New("the work conversation's project or capability changed; submit the task again")

// These are coordination links between independent root sessions, not children.
// Status and results are projected from the dispatch's own queued input/turn.
type AssistantTaskRun struct {
	TaskID              string    `json:"taskID"`
	AssistantSessionID  string    `json:"assistantSessionID"`
	SessionID           string    `json:"sessionID"`
	Title               string    `json:"title"`
	SourceTurnID        string    `json:"sourceTurnID"`
	ClientMessageID     string    `json:"clientMessageID"`
	TurnID              string    `json:"turnID,omitempty"`
	Status              string    `json:"status"`
	Summary             string    `json:"summary,omitempty"`
	AdditionalTurnInput bool      `json:"-"`
	CollectResult       bool      `json:"collectResult"`
	ResultCollected     bool      `json:"resultCollected"`
	CreatedAt           time.Time `json:"createdAt"`
}

func (r AssistantTaskRun) ResultMessageID() string {
	if r.AdditionalTurnInput {
		return "assistant_task_result_" + r.TurnID + "_" + r.ClientMessageID
	}
	if r.TurnID != "" {
		return "assistant_task_result_" + r.TurnID
	}
	return "assistant_task_result_" + r.ClientMessageID
}

type AssignAssistantTaskInput struct {
	AssistantSessionID string
	SourceTurnID       string
	CallID             string
	TaskID             string // Empty creates a new assignment; otherwise follows up.
	Title              string
	Session            *Session // New root session, or an existing active root.
	CreateSession      bool
	CollectResult      *bool // Nil defaults to true for new tasks and inherits the latest dispatch for follow-ups.
	Input              QueueInputInput
}

type AssistantTaskStore interface {
	AssignedTaskAccounts(ctx context.Context, taskID, provider string) (primary, executor string, err error)
	IsAssistantCreatedSession(context.Context, string, string) (bool, error)
	AssignAssistantTask(context.Context, AssignAssistantTaskInput) (*AssistantTaskRun, error)
	ListAssistantTaskRuns(context.Context, string) ([]AssistantTaskRun, error)
	PendingAssistantTaskSourceIDs(context.Context) ([]string, error)
	CollectAssistantTaskResults(context.Context, string) (bool, error)
	CollectAssistantTaskResultsForTurn(context.Context, string, string) (bool, error)
}
