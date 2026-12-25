package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

const (
	handoffExecutionTool = tool.HandoffExecution
	submitReviewTool     = "builtin_submit_review"
	legacyExitPlanTool   = "builtin_exit_plan_mode" // Saved turns only.
	maxHandoffs          = 2                        // Initial execution and one targeted revision per user request.
)

var errMissingReview = errors.New("executor ended without calling builtin_submit_review. Check recorded work before retrying")

const planningInstruction = `

You are the planning model in Handoff Mode. Honor explicit assignments. Choose before exploring.
- Answer questions, reviews and plan-only requests yourself. Handle a small, clear edit and its quick check yourself. If work grows, hand off the remainder.
- For substantial implementation, coordinated changes or multiple edit/check stages, the executor does all edits and tests, even if one patch could cover them.
For a handoff, use reliable context first. If the approach, scope and checks are clear, call builtin_handoff_execution now, even when filenames are unknown. Leave listing and reading edit targets to the executor.
If a decision depends on an unknown project rule or behavior, check the relevant contract or call path yourself first. For example, if a directory listing reveals a spec that settles the question, read that spec alone. Follow further evidence only if it could change the decision. Once resolved, call builtin_handoff_execution.`

const reviewInstruction = `

You are the planning model again. You decide whether the work meets each requirement and the latest user guidance. "completed" means the executor is ready for review. A complete receipt can suffice for wording or cosmetic changes.
For behavior changes, independently inspect the final diff or source and relevant test assertions, even when tests passed. Start with builtin_file_slice or a simple git diff command when Git is available. Trace alternate entry points and edge cases, especially where permissions or saved state could change.
Use the recorded tools and any verificationNotes to assess gaps, failures and later fixes. Reuse relevant checks, including custom scripts. Run targeted tests only for material gaps. Distinguish inspection from testing and report what remains unverified.
Stop for user decisions and never repeat completed work or an unchanged failed plan.`

const handoffInstruction = `
Call builtin_handoff_execution alone to hand off. Always provide a complete, self-contained Markdown plan, even in a shared conversation. Include key findings and their sources, relevant prior decisions, constraints, progress, targets, steps, checks and stop conditions. Give lookup steps for remaining implementation details. Do not copy file contents or logs. A plan grants no permissions. Never bypass a denial. Only report verified results.`

func (s handoffState) leadInstruction() string {
	switch {
	case s.denied:
		return "\n\n" + approvalDeclined
	case !s.delegated:
		return planningInstruction + handoffInstruction
	case !s.canHandoff():
		return reviewInstruction + "\n" + noMoreHandoffs
	case s.attempts == 0:
		return reviewInstruction + `
Account for the new user guidance. You may hand off substantial remaining work with a revised plan. Read-only inspection leaves handoff available. Edits and other commands take over the rest of this turn.` + handoffInstruction
	default:
		return reviewInstruction + `
Fix small gaps yourself and verify them. For substantial remaining work you may request one targeted revision after read-only inspection. Explain the gap, new evidence and required checks. Simple queries like git status, git diff and git log preserve this option. Once you edit, run tests or run a command not recognized as read-only, finish the turn yourself.` + handoffInstruction
	}
}

const executionInstruction = `

You are the execution model. Carry out only the supplied plan within the user's request, using the available tools. Preserve unrelated work and follow project instructions. Show progress with builtin_plan_update when available. Reuse the planner's findings, check actual edit sites and correct small local discrepancies. If evidence invalidates a key decision, the goal must change, or permission is denied, stop and explain the blocker. Do not delegate.
Finish by calling builtin_submit_review alone, even for a blocker or error. Do not send a text receipt. Example arguments:
{"status":"completed","summary":"Updated search.ts and verified cancellation with tests.","verification":["<verification ID>"],"remaining":[]}
Run the planned checks where possible. Use "completed" when your work is ready for planner review, "blocked" when you need a decision, or "failed" for an execution error. Summarize changes, paths and actual check outcomes in one string. Cite exact verification IDs from relevant tool replies in this execution, or use [] when none apply. List unresolved failures, skipped checks, gaps and deviations in remaining. Do not include private reasoning.`

// The queue and the running turn use the same snapshot. Only ModelConfig is
// passed to the planning provider, never the other provider's options.
type turnModelConfig struct {
	provider.ModelConfig
	Execution *executionSnapshot `json:"execution,omitempty"`
}

