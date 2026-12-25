// Package event 定义 session-scoped 事件协议(docs/technology-decisions.md 第 8 节)。
// 本文件是事件契约的 Go 侧唯一来源;web 侧镜像在 contracts/events.ts,
// 字段名必须一一对应,对照表见 docs/contracts-checklist.md。
package event

import "encoding/json"

type Kind string

const (
	SessionDirectoriesChanged Kind = "session.directories.changed"
	SessionApprovalChanged    Kind = "session.approval.changed"
	WidgetNotice              Kind = "widget.notice"
	AssistantCall             Kind = "assistant.call"
	CollaborationChanged      Kind = "collaboration.changed"
	TurnLocalAgentContext     Kind = "turn.local_agent_context"
	TurnStarted               Kind = "turn.started"
	TurnDelta                 Kind = "turn.delta"
	TurnTool                  Kind = "turn.tool"
	TurnCompaction            Kind = "turn.compaction"
	TurnCompacted             Kind = "turn.compacted"
	TurnCompleted             Kind = "turn.completed"
	TurnFailed                Kind = "turn.failed"
	TurnCancelled             Kind = "turn.cancelled"
	InputQueued               Kind = "input.queued"
	InputUpdated              Kind = "input.updated"
	InputSteered              Kind = "input.steered"
	InputSteerFailed          Kind = "input.steer_failed"
	AudioBindings             Kind = "audio.bindings"
	AudioInputLevel           Kind = "audio.input_level"
	ApprovalRequested         Kind = "approval.requested"
	ApprovalResolved          Kind = "approval.resolved"
	ProcessStarted            Kind = "process.started"
	ProcessFinished           Kind = "process.finished"
	ProcessStopped            Kind = "process.stopped"
	ProcessRemoved            Kind = "process.removed"
	// SessionTitled:自动标题写回(首条消息摘要或首轮主题),
	// 前端据此刷新会话列表。不落库:标题事实源是 sessions 表,丢事件由
	// sessions 轮询兜底。
	SessionTitled Kind = "session.titled"
	Ping          Kind = "ping"
)

