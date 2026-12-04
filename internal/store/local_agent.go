package store

import (
	"context"
	"time"
)

// LocalAgentState is the durable link to the CLI-owned conversation. Pudding
// keeps display history; the agent owns its inference context and compaction.
type LocalAgentState struct {
	Provider       string `json:"-"`
	AccountID      string `json:"-"`
	SessionID      string `json:"sessionID"`
	AgentSessionID string `json:"agentSessionID"`
	Executable     string `json:"executable"`
	CWD            string `json:"cwd"`
	// Versions of instructions delivered to this ACP session.
	ProjectRulesDigest     string            `json:"projectRulesDigest,omitempty"`
	UserInstructionsDigest string            `json:"userInstructionsDigest,omitempty"`
	GuideDigests           map[string]string `json:"guideDigests,omitempty"`
	LastTurnID             string            `json:"lastTurnID"`
	PendingQuestionID      string            `json:"pendingQuestionID,omitempty"`
	ContextUsed            int               `json:"contextUsed"`
	CodexReportedTotal     int               `json:"codexReportedTotal,omitempty"`
	ContextSize            int               `json:"contextSize"`
	Image                  bool              `json:"image"`
	Audio                  bool              `json:"audio"`
	EmbeddedContext        bool              `json:"embeddedContext"`
}

// LocalAgentContext records why this turn uses a newly created ACP context.
type LocalAgentContext struct {
	Reason string `json:"reason"` // first_use, directory_changed, session_unavailable
}

type LocalAgentStore interface {
	RecordLocalAgentContext(context.Context, string, string, LocalAgentContext) error
	GetLocalAgentState(ctx context.Context, sessionID, provider, accountID string) (*LocalAgentState, error)
	PutLocalAgentState(context.Context, *LocalAgentState) error
	QueueAgyCleanup(ctx context.Context, agentID string, after time.Time) error
	ListAgyCleanup(ctx context.Context, now time.Time) ([]string, error)
	FinishAgyCleanup(ctx context.Context, agentID string) error
	LookupSubmission(context.Context, string, string) (*Turn, *QueuedInput, error)
}