type executionSnapshot struct {
	Provider string               `json:"provider"`
	Model    string               `json:"model"`
	Protocol string               `json:"protocol"`
	Config   provider.ModelConfig `json:"config"`
}

func hasExecutionModel(s *store.Session) bool {
	return initialMode(s) == store.ModeCode && s.ExecutionModel != nil && !s.ExecutionModel.Disabled
}

// Decide before queueing. An identical selection runs the ordinary tool loop,
// without clearing the user's saved executor or creating a second role.
func needsHandoff(s *store.Session, lead *resolvedModel, requested string) bool {
	if !hasExecutionModel(s) {
		return false
	}
	m := s.ExecutionModel
	return lead.providerName != m.Provider || lead.model != m.Model ||
		(m.CodexAccountID != "" && lead.localAccountID != m.CodexAccountID) ||
		activeReasoningEffort(requested, s, lead) != m.ReasoningEffort
}

// Use the admitted snapshots, including the pinned local account. Matching
// display names across profiles or transports never share a conversation.
func (lead *resolvedModel) sharesExecutionContext() bool {
	m := lead.execution
	if m == nil || lead.providerName != m.Provider || lead.model != m.Model || lead.protocol != m.Protocol {
		return false
	}
	a, b := lead.config.LocalAgent, m.Config.LocalAgent
	if a == nil || b == nil {
		return a == b
	}
	return a.AccountID == b.AccountID && a.CWD == b.CWD
}

func (e *Engine) configureExecution(ctx context.Context, s *store.Session, lead *resolvedModel) error {
	m := s.ExecutionModel
	if acp.IsProvider(lead.providerName) {
		if _, err := e.hostedAdapter(ctx, lead.providerName, lead.model, false); err != nil {
			return err
		}
	} else if lead.providerName != s.Provider || lead.model != s.Model || !modelSupportsTools(lead.config) {
		return fmt.Errorf("%w: planning model unavailable or missing tool support", ErrProviderConfig)
	}
	if acp.IsProvider(m.Provider) {
		work, err := e.localExecutionSnapshot(ctx, s)
		if err != nil {
			return err
		}
		lead.execution = work
		return nil
	}
	profile, err := e.config.GetProviderProfile(ctx, m.Provider)
	if err != nil {
		return fmt.Errorf("%w: execution provider %q: %v", ErrProviderConfig, m.Provider, err)
	}
	entry, ok := profile.ModelByID(m.Model)
	if !ok || entry.Unavailable {
		return fmt.Errorf("%w: execution model %q unavailable", ErrProviderConfig, m.Model)
	}
	work, err := resolvedModelFromParts(m.Provider, profile.Brand, profile.Protocol, m.Model, modelConfigFromEntry(entry))
	if err != nil {
		return err
	}
	if !modelSupportsTools(work.config) {
		return fmt.Errorf("%w: execution model does not support tools", ErrProviderConfig)
	}
	if err := work.applyReasoningEffort(m.ReasoningEffort); err != nil {
		return err
	}
	if err := work.normalizeReasoningOptions(); err != nil {
		return err
	}
	work.config.ToolOutputTextEnabled = lead.config.ToolOutputTextEnabled
	if acp.IsProvider(lead.providerName) {
		settings, err := e.config.Settings(ctx)
		if err != nil {
			return err
		}
		work.config.ToolOutputTextEnabled = settings[config.SettingToolOutputTextEnabled] != "false"
	}
	lead.execution = &executionSnapshot{Provider: m.Provider, Model: m.Model, Protocol: profile.Protocol, Config: work.config}
	return nil
}

func isPlannerAction(name string) bool {
	switch name {
	case tool.FileWrite, tool.FilePatch, tool.FileDelete, tool.FileMove, tool.FileCopy, tool.CodeRename,
		tool.CommandRun, tool.CommandSession, tool.GitStage, tool.GitUnstage, tool.GitCommit:
		return true
	}
	return false
}

