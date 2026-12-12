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

const exitPlanTool = "builtin_exit_plan_mode"

const planningInstruction = `

You are the planning model in Handoff Mode. Honor explicit assignments. Choose before exploring.
- Answer questions, reviews and plan-only requests yourself. Handle a small, clear edit and its quick check yourself. If work grows, hand off the remainder.
- For substantial implementation, coordinated changes or multiple edit/check stages, the executor does all edits and tests, even if one patch could cover them.
For a handoff, use reliable context first. If the approach, scope and checks are clear, call builtin_exit_plan_mode now, even when filenames are unknown. Leave listing and reading edit targets to the executor.
If a decision depends on an unknown project rule or behavior, check the relevant contract or call path yourself first. For example, if a directory listing reveals a spec that settles the question, read that spec alone. Follow further evidence only if it could change the decision. Once resolved, call builtin_exit_plan_mode.`

const reviewInstruction = `

Review the receipt against each requirement and the latest guidance. A read is not a test. If a completed receipt covers the request, answer now without re-reading files. Inspect only missing, partial or contradictory evidence. For a blocked or failed receipt, resolve the gap or state what remains unverified.
This phase is read-only by design. Do not search for editing tools. Call builtin_exit_plan_mode again only for a specific missing fix or check, never just to summarize or resubmit old verification IDs. Respect denials, stop for user decisions and never repeat completed work or an unchanged failed plan.`

const handoffInstruction = `
Call builtin_exit_plan_mode alone to hand off. The executor gets this turn's user instructions but no prior chat. Give a concise, self-contained Markdown plan with key findings and their sources, decisions, constraints, prior progress, targets, steps, checks and stop conditions. Give lookup steps for remaining implementation details. Do not copy file contents or logs. A plan grants no permissions. Never bypass a denial. Only report verified results.`

func reviewing(ctx context.Context) bool {
	flow := currentOrchestration(ctx)
	return flow != nil && flow.delegated
}

func leadInstruction(ctx context.Context) string {
	if reviewing(ctx) {
		return reviewInstruction + handoffInstruction
	}
	return planningInstruction + handoffInstruction
}

const executionInstruction = `

You are the execution model. Carry out only the supplied plan within the user's request, using the available tools. Preserve unrelated work and follow project instructions. Show progress with builtin_plan_update when available. Reuse the planner's findings, check actual edit sites and correct small local discrepancies. If evidence invalidates a key decision, the goal must change, permission is denied, or a required check cannot run, stop and explain the blocker. Do not delegate.
Return only one JSON object to the planner. Replace the example values with your results.
{"status":"completed","summary":"Updated search.ts and verified cancellation with tests.","verification":["<verification ID>"],"remaining":[]}
Use "completed" only when verified, "blocked" for a decision, or "failed" for an execution error. Write summary as one string linking requirements, changed paths and check outcomes. In verification list only exact ID strings from tool replies for checks after the final edit or reads after each file's last change. If a command lacks verificationStatus "passed", also supply a post-edit read, diff or other passing check. List gaps, skipped checks and deviations in remaining. Do not include private reasoning.`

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
	return initialMode(s) == store.ModeCode && s.AssistantSessionID == "" && s.ExecutionModel != nil && !s.ExecutionModel.Disabled
}

