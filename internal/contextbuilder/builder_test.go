package contextbuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

type testPluginLister struct {
	definitions []*plugin.Definition
}

func (l *testPluginLister) ListDefinitions(context.Context) ([]*plugin.Definition, error) {
	return l.definitions, nil
}

func TestBuildUsesCoreAndUserPrompt(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t1", UserMessageID: "m1",
		ClientMessageID: "c1", UserText: "hi",
	}); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "pudding.md"), []byte("请尽量简短。"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := New(ms, prompt.NewLoader(home))

	req, err := b.Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.System, "You are Pudding") || !strings.Contains(req.System, "请尽量简短。") {
		t.Fatalf("unexpected system prompt: %q", req.System)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "hi") || !strings.Contains(req.Messages[0].Text, "<message-meta>") {
		t.Fatalf("unexpected messages: %+v", req.Messages)
	}
}

func TestBuildMarksSessionLoadedPluginsInPrompt(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:              "s1",
		Provider:        "mock",
		Model:           "mock",
		LoadedPluginIDs: []string{"github"},
	}); err != nil {
		t.Fatal(err)
	}
	plugins := &testPluginLister{definitions: []*plugin.Definition{{
		ID:             "github",
		Name:           "GitHub",
		Enabled:        true,
		RequiredMode:   "work",
		DefaultSkillID: "github-issues",
		Skills:         []plugin.SkillRef{{ID: "github-issues"}},
	}}}
	b := New(ms, prompt.NewLoaderWithPlugins(t.TempDir(), plugins, nil))

	req, err := b.Build(ctx, "s1", "m", string(store.ModeWork))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.System, "Status: loaded for this session") {
		t.Fatalf("system prompt missing session App load state: %q", req.System)
	}

	loaded := []string{}
	if _, err := ms.UpdateSession(ctx, "s1", store.SessionUpdate{LoadedPluginIDs: &loaded}); err != nil {
		t.Fatal(err)
	}
	req, err = b.Build(ctx, "s1", "m", string(store.ModeWork))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(req.System, "Status: loaded for this session") {
		t.Fatalf("system prompt retained stale App load state: %q", req.System)
	}
}