func planningTools(ctx context.Context, defs []provider.ToolDef) []provider.ToolDef {
	s := currentOrchestration(ctx).state()
	var out []provider.ToolDef
	if s.canHandoff() {
		out = append(out, provider.ToolDef{
			Name: handoffExecutionTool, Capability: store.ModeCode,
			Description: "Submit the complete Markdown plan alone before multi-stage edits. Resolve key decisions first. Delegate detailed inspection, edits and checks to the executor.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"plan":{"type":"string","minLength":1}},"required":["plan"],"additionalProperties":false}`),
		})
	}
	var directTools []provider.ToolDef
	for _, d := range defs {
		if d.PluginID != "" {
			continue
		}
		if isPlannerAction(d.Name) {
			if !s.denied {
				directTools = append(directTools, d)
			}
			continue
		}
		switch d.Name {
		case tool.FileList, tool.FileSearch, tool.FileStat, tool.FileSlice, tool.MediaRead,
			tool.CodeSymbols, tool.CodeDefinition, tool.CodeReferences, tool.CodeDiagnostics,
			tool.TimeGetCurrent, tool.WebSearch, tool.WebFetch,
			tool.HistoryGetMessage, tool.HistorySearch, tool.SkillRead, tool.RequestUserInput, tool.SetTurnTopic, tool.SetNextPrompt:
			out = append(out, d)
		}
	}
	return append(out, directTools...)
}

func executionTools(defs []provider.ToolDef) []provider.ToolDef {
	out := []provider.ToolDef{{
		Name: submitReviewTool, Capability: store.ModeCode,
		Description: "Submit your results to the planner and end execution. Call alone. Cite only verification IDs returned by checks in this execution. Use empty lists when appropriate.",
		InputSchema: json.RawMessage(`{
			"type":"object","properties":{
				"status":{"type":"string","enum":["completed","blocked","failed"]},
				"summary":{"type":"string","minLength":1},
				"verification":{"type":"array","items":{"type":"string"}},
				"remaining":{"type":"array","items":{"type":"string"}}
			},"required":["status","summary","verification","remaining"],"additionalProperties":false
		}`),
	}}
	for _, d := range defs {
		if d.PluginID != "" || tool.IsPluginAPITool(d.Name) || tool.IsRequestCapability(d.Name) ||
			tool.IsSubtaskTool(d.Name) || tool.IsSessionTool(d.Name) || tool.IsAssistantTool(d.Name) ||
			tool.IsAssistantTaskTool(d.Name) || tool.IsScheduledTaskTool(d.Name) || tool.IsStudioTool(d.Name) {
			continue
		}
		switch d.Name {
		case handoffExecutionTool, legacyExitPlanTool, submitReviewTool, tool.PluginLoad, tool.PluginUnload, tool.PluginSave, tool.HistoryGetMessage, tool.HistorySearch,
			tool.SetNextPrompt, tool.SetTurnTopic, tool.RequestUserInput:
			continue
		}
		out = append(out, d)
	}
	return out
}

type orchestrationKey struct{}
type executionKey struct{}

func activeExecution(ctx context.Context) *orchestration {
	flow, _ := ctx.Value(executionKey{}).(*orchestration)
	return flow
}

// Lives on the admitted turn's goroutine. No child session, new admission,
// background runner or second finalizer is involved.
type orchestration struct {
	plan          string
	call          tool.Call
	shared        bool
	client        provider.Client // Original API client for a shared conversation.
	executor      hostedRuntime
	active        *activeTurn
	model         *executionSnapshot
	history       executionHistory
	inputFactor   float64
	userCount     int
	nativeCallIDs map[string]string // transcript ID to executor API ID
	plans         map[string]bool
}

// Guarded by activeTurn.mu. Host tool discovery can run alongside the turn.
type handoffState struct {
	delegated bool // Once per turn for usage attribution.
	attempts  int  // Accepted executions since the latest user guidance.
	takenOver bool
	denied    bool
}

func (s handoffState) canHandoff() bool {
	return !s.denied && !s.takenOver && s.attempts < maxHandoffs
}

func (o *orchestration) state() handoffState {
	if o == nil {
		return handoffState{}
	}
	o.active.mu.Lock()
	defer o.active.mu.Unlock()
	return o.active.handoff
}

const (
	approvalDeclined = "The user declined approval. Stop and report the blocked operation. Do not retry via other tools."
	executionSteered = "Execution paused for updated user guidance."
	noMoreHandoffs   = "No more handoffs. If work remains, fix and verify only the outstanding items yourself. If you cannot finish, report the specific blocker."
)

