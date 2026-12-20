package live

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/teatak/pudding-core/internal/provider/google"
	"github.com/teatak/pudding-core/internal/provider/openai"
	"github.com/teatak/pudding-core/internal/store"
)

// Accept version upgrades in the two conversational families. A "live"
// substring alone also matches transcription, translation and Duplex
// (Live Interactions only), which cannot use these transports.
const version = `[0-9]+(\.[0-9]+)*`
const suffix = `(-preview|-latest)?(-[0-9]{4}-[0-9]{2}-[0-9]{2})?$`

var (
	googleModel = regexp.MustCompile(`^gemini-(live-` + version + `|` + version + `(-flash|-pro)?-live)(-extended-thinking)?` + suffix)
	openAIModel = regexp.MustCompile(`^gpt-live-` + version + suffix)
)

func IsOpenAI(model string) bool { return openAIModel.MatchString(model) }

func Supported(model string) bool { return googleModel.MatchString(model) || IsOpenAI(model) }

// Match even on redial without a network lookup. Only the profile decides
// which of the two fixed official endpoints may receive its credential.
func Matches(p *store.ProviderProfile, model string) bool {
	switch Provider(p) {
	case "google":
		return googleModel.MatchString(model)
	case "openai":
		return IsOpenAI(model)
	}
	return false
}

func SupportsVideo(model string) bool {
	return model != "gpt-live-1" && model != "gpt-live-1.1"
}

func thinkingLevels(model string) []string {
	switch {
	case IsOpenAI(model):
		return []string{"none", "low", "medium", "high", "xhigh"}
	case model == "gemini-3.8-live":
		return []string{} // interleaved reasoning, no thinkingLevel parameter
	case strings.Contains(model, "-extended-thinking"):
		return []string{"low", "medium", "high"}
	default:
		return []string{"minimal", "low", "medium", "high"}
	}
}

func legacyVoices(model string) []string {
	if model != "gemini-3.1-flash-live-preview" {
		return nil
	}
	return strings.Fields("Achernar Achird Algenib Algieba Alnilam Aoede Autonoe Callirrhoe Charon Despina Enceladus Erinome Fenrir Gacrux Iapetus Kore Laomedeia Leda Orus Puck Pulcherrima Rasalgethi Sadachbia Sadaltager Schedar Sulafat Umbriel Vindemiatrix Zephyr Zubenelgenubi")
}

type Model struct {
	ID             string   `json:"id"`
	ThinkingLevels []string `json:"thinkingLevels"`
	Voices         []string `json:"voices,omitempty"`
	Video          bool     `json:"video"`
}

// ListModels only reads the provider's catalog. No Live sessions, ordinary
// model syncs or changes to the configured models are involved.
func ListModels(ctx context.Context, p *store.ProviderProfile) ([]Model, error) {
	return listModels(ctx, p, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
}

func listModels(ctx context.Context, p *store.ProviderProfile, client *http.Client) ([]Model, error) {
	var models []Model
	seen := map[string]bool{}
	add := func(id string) {
		if seen[id] || !Matches(p, id) {
			return
		}
		seen[id] = true
		models = append(models, Model{ID: id, ThinkingLevels: thinkingLevels(id), Voices: legacyVoices(id), Video: SupportsVideo(id)})
	}
	switch Provider(p) {
	case "google":
		cfg := google.Config{APIKey: p.APIKey, HTTPClient: client}
		token := ""
		for {
			page, err := google.FetchModelPage(ctx, cfg, token)
			if err != nil {
				return nil, err
			}
			for _, m := range page.Models {
				// Gemini Live 1 omits supportedGenerationMethods altogether.
				if len(m.Methods) == 0 || slices.Contains(m.Methods, "bidiGenerateContent") {
					add(strings.TrimPrefix(m.Name, "models/"))
				}
			}
			if page.NextPageToken == "" {
				break
			}
			token = page.NextPageToken
		}
	case "openai":
		candidates, err := openai.ListModels(ctx, openai.Config{BaseURL: "https://api.openai.com/v1", APIKey: p.APIKey, HTTPClient: client})
		if err != nil {
			return nil, err
		}
		for _, m := range candidates {
			add(m.ID)
		}
	default:
		return nil, ErrCredentials
	}
	return models, nil
}
