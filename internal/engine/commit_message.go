package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/contextbuilder"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

const commitMessageSystemPromptTemplate = `You generate concise, high-quality Git commit messages based on provided git diffs and status.

Requirements:
- Follow the Conventional Commits specification (e.g. feat:, fix:, refactor:, chore:, docs:, style:, test:).
- When applicable, include a scope in parentheses, e.g. feat(widgets): or fix(git):.
- The description must be concise, accurate, and summarize the intent and key impact of the changes.
- Write the commit message and description in %s.
- Do not wrap the message in code blocks, quotes, or markdown backticks.
- Output ONLY the commit message header (and optional brief bullet points if there are multiple substantial changes), nothing else.`

func resolveCommitMessageLanguage(language string) string {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "zh", "zh-cn", "zh_cn", "simplified chinese", "chinese":
		return "Simplified Chinese"
	case "zh-tw", "zh_tw", "zh-hk", "traditional chinese":
		return "Traditional Chinese"
	case "ja", "japanese":
		return "Japanese"
	case "ko", "korean":
		return "Korean"
	case "de", "german":
		return "German"
	case "es", "spanish":
		return "Spanish"
	case "fr", "french":
		return "French"
	case "en", "english":
		return "English"
	default:
		if trimmed := strings.TrimSpace(language); trimmed != "" {
			return trimmed
		}
		return "English"
	}
}

const commitMessageUserTemplate = `<git_diff>
%s
</git_diff>

Return only the commit message.`

const (
	commitMessageTimeout        = 45 * time.Second
	commitMessageMaxDiffBytes   = 64 * 1024
	isolatedTextReasoningEffort = "low"
	isolatedTextMaxOutputTokens = 512
)

func (e *Engine) GenerateCommitMessage(ctx context.Context, providerID, modelID, accountID, diffText, language string) (string, error) {
	if providerID == "" || modelID == "" {
		return "", ErrNoModel
	}
	trimmedDiff := strings.TrimSpace(diffText)
	if len(trimmedDiff) > commitMessageMaxDiffBytes {
		trimmedDiff = trimmedDiff[:commitMessageMaxDiffBytes] + "\n\n[diff truncated]"
	}

	system := fmt.Sprintf(commitMessageSystemPromptTemplate, resolveCommitMessageLanguage(language))
	prompt := fmt.Sprintf(commitMessageUserTemplate, trimmedDiff)
	if acp.IsProvider(providerID) {
		if !IsDesktopRequest(ctx) {
			return "", ErrLocalAgentDesktop
		}
		return e.localCommitMessage(ctx, providerID, modelID, system+"\nUse only the supplied diff. Do not call tools.\n\n"+prompt, accountID)
	}
	profile, err := e.config.GetProviderProfile(ctx, providerID)
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrNoModel
	}
	if err != nil {
		return "", err
	}
	entry, ok := profile.ModelByID(modelID)
	if !ok || entry.Unavailable {
		return "", ErrNoModel
	}
	client, err := e.resolver.Resolve(ctx, providerID)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrProviderConfig, err)
	}
	genCtx, cancel := context.WithTimeout(ctx, commitMessageTimeout)
	defer cancel()

	cfg := isolatedTextConfig(profile.Protocol, modelID, modelConfigFromEntry(entry))
	req := provider.Request{
		Model:  modelID,
		System: system,
		Messages: []provider.Message{
			{Role: provider.RoleUser, Text: prompt},
		},
		Config: cfg,
	}

	estimate, err := contextbuilder.EstimateRequest(req, profile.Protocol)
	if err == nil {
		_ = limitRequestOutput(&req, profile.Protocol, estimate.Total())
	}

	ch, err := client.Stream(genCtx, req)
	if err != nil {
		return "", err
	}

	var buf strings.Builder
	for chunk := range ch {
		if chunk.Err != nil {
			return "", chunk.Err
		}
		if chunk.Part == "" || chunk.Part == provider.PartText {
			buf.WriteString(chunk.Delta)
		}
	}

	return cleanCommitMessage(buf.String()), nil
}

// Reviews and commit drafts never inherit the conversation's reasoning settings.
func isolatedTextConfig(protocol, model string, base provider.ModelConfig) provider.ModelConfig {
	cfg := provider.ModelConfig{
		ContextWindow:   base.ContextWindow,
		ProviderOptions: &provider.ModelProviderOptions{},
	}
	if base.Capabilities != nil {
		cfg.Capabilities = &provider.ModelCapabilities{}
	}
	output := isolatedTextMaxOutputTokens
	switch protocol {
	case "google":
		cfg.ProviderOptions.Google = map[string]any{"thinking": map[string]any{
			"level": isolatedTextReasoningEffort, "include_thoughts": false,
		}}
		// Budget-based Gemini models count the 1,024-token Low budget as output.
		output += 1024
	case "anthropic":
		cfg.ProviderOptions.Anthropic = map[string]any{"output_config": map[string]any{"effort": isolatedTextReasoningEffort}}
	case "openai-compatible", "openai-responses":
		cfg.ProviderOptions.OpenAI = map[string]any{"reasoning_effort": isolatedTextReasoningEffort}
		// Qwen rejects max_completion_tokens <= its 8,192-token Low budget.
		if strings.TrimPrefix(strings.ToLower(model), "qwen/") == "qwen3.6-flash" {
			output += 8192
		}
	}
	if limit, ok := base.MaxOutputTokens(); ok {
		output = min(output, limit)
	}
	cfg.Limits = &provider.ModelLimits{MaxOutputTokens: output}
	return cfg
}

func cleanCommitMessage(raw string) string {
	s := strings.TrimSpace(raw)
	// Remove outer markdown code block if present
	if strings.HasPrefix(s, "```") {
		lines := strings.Split(s, "\n")
		if len(lines) >= 2 && strings.HasPrefix(lines[0], "```") {
			lines = lines[1:]
			if len(lines) > 0 && strings.HasPrefix(lines[len(lines)-1], "```") {
				lines = lines[:len(lines)-1]
			}
			s = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	// Remove a wrapper around the whole draft, preserving quotes in the subject.
	for _, pair := range [][2]string{{"\"", "\""}, {"'", "'"}, {"`", "`"}, {"“", "”"}, {"‘", "’"}} {
		if rest, ok := strings.CutPrefix(s, pair[0]); ok {
			if inner, ok := strings.CutSuffix(rest, pair[1]); ok {
				return strings.TrimSpace(inner)
			}
		}
	}
	return s
}