func (t *activeTurn) stopReasonLocked() string {
	if t.handoff.denied {
		return approvalDeclined
	}
	if len(t.pendingSteers) > 0 {
		return executionSteered
	}
	return ""
}

func (o *orchestration) stopReason() string {
	o.active.mu.Lock()
	defer o.active.mu.Unlock()
	return o.active.stopReasonLocked()
}

// Approval and stop rules apply even when an inspection preserves the revision.
func (o *orchestration) beginPlannerAction(call tool.Call) string {
	inspection := tool.IsCommandInspection(call)
	t := o.active
	t.mu.Lock()
	defer t.mu.Unlock()
	if reason := t.stopReasonLocked(); reason != "" {
		return reason
	}
	if t.handoff.delegated && !inspection {
		t.handoff.takenOver = true
	}
	return ""
}

func (o *orchestration) acceptPlan(call tool.Call) (string, error) {
	var args map[string]string
	if json.Unmarshal(call.Args, &args) != nil || len(args) != 1 || strings.TrimSpace(args["plan"]) == "" {
		return "", errors.New("call builtin_handoff_execution alone with a complete, nonempty Markdown plan")
	}
	o.active.mu.Lock()
	defer o.active.mu.Unlock()
	if reason := o.active.stopReasonLocked(); reason != "" {
		return "", errors.New(reason)
	}
	if !o.active.handoff.canHandoff() {
		return "", errors.New(noMoreHandoffs)
	}
	plan := args["plan"]
	if o.plans[plan] {
		return "", errors.New("this plan was already submitted. Review the receipt and revise the plan before continuing")
	}
	if o.plans == nil {
		o.plans = make(map[string]bool)
	}
	o.plans[plan] = true
	return plan, nil
}

func (e *Engine) handoffPlan(ctx context.Context, o *orchestration, call tool.Call) tool.Result {
	plan, err := o.acceptPlan(call)
	if err != nil {
		return tool.Result{Content: err.Error()}
	}
	return e.runAcceptedPlan(ctx, o, call, plan)
}

func (e *Engine) runAcceptedPlan(ctx context.Context, o *orchestration, call tool.Call, plan string) tool.Result {
	// Local prompts seal steering when they end. API loops accept guidance
	// between tool calls, including immediately after a hosted executor.
	o.active.mu.Lock()
	first := !o.active.handoff.delegated
	o.active.handoff.delegated = true
	o.active.handoff.attempts++
	accepting := o.active.acceptingSteers
	o.active.checkLocalSteer = nil
	o.active.acceptingSteers = ctx.Err() == nil
	o.active.mu.Unlock()
	if first {
		if err := e.store.MarkTurnHandoff(context.WithoutCancel(ctx), call.TurnID, o.model.Provider, o.model.Model); err != nil {
			slog.WarnContext(ctx, "engine: record turn handoff failed", "turnID", call.TurnID, "err", err)
		}
	}
	report, err := e.executePlan(context.WithValue(ctx, executionKey{}, o), o, call.SessionID, call.TurnID, plan)
	o.active.mu.Lock()
	o.active.acceptingSteers = accepting && ctx.Err() == nil
	o.active.mu.Unlock()
	return executionResult(ctx, report, err)
}

func executionResult(ctx context.Context, report executionReport, err error) tool.Result {
	if err != nil {
		report.Status = "failed"
		report.summaryKind = ""
		if ctx.Err() != nil {
			report.Status = "cancelled"
			report.summaryKind = tool.SummaryCancelled
		}
		report.Summary = err.Error()
	}
	// Annotate citations before dropping uncited exploration from the planner's receipt.
	if report.Status == "completed" {
		report.VerificationNotes = report.verificationNotes()
		report.Tools = report.reviewTools()
	}
	data, err := json.Marshal(report)
	if err != nil {
		return tool.Result{Content: err.Error()}
	}
	return tool.Result{Ok: report.Status == "completed", Content: string(data), SummaryKind: report.summaryKind}
}

type executionReport struct {
	Status            string              `json:"status"`
	Summary           string              `json:"summary"`
	Verification      []string            `json:"verification,omitempty"`
	VerificationNotes []string            `json:"verificationNotes,omitempty"`
	Remaining         []string            `json:"remaining,omitempty"`
	Tools             []executionEvidence `json:"tools,omitempty"`
	// Presentation only. Keep the checked receipt and planner control flow unchanged.
	summaryKind string
}

