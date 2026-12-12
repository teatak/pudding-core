package acp

import (
	"errors"
	"slices"
	"strings"
)

type Choice struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

type CatalogModel struct {
	CanPlan          bool     `json:"canPlan,omitempty"`
	CanExecute       bool     `json:"canExecute,omitempty"`
	ID               string   `json:"id"`
	DisplayName      string   `json:"displayName"`
	ReasoningOptions []Choice `json:"reasoningOptions"`
	DefaultReasoning string   `json:"defaultReasoning"`
}

type Catalog struct {
	Status          string         `json:"status"`
	Models          []CatalogModel `json:"models"`
	Image           bool           `json:"image"`
	Audio           bool           `json:"audio"`
	EmbeddedContext bool           `json:"embeddedContext"`
}

// SessionCatalog reads the model selector and its expanded presets from one
// session/new or session/load reply. It never changes the selected model.
func SessionCatalog(session SessionResult, capabilities Capabilities) (Catalog, error) {
	out := Catalog{
		Models: []CatalogModel{}, Image: capabilities.Prompt.Image,
		Audio: capabilities.Prompt.Audio, EmbeddedContext: capabilities.Prompt.EmbeddedContext,
	}
	var selector, thoughtLevel ConfigOption
	for _, opt := range session.ConfigOptions {
		if opt.Type == "select" {
			switch opt.ID {
			case "model":
				selector = opt
			case "thought_level":
				thoughtLevel = opt
			}
		}
	}
	if len(selector.Options) == 0 {
		return out, errors.New("Antigravity returned no selectable models")
	}
	modelIDs := make(map[string]bool, len(selector.Options))
	for _, m := range selector.Options {
		if m.Value == "" {
			return out, errors.New("ACP model option has an empty value")
		}
		modelIDs[m.Value] = true
	}
	for _, m := range selector.Options {
		entry := CatalogModel{ID: m.Value, DisplayName: m.Name, ReasoningOptions: []Choice{}}
		if m.Value == selector.CurrentValue {
			entry.ReasoningOptions = append(entry.ReasoningOptions, thoughtLevel.Options...)
			entry.DefaultReasoning = thoughtLevel.CurrentValue
		} else {
			for _, preset := range session.Models.AvailableModels {
				// An exact selector ID identifies a standalone model. In particular
				// Orchestrator (Neon) and (Argon) are siblings of (Carbon).
				if modelIDs[preset.ID] {
					continue
				}
				effort, hasID := strings.CutPrefix(preset.ID, m.Value+"-")
				label, hasName := strings.CutPrefix(preset.Name, m.Name+" (")
				label, closed := strings.CutSuffix(label, ")")
				if hasID && hasName && closed && effort != "" && label != "" {
					entry.ReasoningOptions = append(entry.ReasoningOptions, Choice{Value: effort, Name: label})
				}
			}
			// The expanded presets are listed in catalog order rather than by intensity.
			slices.SortStableFunc(entry.ReasoningOptions, func(a, b Choice) int {
				return effortRank(a.Value) - effortRank(b.Value)
			})
		}
		out.Models = append(out.Models, entry)
	}
	out.Status = "ready"
	return out, nil
}

func effortRank(value string) int {
	order := [...]string{"low", "medium", "high", "xhigh", "max"}
	if i := slices.Index(order[:], value); i >= 0 {
		return i
	}
	return len(order)
}