// Event 的字段按 Kind 选填:
//
//	turn.started   seq, turnID, clientMessageID, userMessageID?, retryOfTurnID?, text?
//	turn.delta     turnID, part, delta      (不落库,无 seq)
//	turn.tool      turnID, callID, name, phase, argsDelta/stream/content/ok/summaryKind/summaryCount/attachments/approval (不落库,无 seq)
//	turn.completed seq, turnID, assistantMessageID
//	turn.compaction turnID, phase (started|finished, transient across all summary batches)
//	turn.compacted seq, turnID, assistantMessageID (summary committed; turn stays running)
//	turn.failed    seq, turnID, error       (有部分输出时附 assistantMessageID + interrupted)
//	turn.cancelled seq, turnID              (有部分输出时附 assistantMessageID + interrupted)
//	input.queued   seq, clientMessageID, text?, status
//	input.updated  seq, clientMessageID, text?, status
//	input.steered  seq, turnID, clientMessageID, userMessageID, text?, parts?
//	input.steer_failed  turnID (transient; the original user message remains)
//	audio.bindings inputOwner, inputMode, inputLevel
//	audio.input_level inputLevel
//	approval.requested turnID, callID, approvalID, approvalKind, title, reason, risk, payload
//	approval.resolved  turnID, callID, approvalID, approvalKind, status
//	process.*         turnID, callID, payload(background process snapshot)
//	ping           —                        (心跳,不落库,无 seq)
//
// 纯附件输入的 text 为空时省略;接收方将缺省 text 解释为空字符串,
// 附件仍以 canonical message.parts 为事实源。
type Event struct {
	RetryOfTurnID string `json:"retryOfTurnID,omitempty"`
	// Seq 是 per-session 单调递增序号,仅落库的 lifecycle 事件持有(>0),
	// 同时作为 SSE 的 id 字段承载 Last-Event-ID 续传。
	Seq                int64           `json:"seq,omitempty"`
	SessionID          string          `json:"sessionID"`
	Kind               Kind            `json:"kind"`
	TurnID             string          `json:"turnID,omitempty"`
	ClientMessageID    string          `json:"clientMessageID,omitempty"`
	UserMessageID      string          `json:"userMessageID,omitempty"`
	Part               string          `json:"part,omitempty"` // turn.delta:text|thought
	Delta              string          `json:"delta,omitempty"`
	Text               string          `json:"text,omitempty"`
	Parts              json.RawMessage `json:"parts,omitempty"` // canonical user parts at input/turn boundary
	Status             string          `json:"status,omitempty"`
	InputOwner         string          `json:"inputOwner,omitempty"`
	InputMode          string          `json:"inputMode,omitempty"`
	InputLevel         *float64        `json:"inputLevel,omitempty"`
	CallID             string          `json:"callID,omitempty"` // turn.tool 专用
	Name               string          `json:"name,omitempty"`
	Phase              string          `json:"phase,omitempty"`
	ToolKind           string          `json:"toolKind,omitempty"`
	ArgsText           string          `json:"argsText,omitempty"` // reconnect snapshot; replaces accumulated arguments
	ArgsDelta          string          `json:"argsDelta,omitempty"`
	Stream             string          `json:"stream,omitempty"`
	Ok                 *bool           `json:"ok,omitempty"`
	Content            string          `json:"content,omitempty"`
	SummaryKind        string          `json:"summaryKind,omitempty"`
	SummaryCount       int             `json:"summaryCount,omitempty"`
	Approval           *ToolApproval   `json:"approval,omitempty"`
	Attachments        []Attachment    `json:"attachments,omitempty"`
	ApprovalID         string          `json:"approvalID,omitempty"`
	ApprovalKind       string          `json:"approvalKind,omitempty"`
	Title              string          `json:"title,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	Risk               string          `json:"risk,omitempty"`
	Payload            json.RawMessage `json:"payload,omitempty"`
	AssistantMessageID string          `json:"assistantMessageID,omitempty"`
	Interrupted        bool            `json:"interrupted,omitempty"`
	Error              string          `json:"error,omitempty"`
}

// ToolApproval is display metadata. It never grants access or forms part of a
// tool's model-facing output. The final decision may differ from the review.
type ToolApproval struct {
	Status string      `json:"status"`
	Source string      `json:"source"`
	Reason string      `json:"reason,omitempty"` // Policy code for display, distinct from the reviewer's explanation.
	Review *ToolReview `json:"review,omitempty"`
}

type ToolReview struct {
	Model        string   `json:"model"`
	Decision     string   `json:"decision"`
	Reason       string   `json:"reason,omitempty"` // Short, user-facing explanation for ASK or DENY.
	DurationMS   int64    `json:"durationMs"`
	InputTokens  *int     `json:"inputTokens,omitempty"`
	OutputTokens *int     `json:"outputTokens,omitempty"`
	Cost         *float64 `json:"cost,omitempty"` // Reported provider units, never inferred from price multipliers.
}

type Attachment struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	AttachmentKey   string `json:"attachmentKey"`
	URL             string `json:"url"`
	MIME            string `json:"mime"`
	Size            int64  `json:"size"`
	Origin          string `json:"origin,omitempty"`
	SourcePath      string `json:"sourcePath,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	AudioTranscript string `json:"audioTranscript,omitempty"`
}

// Persistent 报告该事件是否属于落库的 lifecycle 事件;
// turn.delta、session.titled 与 ping 只走 SSE 不落 events 表。
func (e Event) Persistent() bool {
	return e.Kind != TurnDelta &&
		e.Kind != TurnTool &&
		e.Kind != TurnCompaction &&
		e.Kind != ApprovalRequested &&
		e.Kind != ApprovalResolved &&
		e.Kind != ProcessStarted &&
		e.Kind != ProcessFinished &&
		e.Kind != ProcessStopped &&
		e.Kind != ProcessRemoved &&
		e.Kind != AudioBindings &&
		e.Kind != AudioInputLevel &&
		e.Kind != Ping &&
		e.Kind != SessionApprovalChanged &&
		e.Kind != SessionTitled
}