func (report *executionReport) pause(reason string) {
	report.Status, report.Summary = "blocked", reason
	report.summaryKind = ""
	if reason == executionSteered {
		report.summaryKind = tool.SummaryHandoffSteered
	}
}

type executionEvidence struct {
	Name               string `json:"name"`
	CallID             string `json:"callID"`
	OK                 bool   `json:"ok"`
	ExitCode           *int   `json:"exitCode,omitempty"`
	Command            string `json:"command,omitempty"`
	VerificationStatus string `json:"verificationStatus,omitempty"`
	Running            bool   `json:"running,omitempty"`
	Files              []struct {
		Path string `json:"path"`
	} `json:"files,omitempty"`
	CWD         string `json:"cwd,omitempty"`
	projectRoot string // for matching relative patch paths to absolute project reads
	Path        string `json:"path,omitempty"`
	From        string `json:"from,omitempty"`
	To          string `json:"to,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

func toolEvidence(result store.ContentPart) executionEvidence {
	var evidence executionEvidence
	switch result.Name {
	case tool.CodeDiagnostics:
		// A successful diagnostics request may still report errors or stale data.
		var data struct {
			Fresh, Truncated bool
			UnsupportedPaths []string
			Diagnostics      []struct{ Severity string }
		}
		evidence.VerificationStatus = "failed"
		if result.Ok && json.Unmarshal([]byte(result.Content), &data) == nil && data.Fresh && !data.Truncated && len(data.UnsupportedPaths) == 0 {
			evidence.VerificationStatus = "passed"
			for _, diagnostic := range data.Diagnostics {
				if diagnostic.Severity == "error" {
					evidence.VerificationStatus = "failed"
					break
				}
			}
		}
	case tool.CommandRun, tool.CommandSession, tool.FilePatch, tool.CodeRename, tool.FileWrite, tool.FileDelete,
		tool.FileCopy, tool.FileMove, tool.FileSlice:
		// Only keep the small set of fields needed for review, never a full diff or raw logs.
		var data struct {
			executionEvidence
			ProjectRoot string `json:"projectRoot"`
		}
		if json.Unmarshal([]byte(result.Content), &data) == nil {
			evidence = data.executionEvidence
			if evidence.VerificationStatus == "" {
				evidence.CWD = ""
			}
			evidence.projectRoot = data.ProjectRoot
		}
	}
	evidence.Name, evidence.CallID, evidence.OK = result.Name, result.CallID, result.Ok
	return evidence
}

// Keep the evidence in execution order. Initial searches and uncited reads
// stay in the executor's history, not in every subsequent planner request.
func (report executionReport) reviewTools() []executionEvidence {
	cited := make(map[string]bool, len(report.Verification))
	for _, id := range report.Verification {
		cited[id] = true
	}
	var out []executionEvidence
	for _, ev := range report.Tools {
		switch ev.Name {
		case tool.PlanUpdate, tool.FileList, tool.FileSearch, tool.FileStat, tool.FileSlice,
			tool.CodeSymbols, tool.CodeDefinition, tool.CodeReferences:
			if ev.OK && !cited[ev.CallID] {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}

// The executor gets a short acknowledgement. The planner receives the full
// checked receipt as the result of its original handoff call.
func (report *executionReport) submitReview(args json.RawMessage) tool.Result {
	*report = parseExecutionReport(args, report.Tools)
	// Keep both tool results consistent, including when evidence is missing.
	return tool.Result{
		Ok:          report.Status == "completed",
		Content:     string(mustJSON(map[string]string{"status": report.Status})),
		SummaryKind: report.summaryKind,
	}
}

func parseExecutionReport(args json.RawMessage, evidence []executionEvidence) executionReport {
	invalid := func(reason string) executionReport {
		return executionReport{
			Status: "failed", Tools: evidence,
			Summary: "Invalid execution receipt: " + reason + ". Review the recorded tools before repeating any work.",
		}
	}
	// Normalize model output here. Only host records can supply tool results.
	var input struct {
		Status       string   `json:"status"`
		Summary      any      `json:"summary"`
		Verification []any    `json:"verification"`
		Remaining    []string `json:"remaining"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return invalid("expected status, summary, verification IDs and a list of remaining items")
	}
	summary, _ := input.Summary.(string)
	if lines, ok := input.Summary.([]any); ok {
		text := make([]string, len(lines))
		for i, line := range lines {
			s, ok := line.(string)
			if !ok {
				return invalid("summary must contain only text")
			}
			text[i] = s
		}
		summary = strings.Join(text, "\n")
	}
	if strings.TrimSpace(summary) == "" {
		return invalid("missing or empty summary")
	}
	response := executionReport{Status: input.Status, Summary: summary, Remaining: input.Remaining, Tools: evidence}
	for _, ref := range input.Verification {
		if object, ok := ref.(map[string]any); ok {
			ref = object["id"]
		}
		id, ok := ref.(string)
		if !ok || strings.TrimSpace(id) == "" {
			return invalid("each verification entry needs a nonempty ID")
		}
		response.Verification = append(response.Verification, id)
	}
	switch response.Status {
	case "completed", "failed":
	case "blocked":
		response.summaryKind = tool.SummaryHandoffDecision
	default:
		return invalid("expected status completed, blocked or failed")
	}
	return response
}