func (e *Engine) configureExecution(ctx context.Context, s *store.Session, lead *resolvedModel) error {
	m := s.ExecutionModel
	if acp.IsProvider(lead.providerName) {
		if err := e.checkHostedRole(ctx, s, lead.providerName, lead.model); err != nil {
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

func planningTools(ctx context.Context, defs []provider.ToolDef) []provider.ToolDef {
	direct := !reviewing(ctx)
	out := []provider.ToolDef{{
		Name: exitPlanTool, Capability: store.ModeCode,
		Description: "Submit the complete Markdown plan alone before multi-stage edits. Resolve key decisions first. Delegate detailed inspection, edits and checks to the executor.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"plan":{"type":"string","minLength":1}},"required":["plan"],"additionalProperties":false}`),
	}}
	var directTools []provider.ToolDef
	for _, d := range defs {
		if d.PluginID != "" {
			continue
		}
		switch d.Name {
		case tool.FileWrite, tool.FilePatch, tool.FileDelete, tool.FileMove, tool.FileCopy, tool.CodeRename,
			tool.CommandRun, tool.CommandSession, tool.GitStage, tool.GitUnstage, tool.GitCommit:
			if direct {
				directTools = append(directTools, d)
			}
		case tool.FileList, tool.FileRead, tool.FileSearch, tool.FileStat, tool.FileSlice, tool.MediaRead,
			tool.CodeSymbols, tool.CodeDefinition, tool.CodeReferences, tool.CodeDiagnostics,
			tool.GitStatus, tool.GitDiff, tool.GitLog, tool.TimeGetCurrent, tool.WebSearch, tool.WebFetch,
			tool.HistoryGetMessage, tool.HistorySearch, tool.SkillRead, tool.RequestUserInput, tool.SetTurnTopic, tool.SetNextPrompt:
			out = append(out, d)
		}
	}
	return append(out, directTools...)
}

func executionTools(defs []provider.ToolDef) []provider.ToolDef {
	var out []provider.ToolDef
	for _, d := range defs {
		if d.PluginID != "" || tool.IsPluginAPITool(d.Name) || tool.IsRequestCapability(d.Name) ||
			tool.IsSubtaskTool(d.Name) || tool.IsSessionTool(d.Name) || tool.IsAssistantTool(d.Name) ||
			tool.IsAssistantTaskTool(d.Name) || tool.IsScheduledTaskTool(d.Name) || tool.IsStudioTool(d.Name) {
			continue
		}
		switch d.Name {
		case exitPlanTool, tool.PluginLoad, tool.PluginUnload, tool.PluginSave, tool.HistoryGetMessage, tool.HistorySearch,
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
	executor      hostedRuntime
	active        *activeTurn
	model         *executionSnapshot
	history       executionHistory
	inputFactor   float64
	userCount     int
	nativeCallIDs map[string]string // transcript ID to executor API ID
	plans         map[string]bool
	delegated     bool
	denied        bool
}

func (o *orchestration) stopReason() string {
	if o.denied {
		return "The user declined approval. Stop and report the blocked operation. Do not retry via other tools."
	}
	o.active.mu.Lock()
	defer o.active.mu.Unlock()
	if len(o.active.pendingSteers) > 0 {
		return "Execution paused for updated user guidance."
	}
	return ""
}

func (o *orchestration) acceptPlan(call tool.Call) (string, error) {
	var args map[string]string
	if json.Unmarshal(call.Args, &args) != nil || len(args) != 1 || strings.TrimSpace(args["plan"]) == "" {
		return "", errors.New("call builtin_exit_plan_mode alone with a complete, nonempty Markdown plan")
	}
	if reason := o.stopReason(); reason != "" {
		return "", errors.New(reason)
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
	// After the first handoff, only the executor can make changes in this turn.
	o.delegated = true
	// Local prompts seal steering when they end. API loops accept guidance
	// between tool calls, including immediately after a hosted executor.
	o.active.mu.Lock()
	accepting := o.active.acceptingSteers
	o.active.checkLocalSteer = nil
	o.active.acceptingSteers = ctx.Err() == nil
	o.active.mu.Unlock()
	report, err := e.executePlan(context.WithValue(ctx, executionKey{}, o), o, call.SessionID, call.TurnID, plan)
	o.active.mu.Lock()
	o.active.acceptingSteers = accepting && ctx.Err() == nil
	o.active.mu.Unlock()
	return executionResult(ctx, report, err)
}

func executionResult(ctx context.Context, report executionReport, err error) tool.Result {
	if err != nil {
		report.Status = "failed"
		if ctx.Err() != nil {
			report.Status = "cancelled"
		}
		report.Summary = err.Error()
	}
	// Validate against the full transcript before projecting the review receipt.
	if report.Status == "completed" {
		report.Tools = report.reviewTools()
	}
	data, err := json.Marshal(report)
	if err != nil {
		return tool.Result{Content: err.Error()}
	}
	return tool.Result{Ok: report.Status == "completed", Content: string(data)}
}

type executionReport struct {
	Status       string              `json:"status"`
	Summary      string              `json:"summary"`
	Verification []string            `json:"verification,omitempty"`
	Remaining    json.RawMessage     `json:"remaining,omitempty"`
	Tools        []executionEvidence `json:"tools,omitempty"`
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
		tool.FileCopy, tool.FileMove, tool.FileRead, tool.FileSlice:
		// Only keep the small set of fields needed for review, never a full diff or raw logs.
		var data struct {
			executionEvidence
			ProjectRoot string `json:"projectRoot"`
		}
		if json.Unmarshal([]byte(result.Content), &data) == nil {
			evidence = data.executionEvidence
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
		case tool.PlanUpdate, tool.FileList, tool.FileSearch, tool.FileStat, tool.FileRead, tool.FileSlice,
			tool.CodeSymbols, tool.CodeDefinition, tool.CodeReferences:
			if ev.OK && !cited[ev.CallID] {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}

func parseExecutionReport(raw string, evidence []executionEvidence) executionReport {
	payload := strings.TrimSpace(raw)
	// Some models introduce the final JSON block with a progress sentence.
	// Only accept a single terminal block and still verify every cited call.
	if intro, block, ok := strings.Cut(payload, "```json"); ok && (intro == "" || strings.HasSuffix(intro, "\n")) &&
		!strings.Contains(intro, "```") && strings.HasSuffix(block, "```") {
		payload = strings.TrimSuffix(block, "```")
	}
	invalid := func(reason string) executionReport {
		return executionReport{
			Status: "failed", Tools: evidence,
			Summary: "Invalid execution receipt: " + reason + ". Review the recorded tools before repeating any work.",
		}
	}
	// Normalize model output here. Only host records can supply tool results.
	var input struct {
		Status       string          `json:"status"`
		Summary      any             `json:"summary"`
		Verification []any           `json:"verification"`
		Remaining    json.RawMessage `json:"remaining"`
	}
	if err := json.Unmarshal([]byte(payload), &input); err != nil {
		return invalid("expected a JSON object with status, summary and a verification list")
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
	case "completed":
		if !response.verified() {
			response.Status = "blocked"
			response.Summary = "Verification needs successful checks or post-edit reads. Executor reported: " + response.Summary
		}
	case "blocked", "failed":
	default:
		return invalid("expected status completed, blocked or failed")
	}
	return response
}

// Use the same eligibility rule when showing IDs to executors and checking
// their receipts. A successful edit is still not evidence of a later check.
func CanVerifyExecution(name string, ok bool) bool {
	switch name {
	case tool.FileRead, tool.FileSlice, tool.CommandRun, tool.CommandSession, tool.CodeDiagnostics, tool.GitDiff:
		return ok
	}
	return false
}

func (report executionReport) verified() bool {
	if len(report.Verification) == 0 {
		return false
	}
	// File reads cover individual paths. Commands, diffs and diagnostics
	// may cover the whole project and must follow the last edit.
	lastEdit := make(map[string]int)
	lastMutation := -1
	for i, ev := range report.Tools {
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
	// A cited call must be valid. At least one must also verify the final state.
	valid := make(map[string]bool)
	pendingChecks := make(map[string]bool)
	for i, ev := range report.Tools {
		ok := CanVerifyExecution(ev.Name, ev.OK)
		final := i > lastMutation
		switch ev.Name {
		case tool.FileRead, tool.FileSlice:
			// A move or copy can also replace an entire directory.
			for path := ev.Path; path != ""; path = filepath.Dir(path) {
				if lastEdit[path] > i {
					ok = false
					break
				}
				if filepath.Dir(path) == path {
					break
				}
			}
		case tool.CodeDiagnostics:
			ok = ok && final && ev.VerificationStatus == "passed"
		case tool.GitDiff:
			ok = ok && final
		case tool.CommandRun, tool.CommandSession:
			ok = ok && !ev.Running && ev.ExitCode != nil && *ev.ExitCode == 0
			if ev.VerificationStatus != "" {
				ok = ok && ev.VerificationStatus == "passed"
				if ok {
					delete(pendingChecks, ev.Command)
				} else {
					pendingChecks[ev.Command] = true
				}
			}
			ok = ok && final
			// A zero exit code alone (e.g. date) cannot establish verification.
			final = ev.VerificationStatus == "passed"
		}
		if ok {
			valid[ev.CallID] = final
		}
	}
	finalCheck := false
	for _, id := range report.Verification {
		final, ok := valid[id]
		if !ok {
			return false
		}
		finalCheck = finalCheck || final
	}
	return finalCheck && len(pendingChecks) == 0
}

func (e *Engine) executionUserMessages(ctx context.Context, sid, tid string) ([]*store.Message, error) {
	turn, err := e.store.GetConversationTurn(ctx, sid, tid)
	if err != nil {
		return nil, err
	}
	var users []*store.Message
	if turn.RetryOfTurnID != "" {
		users, err = e.executionUserMessages(ctx, sid, turn.RetryOfTurnID)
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
	users, err := e.executionUserMessages(ctx, sid, tid)
	if err != nil {
		return report, err
	}
	if reason := o.stopReason(); reason != "" {
		return executionReport{Status: "blocked", Summary: reason}, nil
	}
	m := o.model
	if acp.IsProvider(m.Provider) {
		return e.executeHostedPlan(ctx, o, sid, tid, plan, users[o.userCount:])
	}
	client, err := e.resolver.Resolve(ctx, m.Provider)
	if err != nil {
		return report, fmt.Errorf("execution provider unavailable: %w", err)
	}
	defs, err := e.toolDefinitions(ctx, sid, store.ModeCode)
	if err != nil {
		return report, err
	}
	defs = executionTools(defs)
	// Only the user's messages for this turn and the plan cross the boundary.
	base, err := e.builder.BuildForProviderWithHistory(ctx, sid, m.Provider, m.Model, string(store.ModeCode), defs, users[o.userCount:], m.Config, store.ContextCooling{})
	if err != nil {
		return report, err
	}
	base.System += executionInstruction
	base.Tools, base.Config = defs, m.Config
	input := "Implementation plan from the planner\n\n" + plan
	// Commit inputs only with a response. An unsent oversized plan must
	// never be part of a subsequent revision.
	history := append(o.history, executionBlock{kind: executionUser, messages: base.Messages}, executionText(executionPlan, provider.RoleUser, input))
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
			report.Status, report.Summary = "blocked", reason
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
			report.Status, report.Summary = "blocked", reason
			return report, nil
		}
		logger := slog.With("requestKind", "execution", "sessionID", sid, "turnID", tid, "provider", m.Provider, "model", m.Model)
		parts := &turnPartAccumulator{execution: true, nativeCallIDs: o.nativeCallIDs}
		ch, err := client.Stream(provider.WithRequestLogger(ctx, logger), prepared.request)
		if err != nil {
			return report, err
		}
		finish, status, detail, continuation := e.consumeStream(ctx, sid, tid, m.Provider, m.Model, prepared.estimate, ch, parts, logger)
		if status != store.TurnRunning {
			return report, errors.New(detail)
		}
		if finish == provider.FinishStop || finish == "" {
			raw := strings.TrimSpace(parts.receipt.String())
			if raw == "" {
				return report, errors.New("executor returned no verification report")
			}
			response := parseExecutionReport(raw, report.Tools)
			o.history = append(history, executionText(executionReceipt, provider.RoleAssistant, raw))
			o.userCount = len(users)
			return response, nil
		}
		if finish != provider.FinishToolCalls {
			return report, fmt.Errorf("execution interrupted: %s", finish)
		}
		if err := e.commitTurnParts(tid, parts, true); err != nil {
			return report, err
		}
		calls, offset := parts.PendingToolCalls(), len(parts.parts)
		status, detail, _, _ = e.executePendingTools(ctx, sid, tid, store.ModeCode, defs, parts)
		for _, result := range parts.parts[offset:] {
			if result.Type != store.ContentPartToolResult {
				continue
			}
			report.Tools = append(report.Tools, toolEvidence(result))
		}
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
		if failures.observe(calls, parts.parts[offset:]) {
			return report, errors.New("execution tools failed repeatedly without progress")
		}
	}
}
