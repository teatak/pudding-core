package acp

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSessionCatalogUsesAdvertisedPresets(t *testing.T) {
	// In agy 1.5.21 the expanded presets share ID prefixes with standalone
	// Orchestrator choices. Only the current model has a thought_level selector.
	var session SessionResult
	err := json.Unmarshal([]byte(`{
	  "configOptions": [
	    {"id":"model","type":"select","currentValue":"gemini-4-neon","options":[
	      {"value":"gemini-4-neon","name":"Gemini 4 Neon"},{"value":"claude-opus-5-5","name":"Claude Opus 5.5"},
	      {"value":"gemini-pro-orchestrator","name":"Orchestrator (Carbon)"},{"value":"gemini-pro-orchestrator-neon","name":"Orchestrator (Neon)"},
	      {"value":"gemini-pro-orchestrator-argon","name":"Orchestrator (Argon)"},{"value":"gpt-oss-120b-medium","name":"GPT-OSS 120B (Medium)"}
	    ]},
	    {"id":"thought_level","type":"select","currentValue":"xhigh","options":[{"value":"high","name":"High"},{"value":"xhigh","name":"Extra"}]}
	  ],
	  "models":{"availableModels":[
	    {"modelId":"gemini-4-neon-xhigh","name":"Gemini 4 Neon (XHigh)"},
	    {"modelId":"claude-opus-5-5-high","name":"Claude Opus 5.5 (High)"},{"modelId":"claude-opus-5-5-low","name":"Claude Opus 5.5 (Low)"},
	    {"modelId":"gemini-pro-orchestrator-neon","name":"Orchestrator (Neon)"},{"modelId":"gemini-pro-orchestrator","name":"Orchestrator (Carbon)"},
	    {"modelId":"gemini-pro-orchestrator-argon","name":"Orchestrator (Argon)"},{"modelId":"gpt-oss-120b-medium","name":"GPT-OSS 120B (Medium)"}
	  ]}
	}`), &session)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := SessionCatalog(session, Capabilities{})
	if err != nil || len(catalog.Models) != 6 {
		t.Fatalf("catalog: %+v, %v", catalog, err)
	}
	neon, opus := catalog.Models[0], catalog.Models[1]
	if neon.DefaultReasoning != "xhigh" || !reflect.DeepEqual(neon.ReasoningOptions, []Choice{{"high", "High"}, {"xhigh", "Extra"}}) {
		t.Errorf("current selector: %+v", neon)
	}
	if opus.DefaultReasoning != "" || !reflect.DeepEqual(opus.ReasoningOptions, []Choice{{"low", "Low"}, {"high", "High"}}) {
		t.Errorf("other model's presets: %+v", opus)
	}
	for i, id := range []string{"gemini-pro-orchestrator", "gemini-pro-orchestrator-neon", "gemini-pro-orchestrator-argon", "gpt-oss-120b-medium"} {
		model := catalog.Models[i+2]
		if model.ID != id || model.DefaultReasoning != "" || model.ReasoningOptions == nil || len(model.ReasoningOptions) != 0 {
			t.Errorf("standalone preset %s: %+v", id, model)
		}
	}
}