func TestBuildInjectsRootProjectInstructionsForCodeMode(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("follow root guidance\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "AGENTS.md"), []byte("nested guidance\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateProject(ctx, &store.Project{ID: "p1", Name: "Project", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock", ProjectID: "p1"}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeCode))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.System, "## Project Instructions") || !strings.Contains(req.System, "follow root guidance") {
		t.Fatalf("system prompt missing root project instructions:\n%s", req.System)
	}
	if !strings.Contains(req.System, "## Project Directories") || !strings.Contains(req.System, root) {
		t.Fatalf("system prompt missing project directory:\n%s", req.System)
	}
	if strings.Contains(req.System, "nested guidance") {
		t.Fatalf("system prompt should not guess nested instruction scope:\n%s", req.System)
	}

	req, err = New(ms, nil).Build(ctx, "s1", "m", string(store.ModeWork))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(req.System, "follow root guidance") || strings.Contains(req.System, "## Project Directories") {
		t.Fatalf("work prompt unexpectedly contains Code project context:\n%s", req.System)
	}
}

func TestBuildIncludesSessionDirectoryInstructionsWithoutProject(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	root := t.TempDir()
	const guidance = "session-root instruction fixture"
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(guidance), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	dirs := []string{root}
	if _, err := ms.UpdateSession(ctx, "s1", store.SessionUpdate{DirectoryGrants: &dirs}); err != nil {
		t.Fatal(err)
	}
	builder := New(ms, nil)
	for _, mode := range []store.AgentMode{store.ModeCode, store.ModeWork, store.ModeChat} {
		req, err := builder.Build(ctx, "s1", "m", string(mode))
		if err != nil {
			t.Fatal(err)
		}
		want := mode == store.ModeCode
		if strings.Contains(req.System, guidance) != want {
			t.Fatalf("mode %s: session instructions included=%v, want %v", mode, strings.Contains(req.System, guidance), want)
		}
	}
	dirs = nil
	if _, err := ms.UpdateSession(ctx, "s1", store.SessionUpdate{DirectoryGrants: &dirs}); err != nil {
		t.Fatal(err)
	}
	req, err := builder.Build(ctx, "s1", "m", string(store.ModeCode))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(req.System, guidance) {
		t.Fatal("revoked session instructions survived a context rebuild")
	}
}

func TestBuildInjectsEveryProjectDirectoryWithoutInstructionFiles(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	if err := ms.CreateProject(ctx, &store.Project{ID: "p1", Name: "Multi-root", RootDirs: []string{firstRoot, secondRoot}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock", ProjectID: "p1"}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeCode))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.System, "## Project Directories") || !strings.Contains(req.System, strconv.Quote(firstRoot)) || !strings.Contains(req.System, strconv.Quote(secondRoot)) {
		t.Fatalf("system prompt missing multi-root Project directories:\n%s", req.System)
	}
	if strings.Contains(req.System, "## Project Instructions") {
		t.Fatalf("system prompt unexpectedly contains absent project instructions:\n%s", req.System)
	}
}

func TestBuildIncludesAttachmentSummary(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserParts: []store.ContentPart{store.AttachmentPart(store.Attachment{
			ID:            "att_1",
			Name:          "report.pdf",
			AttachmentKey: "sessions/s1/blobs/report.pdf",
			MIME:          "application/pdf",
			Size:          42,
		})},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "report.pdf") || !strings.Contains(req.Messages[0].Text, "application/pdf") {
		t.Fatalf("attachment summary missing from provider context: %+v", req.Messages)
	}
}

func TestBuildIncludesLocalFoldersTag(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "scan this",
		UserParts: []store.ContentPart{
			store.LocalFolderPart(store.LocalFolder{
				ID:     "folder_1",
				Name:   "files",
				Path:   "/Users/me/files",
				Origin: "local_path",
			}),
			{Type: store.ContentPartText, Text: "scan this"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "<pudding-local-folders version=\"1\">") || !strings.Contains(req.Messages[0].Text, `"/Users/me/files"`) {
		t.Fatalf("local folder tag missing from provider context: %+v", req.Messages)
	}
	if strings.Index(req.Messages[0].Text, "<pudding-local-folders version=\"1\">") > strings.Index(req.Messages[0].Text, "scan this") {
		t.Fatalf("local folder tag should stay before user text: %q", req.Messages[0].Text)
	}
}

func TestBuildIncludesProjectReferencesTag(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "tutorials", "README.md")
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "check this",
		UserParts: []store.ContentPart{
			store.ProjectReferencePart(store.ProjectReference{
				ID:          "ref_1",
				Name:        "README.md",
				Path:        "tutorials/README.md",
				SourcePath:  sourcePath,
				RootID:      "root_1",
				Kind:        "file",
				StartLine:   3,
				StartColumn: 2,
				EndLine:     5,
				EndColumn:   8,
			}),
			{Type: store.ContentPartText, Text: "check this"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "<pudding-project-references version=\"1\">") || !strings.Contains(req.Messages[0].Text, `"rootID":"root_1"`) || !strings.Contains(req.Messages[0].Text, `"path":"tutorials/README.md"`) || !strings.Contains(req.Messages[0].Text, `"sourcePath":`+strconv.Quote(sourcePath)) || !strings.Contains(req.Messages[0].Text, `"startLine":3`) || !strings.Contains(req.Messages[0].Text, `"endLine":5`) {
		t.Fatalf("project reference tag missing from provider context: %+v", req.Messages)
	}
	if strings.Index(req.Messages[0].Text, "<pudding-project-references version=\"1\">") > strings.Index(req.Messages[0].Text, "check this") {
		t.Fatalf("project reference tag should stay before user text: %q", req.Messages[0].Text)
	}
}

func TestBuildIncludesNeutralUIContext(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "分析一下",
		UserParts: []store.ContentPart{
			{Type: store.ContentPartText, Text: "分析一下"},
			{
				Type:          store.ContentPartUIContext,
				Surface:       "browser",
				Resource:      "browser_tab",
				CallID:        "tab_1",
				Name:          "Example",
				URL:           "https://example.com/",
				SelectionText: "selected browser text",
				ResourceKind:  "webview",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, `<ui-context>{"surface":"browser","resource":"browser_tab","id":"tab_1","name":"Example","url":"https://example.com/","selectionText":"selected browser text","kind":"webview"}</ui-context>`) {
		t.Fatalf("ui context missing from provider input: %+v", req.Messages)
	}
	if strings.Contains(req.Messages[0].Text, "unrelated") || strings.Contains(req.Messages[0].Text, "目标") {
		t.Fatalf("ui context should stay neutral: %q", req.Messages[0].Text)
	}
}

func TestBuildIncludesAttachmentKeyWhenAvailable(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "demo.wav", "audio/wav", bytes.NewReader([]byte("wav bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Audio: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "attachmentKey: "+stored.AttachmentKey) || !strings.Contains(req.Messages[0].Text, "displayURL (UI only): "+stored.URL) {
		t.Fatalf("attachment key metadata missing from fallback: %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[0].Text, "File tool path: attachments/"+stored.AttachmentKey) {
		t.Fatalf("missing original file reference: %q", req.Messages[0].Text)
	}
	if strings.Contains(req.Messages[0].Text, "Local path for tools:") || strings.Contains(req.Messages[0].Text, home) {
		t.Fatalf("fallback should not expose managed absolute paths: %q", req.Messages[0].Text)
	}
}

func TestBuildIncludesTempAttachmentToolScope(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader(attachment.DraftSessionID, "pasted-text.txt", "text/plain", bytes.NewReader([]byte("long text")))
	if err != nil {
		t.Fatal(err)
	}
	stored.Origin = attachment.OriginTemp
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "File tool scope: temp") || !strings.Contains(req.Messages[0].Text, "File tool path: attachments/") {
		t.Fatalf("temp attachment tool scope missing from fallback: %+v", req.Messages)
	}
	if strings.Contains(req.Messages[0].Text, "Local path for tools:") {
		t.Fatalf("temp attachment should not expose managed absolute paths: %q", req.Messages[0].Text)
	}
}

func TestBuildInlinesImageAttachmentWhenSupported(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "image.png", "image/png", bytes.NewReader([]byte("png bytes")))
	if err != nil {
		t.Fatal(err)
	}
	stored = attachment.WithSourcePath(stored, "/Users/me/Desktop/image.png")
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "看图",
		UserParts: []store.ContentPart{
			store.AttachmentPart(stored),
			{Type: store.ContentPartText, Text: "看图"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Image: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 3 || req.Messages[0].Parts[0].Type != provider.PartText || req.Messages[0].Parts[1].Type != provider.PartImage || req.Messages[0].Parts[2].Type != provider.PartText {
		t.Fatalf("image attachment was not inlined: %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[0].Parts[0].Text, "Source path: /Users/me/Desktop/image.png") || !strings.Contains(req.Messages[0].Parts[0].Text, "Image content: provided as an image part.") {
		t.Fatalf("image manifest missing: %+v", req.Messages[0].Parts[0])
	}
	if string(req.Messages[0].Parts[1].Data) != "png bytes" {
		t.Fatalf("unexpected image bytes: %q", string(req.Messages[0].Parts[1].Data))
	}
}

func TestImageProviderPartUsesBoundedDerivative(t *testing.T) {
	home := t.TempDir()
	img := image.NewNRGBA(image.Rect(0, 0, 2400, 120))
	for x := 0; x < 2400; x++ {
		for y := 0; y < 120; y++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x % 251), G: uint8(y % 241), B: 80, A: 0xff})
		}
	}
	var source bytes.Buffer
	if err := png.Encode(&source, img); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "wide.png", "image/png", bytes.NewReader(source.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	part, ok := (&Builder{attachmentHome: home}).imageProviderPart("s1", store.AttachmentPart(stored), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Image: true},
	})
	if !ok {
		t.Fatal("expected provider image part")
	}
	if part.MIME != "image/png" || part.Width != attachment.ModelImageMaxDimension || part.Height != 102 {
		t.Fatalf("unexpected provider derivative: type=%s mime=%s size=%dx%d", part.Type, part.MIME, part.Width, part.Height)
	}
	if bytes.Equal(part.Data, source.Bytes()) {
		t.Fatal("provider received original oversized image")
	}
}

func TestBuildFallsBackWhenImageCapabilityUnknown(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "image.png", "image/png", bytes.NewReader([]byte("png bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Type != provider.PartText {
		t.Fatalf("unknown image capability should fallback to text summary: %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[0].Text, "Image content: not provided") {
		t.Fatalf("image fallback should warn that visual contents are unavailable: %+v", req.Messages)
	}
}

func TestBuildFallsBackWhenImageUnsupported(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "image.png", "image/png", bytes.NewReader([]byte("png bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Image: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Type != provider.PartText {
		t.Fatalf("unsupported image should fallback to text summary: %+v", req.Messages)
	}
}

func TestBuildAddsComputerUseScreenshotGuidanceOnlyWithoutImageSupport(t *testing.T) {
	for _, tc := range []struct {
		name  string
		image bool
		want  bool
	}{
		{name: "unsupported", image: false, want: true},
		{name: "supported", image: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := storetest.New(t)
			ctx := context.Background()
			if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
				t.Fatal(err)
			}
			req, err := New(ms, nil).BuildForProviderWithTools(
				ctx,
				"s1",
				"mock",
				"mock",
				string(store.ModeWork),
				[]provider.ToolDef{{Name: tool.ComputerObserve}},
				provider.ModelConfig{Capabilities: &provider.ModelCapabilities{Image: tc.image}},
			)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(req.System, noImageComputerUseGuidance); got != tc.want {
				t.Fatalf("screenshot guidance present = %v, want %v: %q", got, tc.want, req.System)
			}
		})
	}
}

func TestBuildReplaysToolImageAttachmentAsUserMessage(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "image.png", "image/png", bytes.NewReader([]byte("png bytes")))
	if err != nil {
		t.Fatal(err)
	}
	stored.Origin = attachment.OriginTool
	begin, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "读图",
		Mode:            store.ModeCode,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.AppendTurnOutput(ctx, store.AppendTurnOutputInput{
		TurnID: begin.Turn.ID,
		Parts: []store.ContentPart{
			{Type: store.ContentPartToolResult, CallID: "call_image", Name: tool.FileSlice, Ok: true, Content: `{"ok":true}`},
			store.AttachmentPart(stored),
		},
	}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeCode), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Image: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("tool image should be split into assistant tool result + user image: %+v", req.Messages)
	}
	if req.Messages[2].Role != provider.RoleUser || len(req.Messages[2].Parts) != 2 || req.Messages[2].Parts[0].Type != provider.PartText || req.Messages[2].Parts[1].Type != provider.PartImage {
		t.Fatalf("tool image should replay as user image: %+v", req.Messages)
	}
}

func TestBuildReplaysProviderStateOnlyForMatchingProviderAndModel(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:       "s1",
		Provider: "openai",
		Model:    "gpt-test",
	}); err != nil {
		t.Fatal(err)
	}
	begin, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "hello",
		Mode:            store.ModeChat,
	})
	if err != nil {
		t.Fatal(err)
	}
	state := &store.ProviderState{
		Provider: "openai",
		Model:    "gpt-test",
		Kind:     provider.ContinuationOpenAIResponses,
		Data:     json.RawMessage(`[{"type":"reasoning","encrypted_content":"cipher"}]`),
	}
	if _, err := ms.AppendTurnOutput(ctx, store.AppendTurnOutputInput{
		TurnID:        begin.Turn.ID,
		Parts:         store.TextPart("done"),
		ProviderState: state,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: begin.Turn.ID,
		Status: store.TurnCompleted,
	}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).BuildForProvider(ctx, "s1", "openai", "gpt-test", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("unexpected messages: %+v", req.Messages)
	}
	continuation := provider.ContinuationFor(req.Messages[1], provider.ContinuationOpenAIResponses)
	if continuation == nil || string(continuation.Data) != string(state.Data) {
		t.Fatalf("matching state was not replayed: %+v", req.Messages[1].Continuations)
	}

	req, err = New(ms, nil).BuildForProvider(ctx, "s1", "openai", "other-model", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 || len(req.Messages[1].Continuations) != 0 {
		t.Fatalf("state must not cross model boundary: %+v", req.Messages)
	}
	req, err = New(ms, nil).BuildForProvider(ctx, "s1", "anthropic", "gpt-test", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 || len(req.Messages[1].Continuations) != 0 {
		t.Fatalf("state must not cross provider boundary: %+v", req.Messages)
	}
	codeMessage := &store.Message{Parts: []store.ContentPart{{
		Type:   store.ContentPartToolUse,
		Name:   tool.CommandRun,
		CallID: "call_code",
	}}}
	if providerStateAllowedForMode(codeMessage, store.ModeChat) {
		t.Fatal("code tool continuation must not replay after a mode downgrade")
	}
	if !providerStateAllowedForMode(codeMessage, store.ModeCode) {
		t.Fatal("code tool continuation should replay in code mode")
	}
}

func TestBuildDropsEntireContinuationChainAfterModeDowngrade(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:         "s1",
		Provider:   "openai",
		Model:      "gpt-test",
		ActiveMode: store.ModeCode,
	}); err != nil {
		t.Fatal(err)
	}
	begin, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "turn1",
		UserMessageID:   "user1",
		ClientMessageID: "client1",
		UserText:        "run it",
		Provider:        "openai",
		Model:           "gpt-test",
		Mode:            store.ModeCode,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.AppendTurnOutput(ctx, store.AppendTurnOutputInput{
		TurnID: begin.Turn.ID,
		Parts: []store.ContentPart{{
			Type:   store.ContentPartToolUse,
			Name:   tool.CommandRun,
			CallID: "call1",
			Args:   json.RawMessage(`{"command":"pwd"}`),
		}},
		ProviderState: &store.ProviderState{
			Provider: "openai",
			Model:    "gpt-test",
			Kind:     provider.ContinuationOpenAIResponses,
			Data:     json.RawMessage(`[{"type":"function_call","call_id":"call1","name":"builtin_command_run","arguments":"{\"command\":\"pwd\"}"}]`),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.AppendTurnOutput(ctx, store.AppendTurnOutputInput{
		TurnID: begin.Turn.ID,
		Parts: []store.ContentPart{
			{
				Type:    store.ContentPartToolResult,
				Name:    tool.CommandRun,
				CallID:  "call1",
				Ok:      true,
				Content: "/tmp",
			},
			{Type: store.ContentPartText, Text: "done"},
		},
		ProviderState: &store.ProviderState{
			Provider: "openai",
			Model:    "gpt-test",
			Kind:     provider.ContinuationOpenAIResponses,
			Data:     json.RawMessage(`[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]`),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: begin.Turn.ID,
		Status: store.TurnCompleted,
	}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).BuildForProvider(ctx, "s1", "openai", "gpt-test", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range req.Messages {
		if len(message.Continuations) > 0 {
			t.Fatalf("mode downgrade must drop the entire native continuation chain: %+v", req.Messages)
		}
	}
}

func TestBuildUsesCurrentToolDefinitionsForProviderStateReplay(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:         "s1",
		Provider:   "openai",
		Model:      "gpt-test",
		ActiveMode: store.ModeWork,
	}); err != nil {
		t.Fatal(err)
	}
	begin, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "turn1",
		UserMessageID:   "user1",
		ClientMessageID: "client1",
		UserText:        "use custom app",
		Provider:        "openai",
		Model:           "gpt-test",
		Mode:            store.ModeWork,
	})
	if err != nil {
		t.Fatal(err)
	}
	const customTool = "custom_app_action"
	if _, err := ms.AppendTurnOutput(ctx, store.AppendTurnOutputInput{
		TurnID: begin.Turn.ID,
		Parts: []store.ContentPart{{
			Type:   store.ContentPartToolUse,
			Name:   customTool,
			CallID: "call1",
			Args:   json.RawMessage(`{"value":"ok"}`),
		}},
		ProviderState: &store.ProviderState{
			Provider: "openai",
			Model:    "gpt-test",
			Kind:     provider.ContinuationOpenAIResponses,
			Data:     json.RawMessage(`[{"type":"function_call","call_id":"call1","name":"custom_app_action","arguments":"{\"value\":\"ok\"}"}]`),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: begin.Turn.ID,
		Status: store.TurnCompleted,
	}); err != nil {
		t.Fatal(err)
	}

	builder := New(ms, nil)
	req, err := builder.BuildForProviderWithTools(
		ctx,
		"s1",
		"openai",
		"gpt-test",
		string(store.ModeWork),
		[]provider.ToolDef{{Name: customTool, Capability: store.ModeWork}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 || len(req.Messages[1].Continuations) != 1 ||
		len(req.Messages[1].Parts) != 1 || req.Messages[1].Parts[0].Name != customTool {
		t.Fatalf("callable custom app state must replay: %+v", req.Messages)
	}

	req, err = builder.BuildForProviderWithTools(
		ctx,
		"s1",
		"openai",
		"gpt-test",
		string(store.ModeWork),
		[]provider.ToolDef{},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range req.Messages {
		if len(message.Continuations) > 0 {
			t.Fatalf("disabled app state must not replay: %+v", req.Messages)
		}
		for _, part := range message.Parts {
			if part.Type == provider.PartToolUse && part.Name == customTool {
				t.Fatalf("disabled app tool call must not replay: %+v", req.Messages)
			}
		}
	}
}

func TestBuildInlinesAudioAttachmentWhenSupported(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "demo.wav", "audio/wav", bytes.NewReader([]byte("wav bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserText:        "听一下",
		UserParts: []store.ContentPart{
			store.AttachmentPart(stored),
			{Type: store.ContentPartText, Text: "听一下"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Audio: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 3 || req.Messages[0].Parts[0].Type != provider.PartText || req.Messages[0].Parts[1].Type != provider.PartAudio || req.Messages[0].Parts[2].Type != provider.PartText {
		t.Fatalf("audio attachment was not inlined: %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[0].Parts[0].Text, "Audio content: provided as an audio part.") {
		t.Fatalf("audio manifest missing: %+v", req.Messages[0].Parts[0])
	}
	if string(req.Messages[0].Parts[1].Data) != "wav bytes" {
		t.Fatalf("unexpected audio bytes: %q", string(req.Messages[0].Parts[1].Data))
	}
}

func TestBuildSkipsASRAudioAttachment(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "asr.wav", "audio/wav", bytes.NewReader([]byte("wav bytes")))
	if err != nil {
		t.Fatal(err)
	}
	stored.Origin = attachment.OriginASRAudio
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "audmsg_test",
		UserText:        "识别文本",
		UserParts: []store.ContentPart{
			store.AttachmentPart(stored),
			{Type: store.ContentPartText, Text: "识别文本"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Audio: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Type != provider.PartText || !strings.Contains(req.Messages[0].Parts[0].Text, "识别文本") {
		t.Fatalf("asr audio should not enter provider context: %+v", req.Messages)
	}
}

func TestBuildUsesVoiceAudioInsteadOfTranscriptWhenSupported(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "voice.wav", "audio/wav", bytes.NewReader([]byte("voice bytes")))
	if err != nil {
		t.Fatal(err)
	}
	stored.Origin = attachment.OriginVoiceAudio
	stored.AudioTranscript = "只用于回显"
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "voicemsg_test",
		UserText:        "只用于回显",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Audio: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || req.Messages[0].Text != "" || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Type != provider.PartAudio {
		t.Fatalf("voice input should contain only original audio: %+v", req.Messages)
	}
	if string(req.Messages[0].Parts[0].Data) != "voice bytes" {
		t.Fatalf("unexpected voice bytes: %q", req.Messages[0].Parts[0].Data)
	}
}

func TestBuildFallsBackToVoiceTranscriptWhenAudioUnsupported(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "voice.wav", "audio/wav", bytes.NewReader([]byte("voice bytes")))
	if err != nil {
		t.Fatal(err)
	}
	stored.Origin = attachment.OriginVoiceAudio
	stored.AudioTranscript = "降级文字"
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "voicemsg_test",
		UserText:        "降级文字",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Audio: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Type != provider.PartText || !strings.Contains(req.Messages[0].Parts[0].Text, "降级文字") {
		t.Fatalf("unsupported voice input should use ASR transcript: %+v", req.Messages)
	}
}

func TestBuildFallsBackWhenAudioUnsupported(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	home := t.TempDir()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(home).StoreReader("s1", "demo.wav", "audio/wav", bytes.NewReader([]byte("wav bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "s1",
		TurnID:          "t1",
		UserMessageID:   "m1",
		ClientMessageID: "c1",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	req, err := New(ms, nil, WithAttachmentHome(home)).Build(ctx, "s1", "m", string(store.ModeChat), provider.ModelConfig{
		Capabilities: &provider.ModelCapabilities{Audio: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Type != provider.PartText {
		t.Fatalf("unsupported audio should fallback to text summary: %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[0].Parts[0].Text, "Audio content: not provided") {
		t.Fatalf("unsupported audio fallback should forbid content inference: %+v", req.Messages)
	}
}

func TestBuildStripsThoughtParts(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t1", UserMessageID: "m1",
		ClientMessageID: "c1", UserText: "hi",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: "t1",
		Status: store.TurnCompleted,
		AssistantParts: []store.ContentPart{
			{Type: store.ContentPartThought, Text: "private reasoning"},
			{Type: store.ContentPartText, Text: "answer"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("unexpected messages: %+v", req.Messages)
	}
	assistant := req.Messages[1]
	if assistant.Text != "answer" {
		t.Fatalf("text column should remain final answer: %+v", assistant)
	}
	if len(assistant.Parts) != 1 || assistant.Parts[0].Type != provider.PartText || assistant.Parts[0].Text != "answer" {
		t.Fatalf("thought must be stripped from provider context: %+v", assistant.Parts)
	}
}

func TestBuildKeepsToolParts(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t1", UserMessageID: "m1",
		ClientMessageID: "c1", UserText: "time",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: "t1",
		Status: store.TurnCompleted,
		AssistantParts: []store.ContentPart{
			{Type: store.ContentPartToolUse, CallID: "call_1", Name: "builtin_time_get_current", Args: []byte(`{"timezone":"Asia/Singapore"}`)},
			{Type: store.ContentPartToolResult, CallID: "call_1", Name: "builtin_time_get_current", Ok: true, Content: `{"iso":"now"}`},
			{Type: store.ContentPartText, Text: "done"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("unexpected messages: %+v", req.Messages)
	}
	parts := req.Messages[1].Parts
	if len(parts) != 3 || parts[0].Type != provider.PartToolUse || parts[1].Type != provider.PartToolResult || parts[2].Type != provider.PartText {
		t.Fatalf("unexpected parts: %+v", parts)
	}
	if parts[1].CallID != "call_1" || parts[1].Name != "builtin_time_get_current" || !parts[1].Ok || parts[1].Content == "" {
		t.Fatalf("tool result not preserved: %+v", parts[1])
	}
}

func TestBuildFiltersToolPartsOutsideMode(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t1", UserMessageID: "m1",
		ClientMessageID: "c1", UserText: "weather",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: "t1",
		Status: store.TurnCompleted,
		AssistantParts: []store.ContentPart{
			{Type: store.ContentPartToolUse, CallID: "call_1", Name: tool.RESTRequest, Args: []byte(`{"endpoint":"github_rest","path":"/user"}`)},
			{Type: store.ContentPartToolResult, CallID: "call_1", Name: tool.RESTRequest, Ok: true, Content: `{"login":"pudding"}`},
			{Type: store.ContentPartText, Text: "sunny"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	chatReq, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	chatParts := chatReq.Messages[1].Parts
	if len(chatParts) != 1 || chatParts[0].Type != provider.PartText {
		t.Fatalf("chat context should hide Work tool history: %+v", chatParts)
	}

	workReq, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeWork))
	if err != nil {
		t.Fatal(err)
	}
	workParts := workReq.Messages[1].Parts
	if len(workParts) != 3 || workParts[0].Type != provider.PartToolUse || workParts[1].Type != provider.PartToolResult || workParts[2].Type != provider.PartText {
		t.Fatalf("work context should keep Work tool history: %+v", workParts)
	}

	codeReq, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeCode))
	if err != nil {
		t.Fatal(err)
	}
	codeParts := codeReq.Messages[1].Parts
	if len(codeParts) != 3 || codeParts[0].Type != provider.PartToolUse || codeParts[1].Type != provider.PartToolResult || codeParts[2].Type != provider.PartText {
		t.Fatalf("code context should inherit Work tool history: %+v", codeParts)
	}
}

func TestBuildUsesLatestCompactBoundary(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t1", UserMessageID: "m_old",
		ClientMessageID: "c_old", UserText: "old user",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID:         "t1",
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart("old assistant"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t2", UserMessageID: "m_tail",
		ClientMessageID: "c_tail", UserText: "tail user",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID:         "t2",
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart("tail assistant"),
	}); err != nil {
		t.Fatal(err)
	}
	beforeCompact, err := ms.ListMessages(ctx, "s1", 0)
	if err != nil {
		t.Fatal(err)
	}
	oldAssistantID := testMessageIDByText(t, beforeCompact, "old assistant")
	tailAssistantID := testMessageIDByText(t, beforeCompact, "tail assistant")
	if _, err := ms.AppendCompactSummary(ctx, store.AppendCompactSummaryInput{
		SessionID:             "s1",
		ExpectedLastMessageID: beforeCompact[len(beforeCompact)-1].ID,
		TurnID:                "t_compact",
		MessageID:             "m_compact",
		ClientMessageID:       "compact:t_compact",
		Provider:              "mock",
		Model:                 "mock",
		Text:                  "summary of old history",
		Metadata:              store.CompactMessageMetadata([]string{"m_old", oldAssistantID}, []string{"m_tail", tailAssistantID}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "s1", TurnID: "t3", UserMessageID: "m_after",
		ClientMessageID: "c_after", UserText: "after compact",
	}); err != nil {
		t.Fatal(err)
	}

	req, err := New(ms, nil).Build(ctx, "s1", "m", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(req.Messages))
	for _, msg := range req.Messages {
		text := msg.Text
		if idx := strings.Index(text, "</message-meta>\n"); strings.HasPrefix(text, "<message-meta>\n") && idx != -1 {
			text = text[idx+len("</message-meta>\n"):]
		}
		got = append(got, text)
	}
	want := []string{"summary of old history", "tail user", "tail assistant", "after compact"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected compact context: got %v want %v", got, want)
	}
}

func TestSplitRecentInputTailTreatsSystemAsInputBoundary(t *testing.T) {
	msg := func(id, turn string, role store.Role) *store.Message {
		return &store.Message{ID: id, TurnID: turn, Role: role}
	}
	msgs := []*store.Message{
		msg("m_summary", "t_summary", store.RoleSummary),
		msg("m_user_old", "t_user_old", store.RoleUser),
		msg("m_assistant_old", "t_user_old", store.RoleAssistant),
		msg("m_system", "t_system", store.RoleSystem),
		msg("m_assistant_system", "t_system", store.RoleAssistant),
		msg("m_user_tail", "t_user_tail", store.RoleUser),
		msg("m_assistant_tail", "t_user_tail", store.RoleAssistant),
	}

	cold, tail := SplitRecentInputTail(msgs, 2)
	gotCold := testMessageIDs(cold)
	gotTail := testMessageIDs(tail)
	wantCold := []string{"m_summary", "m_user_old", "m_assistant_old"}
	wantTail := []string{"m_system", "m_assistant_system", "m_user_tail", "m_assistant_tail"}
	if strings.Join(gotCold, "|") != strings.Join(wantCold, "|") {
		t.Fatalf("unexpected cold messages: got %v want %v", gotCold, wantCold)
	}
	if strings.Join(gotTail, "|") != strings.Join(wantTail, "|") {
		t.Fatalf("unexpected tail messages: got %v want %v", gotTail, wantTail)
	}
}

func TestSplitRecentInputTailDoesNotTreatSteerAsNewTurn(t *testing.T) {
	msgs := []*store.Message{
		{ID: "m_user_old", TurnID: "t_old", TurnIndex: 0, Role: store.RoleUser},
		{ID: "m_assistant_old", TurnID: "t_old", TurnIndex: 1, Role: store.RoleAssistant},
		{ID: "m_user_current", TurnID: "t_current", TurnIndex: 0, Role: store.RoleUser},
		{ID: "m_assistant_segment", TurnID: "t_current", TurnIndex: 1, Role: store.RoleAssistant},
		{ID: "m_steer", TurnID: "t_current", TurnIndex: 2, Role: store.RoleUser},
		{ID: "m_assistant_current", TurnID: "t_current", TurnIndex: 3, Role: store.RoleAssistant},
	}

	cold, tail := SplitRecentInputTail(msgs, 1)
	gotCold := testMessageIDs(cold)
	gotTail := testMessageIDs(tail)
	wantCold := []string{"m_user_old", "m_assistant_old"}
	wantTail := []string{"m_user_current", "m_assistant_segment", "m_steer", "m_assistant_current"}
	if strings.Join(gotCold, "|") != strings.Join(wantCold, "|") {
		t.Fatalf("unexpected cold messages: got %v want %v", gotCold, wantCold)
	}
	if strings.Join(gotTail, "|") != strings.Join(wantTail, "|") {
		t.Fatalf("unexpected tail messages: got %v want %v", gotTail, wantTail)
	}
}

func testMessageIDs(msgs []*store.Message) []string {
	ids := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		ids = append(ids, msg.ID)
	}
	return ids
}

func testMessageIDByText(t *testing.T, msgs []*store.Message, text string) string {
	t.Helper()
	for _, msg := range msgs {
		if msg.Text == text {
			return msg.ID
		}
	}
	t.Fatalf("message text %q not found in %+v", text, msgs)
	return ""
}

func TestBuildUserMessageTime(t *testing.T) {
	ms := storetest.New(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "s1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	testTime := time.Date(2026, 10, 17, 16, 20, 0, 0, time.FixedZone("CST", 8*3600))
	msgs := []*store.Message{
		{
			ID:        "m1",
			SessionID: "s1",
			TurnID:    "t1",
			Role:      store.RoleUser,
			Parts:     []store.ContentPart{{Type: store.ContentPartText, Text: "hello world"}},
			CreatedAt: testTime,
		},
		{
			ID:        "m2",
			SessionID: "s1",
			TurnID:    "t2",
			Role:      store.RoleUser,
			Parts:     []store.ContentPart{{Type: store.ContentPartText, Text: "zero time message"}},
		},
	}

	b := New(ms, staticPrompt{})
	req, err := b.BuildForProviderWithHistory(ctx, "s1", "mock", "mock", string(store.ModeChat), nil, msgs, provider.ModelConfig{})
	if err != nil {
		t.Fatal(err)
	}

	if len(req.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(req.Messages))
	}

	expectedPrefix := "<message-meta>\ntime: 2026-10-17 16:20:00 +08:00\n</message-meta>\n"
	if req.Messages[0].Text != expectedPrefix+"hello world" {
		t.Fatalf("expected message with time prefix, got: %q", req.Messages[0].Text)
	}

	// Zero time message should have no prefix
	if req.Messages[1].Text != "zero time message" {
		t.Fatalf("expected zero-time message without prefix, got: %q", req.Messages[1].Text)
	}
}
