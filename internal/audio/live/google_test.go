package live

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
)

func TestLiveOnlyUsesDirectGoogleProfilesAndExplicitContext(t *testing.T) {
	p := &store.ProviderProfile{Protocol: "google", APIKey: "test-api-secret"}
	if !Eligible(p) {
		t.Fatal("official API unavailable")
	}
	p.BaseURL = "https://proxy.example.com"
	if Eligible(p) {
		t.Fatal("a proxy credential must not go to Google")
	}
	p.BaseURL = ""
	p.APIKey = ""
	if Eligible(p) || Supported("gemini-chat") || ValidVoice("voice_custom") || !ValidVoice("") {
		t.Fatal("accepted missing credentials or non-live model")
	}
	seen := map[string]bool{}
	for _, group := range Voices() {
		for _, voice := range group.Names {
			if seen[voice] || !ValidVoice(voice) {
				t.Fatalf("invalid voice %q", voice)
			}
			seen[voice] = true
		}
	}
	if len(seen) != 70 || len(Voices()) != 10 {
		t.Fatal("incomplete featured voice list")
	}
	client := New("test-api-secret", "gemini-4-live", "")
	defaults, err := json.Marshal(client.setup("", "", ""))
	if err != nil || !strings.Contains(string(defaults), "小布") || !strings.Contains(string(defaults), "Puddy") {
		t.Fatal("a new assistant should know its default names")
	}
	custom, err := json.Marshal(client.setup("Momo", "", ""))
	if err != nil || !strings.Contains(string(custom), "Momo") || strings.Contains(string(custom), "Puddy") {
		t.Fatal("a custom name should replace the defaults")
	}
	for _, model := range []string{"gemini-4-live", "gemini-live-1"} {
		c := New("test-api-secret", model, "Bodi")
		for _, history := range []string{"", "remember the weather"} {
			raw, err := json.Marshal(c.setup("Puddy", history, ""))
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, `"voiceName":"Bodi"`) || !Supported(model) || !strings.Contains(text, "models/"+model) || strings.Contains(text, "test-api-secret") || strings.Contains(text, "remember the weather") != (history != "") {
				t.Fatalf("bad setup for %s", model)
			}
		}
	}
}