// Use the same eligibility rule when showing IDs to executors and checking
// their receipts. A successful edit is still not evidence of a later check.
func CanVerifyExecution(name string, ok bool) bool {
	switch name {
	case tool.FileSlice, tool.CommandRun, tool.CommandSession, tool.CodeDiagnostics:
		return ok
	}
	return false
}

// Flag gaps in cited evidence for the planner. Earlier failures remain in tools
// alongside later fixes, even when the executor used a different check.
func (report executionReport) verificationNotes() []string {
	if len(report.Verification) == 0 {
		return []string{"No verification IDs cited."}
	}
	lastEdit := make(map[string]int)
	lastMutation := -1
	byID := make(map[string]int, len(report.Tools))
	for i, ev := range report.Tools {
		byID[ev.CallID] = i
		if !ev.OK {
			continue
		}
		switch ev.Name {
		case tool.FileWrite, tool.FileDelete:
			lastEdit[ev.Path] = i
		case tool.FileMove:
			lastEdit[ev.From], lastEdit[ev.To] = i, i
		case tool.FileCopy:
			lastEdit[ev.To] = i
		case tool.FilePatch, tool.CodeRename:
			for _, file := range ev.Files {
				lastEdit[filepath.Join(ev.projectRoot, file.Path)] = i
			}
		default:
			continue
		}
		lastMutation = i
	}
	var notes []string
	for _, id := range report.Verification {
		i, found := byID[id]
		if !found {
			notes = append(notes, id+": no such call in this execution")
			continue
		}
		ev := report.Tools[i]
		var note string
		switch {
		case !ev.OK:
			note = "tool failed"
		case !CanVerifyExecution(ev.Name, ev.OK):
			note = "not a verification tool"
		case ev.Name == tool.FileSlice:
			// A move or copy can replace an entire directory.
			for path := ev.Path; path != ""; path = filepath.Dir(path) {
				if lastEdit[path] > i {
					note = "path changed after read"
					break
				}
				if filepath.Dir(path) == path {
					break
				}
			}
		case i < lastMutation:
			note = "before the last recorded edit"
		case ev.Running:
			note = "command still running"
		case ev.VerificationStatus != "" && ev.VerificationStatus != "passed":
			note = "check status " + ev.VerificationStatus
		case (ev.Name == tool.CommandRun || ev.Name == tool.CommandSession) && (ev.ExitCode == nil || *ev.ExitCode != 0):
			note = "no successful exit"
		}
		if note != "" {
			notes = append(notes, id+": "+note)
		}
	}
	return notes
}

func (e *Engine) executionUserMessages(ctx context.Context, sid, tid string) ([]*store.Message, error) {
	turn, err := e.store.GetConversationTurn(ctx, sid, tid)
	if err != nil {
		return nil, err
	}
	return e.turnUserMessages(ctx, turn)
}

func (e *Engine) turnUserMessages(ctx context.Context, turn *store.ConversationTurn) ([]*store.Message, error) {
	var users []*store.Message
	if turn.RetryOfTurnID != "" {
		var err error
		users, err = e.executionUserMessages(ctx, turn.SessionID, turn.RetryOfTurnID)
		if err != nil {
			return nil, err
		}
	}
	for _, message := range turn.Messages {
		if message.Role == store.RoleUser {
			users = append(users, message)
		}
	}
	return users, nil
}

func (e *Engine) executePlan(ctx context.Context, o *orchestration, sid, tid, plan string) (report executionReport, err error) {
	var users []*store.Message
	if !o.shared {
		users, err = e.executionUserMessages(ctx, sid, tid)
		if err != nil {
			return report, err
		}
	}
	if reason := o.stopReason(); reason != "" {
		report.pause(reason)
		return report, nil
	}
	m := o.model
	if acp.IsProvider(m.Provider) {
		return e.executeHostedPlan(ctx, o, sid, tid, plan, users[o.userCount:])
	}
	client := o.client
	if !o.shared {
		client, err = e.resolver.Resolve(ctx, m.Provider)
		if err != nil {
			return report, fmt.Errorf("execution provider unavailable: %w", err)
		}
	}
	defs, err := e.toolDefinitions(ctx, sid, store.ModeCode)
	if err != nil {
		return report, err
	}
	defs = executionTools(defs)
	base, err := e.builder.BuildForProviderWithHistory(ctx, sid, m.Provider, m.Model, string(store.ModeCode), defs, users[o.userCount:], m.Config, store.ContextCooling{})
	if err != nil {
		return report, err
	}
	base.System += executionInstruction
	base.Tools, base.Config = defs, m.Config
	history := o.history
	if !o.shared {
		// Only an isolated executor needs a copy of user input and the plan.
		// Commit it with a response so an unsent plan cannot leak into a revision.
		input := "Implementation plan from the planner\n\n" + plan
		history = append(history, executionBlock{kind: executionUser, messages: base.Messages}, executionText(executionPlan, provider.RoleUser, input))
	}
	base.Messages = nil
	threshold := compactTrigger(m.Config, e.autoCompactThresholdPercent(ctx))
	if o.nativeCallIDs == nil {
		o.nativeCallIDs = make(map[string]string)
	}
	var failures repeatedToolFailures
	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if reason := o.stopReason(); reason != "" {
			report.pause(reason)
			return report, nil
		}
		prepared, err := e.prepareExecutionRequest(ctx, sid, tid, o, client, base, history, threshold)
		if err != nil {
			return report, err
		}
		history = prepared.history
		// A new instruction or Stop can arrive while the summary is generated.
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if reason := o.stopReason(); reason != "" {
			report.pause(reason)
			return report, nil
		}
		logger := slog.With("requestKind", "execution", "sessionID", sid, "turnID", tid, "provider", m.Provider, "model", m.Model)
		parts := &turnPartAccumulator{execution: &report, nativeCallIDs: o.nativeCallIDs}
		ch, err := client.Stream(provider.WithRequestLogger(ctx, logger), prepared.request)
		if err != nil {
			return report, err
		}
		finish, status, detail, continuation := e.consumeStream(ctx, sid, tid, m.Provider, m.Model, prepared.estimate, ch, parts, logger)
		if status != store.TurnRunning {
			return report, errors.New(detail)
		}
		if finish == provider.FinishStop || finish == "" {
			return report, errMissingReview
		}
		if finish != provider.FinishToolCalls {
			return report, fmt.Errorf("execution interrupted: %s", finish)
		}
		if err := e.commitTurnParts(tid, parts, true); err != nil {
			return report, err
		}
		calls, offset := parts.PendingToolCalls(), len(parts.parts)
		status, detail, _, _ = e.executePendingTools(ctx, sid, tid, store.ModeCode, defs, parts)
		if status != store.TurnRunning {
			return report, errors.New(detail)
		}
		// Keep the entire tool batch, attachments and native continuation
		// together. No later request should rebuild a compacted exchange.
		var continuations []provider.Continuation
		if continuation != nil {
			continuations = []provider.Continuation{*continuation}
		}
		messages := requestMessagesWithTurnParts(nil, parts.Parts(), continuations, sid, tid, e.attachmentHome, m.Config, false)
		history = append(history, executionBlock{kind: executionBatch, messages: messages})
		o.history, o.userCount = history, len(users)
		if report.Status != "" {
			return report, nil
		}
		if failures.observe(calls, parts.parts[offset:]) {
			return report, errors.New("execution tools failed repeatedly without progress")
		}
	}
}
