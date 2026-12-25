package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/oauthbroker"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/sqlitestore"
)

type fakeConnectionStore struct {
	items map[string]*Connection
}

func (f fakeConnectionStore) ListPluginConnections(context.Context) ([]*Connection, error) {
	out := make([]*Connection, 0, len(f.items))
	for _, item := range f.items {
		out = append(out, CloneConnection(item))
	}
	return out, nil
}

func (f fakeConnectionStore) GetPluginConnection(_ context.Context, id string) (*Connection, error) {
	item := f.items[id]
	if item == nil {
		return nil, ErrNotFound
	}
	return CloneConnection(item), nil
}

func (f fakeConnectionStore) PutPluginConnection(_ context.Context, connection *Connection) error {
	if connection == nil || connection.ID == "" {
		return ErrNotFound
	}
	f.items[connection.ID] = CloneConnection(connection)
	return nil
}

type fakePluginConfig struct {
	fakeConnectionStore
	enabled       map[string]bool
	enablementErr error
}

type fakeRuntimeSource struct{}

func (fakeRuntimeSource) ListRuntimeDefinitions(_ context.Context, runtimeID string) ([]*Definition, error) {
	if runtimeID != "desktop_a" {
		return nil, nil
	}
	return []*Definition{{
		ID:             "widget-authoring",
		Name:           "Widget Authoring",
		Runtime:        "desktop",
		RequiredMode:   "chat",
		DefaultSkillID: "widget-authoring",
		Skills:         []SkillRef{{ID: "widget-authoring", Name: "Widget Authoring", Path: "skills/widget-authoring/SKILL.md"}},
		Tools:          []ToolRef{{Name: "canvas_markdown"}},
	}}, nil
}

func (fakeRuntimeSource) ReadRuntimeSkill(_ context.Context, runtimeID, pluginID, skillID string) (*SkillDetail, error) {
	if runtimeID != "desktop_a" || pluginID != "widget-authoring" || skillID != "widget-authoring" {
		return nil, ErrNotFound
	}
	return &SkillDetail{ID: "widget-authoring", Name: "Widget Authoring", Path: "skills/widget-authoring/SKILL.md", Content: "# Widget Authoring"}, nil
}

func (f *fakePluginConfig) ListPluginEnablement(context.Context) (map[string]bool, error) {
	if f.enablementErr != nil {
		return nil, f.enablementErr
	}
	out := make(map[string]bool, len(f.enabled))
	for id, enabled := range f.enabled {
		out[id] = enabled
	}
	return out, nil
}

func (f *fakePluginConfig) SetPluginEnabled(_ context.Context, id string, enabled bool) error {
	if f.enabled == nil {
		f.enabled = make(map[string]bool)
	}
	f.enabled[id] = enabled
	return nil
}

func TestBuiltinPluginsMergeEnablementAndSkills(t *testing.T) {
	config := &fakePluginConfig{}
	svc := NewService(t.TempDir(), config)

	defs, err := svc.ListDefinitions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != len(BuiltinDefinitions()) {
		t.Fatalf("unexpected builtin definitions: %+v", defs)
	}
	if definitionByID(defs, "project-files") != nil {
		t.Fatal("legacy Project Files plugin is still listed")
	}
	browser := definitionByID(defs, BuiltinBrowserID)
	if browser == nil || browser.Source != SourceBuiltin || !browser.Enabled || browser.CanUninstall || browser.RequiredMode != "work" || browser.DefaultSkillID != BuiltinBrowserID {
		t.Fatalf("unexpected browser definition: %+v", browser)
	}
	expectedTools := map[string]bool{toolBrowserStatus: true, toolBrowserOpen: true, toolBrowserObserve: true, toolBrowserScreenshot: true,
		toolBrowserBack: true, toolBrowserForward: true, toolBrowserReload: true, toolBrowserClose: true, toolBrowserClick: true,
		toolBrowserType: true, toolBrowserSelect: true, toolBrowserScroll: true, toolBrowserPressKey: true, toolBrowserWait: true,
		toolBrowserHover: true, toolBrowserDrag: true, toolBrowserDialog: true, toolBrowserUpload: true, toolBrowserDownloads: true}
	for _, ref := range browser.Tools {
		if !expectedTools[ref.Name] {
			t.Fatalf("unexpected or duplicate browser tool: %s", ref.Name)
		}
		delete(expectedTools, ref.Name)
	}
	if len(expectedTools) != 0 {
		t.Fatalf("missing browser tools: %+v", expectedTools)
	}

	for _, tc := range []struct {
		pluginID, skillID, toolName string
	}{
		{BuiltinSkillAuthoringID, "skill-creator", toolSkillValidate},
		{BuiltinPluginAuthoringID, "plugin-creator", toolPluginSave},
	} {
		def := definitionByID(defs, tc.pluginID)
		if def == nil || def.RequiredMode != "code" || def.DefaultSkillID != tc.skillID || len(def.Tools) != 1 || def.Tools[0].Name != tc.toolName {
			t.Fatalf("unexpected authoring plugin %s: %+v", tc.pluginID, def)
		}
		detail, err := svc.ReadSkill(context.Background(), tc.pluginID, tc.skillID)
		if err != nil || detail.Content == "" {
			t.Fatalf("read authoring skill %s: detail=%+v err=%v", tc.skillID, detail, err)
		}
	}
	capture := definitionByID(defs, BuiltinCaptureID)
	if capture == nil || capture.RequiredMode != "chat" || capture.DefaultSkillID != "" || len(capture.Skills) != 0 || len(capture.Tools) != 2 {
		t.Fatalf("unexpected Image Capture builtin plugin: %+v", capture)
	}
	computerUse := definitionByID(defs, BuiltinComputerUseID)
	if computerUse == nil || computerUse.RequiredMode != "work" || computerUse.DefaultSkillID != BuiltinComputerUseID || len(computerUse.Skills) != 1 || len(computerUse.Tools) != 5 {
		t.Fatalf("unexpected Computer Use builtin plugin: %+v", computerUse)
	}
	computerSkill, err := svc.ReadSkill(context.Background(), BuiltinComputerUseID, BuiltinComputerUseID)
	if err != nil ||
		!strings.Contains(computerSkill.Content, "does not monitor keyboard or mouse input") ||
		!strings.Contains(computerSkill.Content, "Quit is always normal, never forced") ||
		!strings.Contains(computerSkill.Content, "only with builtin_computer_use_app") ||
		!strings.Contains(computerSkill.Content, "without activating or raising the app by default") ||
		!strings.Contains(computerSkill.Content, "delivery=background") ||
		!strings.Contains(computerSkill.Content, "Success confirms event delivery") ||
		!strings.Contains(computerSkill.Content, "never call builtin_computer_list_apps to refresh windows") ||
		!strings.Contains(computerSkill.Content, "Observations are state snapshots") ||
		!strings.Contains(computerSkill.Content, "observeAfter=true") ||
		!strings.Contains(computerSkill.Content, "unknown") ||
		!strings.Contains(computerSkill.Content, "effectVerified") ||
		!strings.Contains(computerSkill.Content, "Reuse known element IDs") ||
		!strings.Contains(computerSkill.Content, "normalized current-window coordinates") ||
		strings.Contains(computerSkill.Content, "observationID") ||
		!strings.Contains(computerSkill.Content, "Every builtin_computer_act call uses an actions array") ||
		!strings.Contains(computerSkill.Content, "one item in it for a single action") ||
		!strings.Contains(computerSkill.Content, "Do not narrate routine Computer Use progress") ||
		!strings.Contains(computerSkill.Content, "Pointer delivery defaults to background") ||
		!strings.Contains(computerSkill.Content, "Ask before switching focus unless already authorized") ||
		!strings.Contains(computerSkill.Content, "session/app approval alone is not permission to switch focus") ||
		!strings.Contains(computerSkill.Content, "A background failure does not establish a need for foreground") ||
		!strings.Contains(computerSkill.Content, "only when visual information is missing or stale") ||
		!strings.Contains(computerSkill.Content, "Never replay that prefix") ||
		!strings.Contains(computerSkill.Content, "Semantic actions may run in the background") ||
		!strings.Contains(computerSkill.Content, "do not repeat it or automatically reactivate") ||
		!strings.Contains(computerSkill.Content, "Do not repeatedly retry activation/raise failures") ||
		!strings.Contains(computerSkill.Content, "current host process and the Computer Use helper itself") ||
		!strings.Contains(computerSkill.Content, "Independent Pudding release and development instances may operate each other") ||
		strings.Contains(computerSkill.Content, "Never operate Pudding itself") ||
		strings.Contains(computerSkill.Content, "First call builtin_computer_use_app with foreground=true") ||
		!strings.Contains(computerSkill.Content, "Never use builtin_command_run") {
		t.Fatalf("unexpected Computer Use skill: detail=%+v err=%v", computerSkill, err)
	}

	updated, err := svc.SetEnabled(context.Background(), BuiltinBrowserID, false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Enabled || config.enabled[BuiltinBrowserID] {
		t.Fatalf("browser enablement was not updated: %+v", updated)
	}
	if _, err := svc.ReadSkill(context.Background(), BuiltinBrowserID, BuiltinBrowserID); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled builtin skill err = %v", err)
	}
	if _, err := svc.SetEnabled(context.Background(), BuiltinBrowserID, true); err != nil {
		t.Fatal(err)
	}
	detail, err := svc.ReadSkill(context.Background(), BuiltinBrowserID, BuiltinBrowserID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != BuiltinBrowserID || detail.Content == "" {
		t.Fatalf("unexpected builtin skill: %+v", detail)
	}
	if err := svc.DeleteDefinition(context.Background(), BuiltinBrowserID); !errors.Is(err, ErrBuiltinPlugin) {
		t.Fatalf("delete builtin err = %v", err)
	}
}

func TestRuntimePluginIsScopedToOriginRuntime(t *testing.T) {
	config := &fakePluginConfig{}
	svc := NewService(t.TempDir(), config).WithRuntimeSource(fakeRuntimeSource{})

	defs, err := svc.ListDefinitions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != len(BuiltinDefinitions()) {
		t.Fatalf("runtime plugin leaked without runtime identity: %+v", defs)
	}

	ctx := WithRuntimeID(context.Background(), "desktop_a")
	defs, err = svc.ListDefinitions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	canvas := definitionByID(defs, "widget-authoring")
	if len(defs) != len(BuiltinDefinitions())+1 || canvas == nil || canvas.Source != SourceBuiltin || canvas.Runtime != "desktop" || canvas.CanUninstall {
		t.Fatalf("unexpected runtime plugin definition: %+v", defs)
	}
	if _, err := svc.SetEnabled(ctx, "widget-authoring", false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReadSkill(ctx, "widget-authoring", "widget-authoring"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled runtime skill err = %v", err)
	}
	if _, err := svc.SetEnabled(ctx, "widget-authoring", true); err != nil {
		t.Fatal(err)
	}
	detail, err := svc.ReadSkill(ctx, "widget-authoring", "widget-authoring")
	if err != nil || detail.Content != "# Widget Authoring" {
		t.Fatalf("unexpected runtime skill: detail=%+v err=%v", detail, err)
	}
}

func definitionByID(defs []*Definition, id string) *Definition {
	for _, def := range defs {
		if def != nil && def.ID == id {
			return def
		}
	}
	return nil
}

func TestDecorateInstalledDefinitionDoesNotDuplicateEndpointTools(t *testing.T) {
	def := &Definition{Endpoints: map[string]Endpoint{
		"rest":    {Kind: EndpointKindREST},
		"graphql": {Kind: EndpointKindGraphQL},
		"mcp":     {Kind: EndpointKindMCP},
	}}
	decorateInstalledDefinition(def)
	if len(def.Tools) != 0 {
		t.Fatalf("tools = %+v, want endpoint tools resolved at runtime", def.Tools)
	}
}

func TestInstalledPluginCanBeTemporarilyDisabled(t *testing.T) {
	config := &fakePluginConfig{}
	svc := NewService(writeTestPlugin(t), config)

	updated, err := svc.SetEnabled(context.Background(), "github", false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Enabled || config.enabled["github"] {
		t.Fatalf("installed plugin enablement was not updated: %+v", updated)
	}
	defs, err := svc.ListDefinitions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range defs {
		if def.ID == "github" && def.Enabled {
			t.Fatalf("installed plugin was enabled after reload: %+v", def)
		}
	}
}

func TestInstallPackageRejectsReservedPluginIDs(t *testing.T) {
	for _, pluginID := range []string{
		BuiltinBrowserID, BuiltinSkillAuthoringID, BuiltinPluginAuthoringID,
		BuiltinCaptureID,
		BuiltinComputerUseID,
		RuntimeWidgetAuthoringID,
	} {
		t.Run(pluginID, func(t *testing.T) {
			packageJSON := []byte(`{"kind":"pudding.plugin.package","schema_version":1,"plugin":{"id":"` + pluginID + `"}}`)
			if _, err := InstallPackage(t.TempDir(), packageJSON, "", ""); !errors.Is(err, ErrBuiltinPlugin) {
				t.Fatalf("install reserved plugin id err = %v", err)
			}
		})
	}
	if IsReservedID("project-files") {
		t.Fatal("removed Project Files plugin id must be reusable")
	}
	if IsReservedID("source-control") {
		t.Fatal("removed Source Control plugin id must be reusable")
	}
	if IsReservedID("code-intelligence") {
		t.Fatal("removed Code Intelligence plugin id must be reusable")
	}
}

func TestSaveAuthoredPackageEnforcesCreateAndUpdate(t *testing.T) {
	svc := NewService(t.TempDir(), nil)
	pkg := Package{
		Kind:          PluginPackageKind,
		SchemaVersion: PluginPackageSchemaVersion,
		Plugin:        PackagePlugin{ID: "example", Version: "0.1.0"},
		Files: []PackageFile{{
			Path:    PluginFileName,
			Content: "id: example\nname: Example\nversion: 0.1.0\n",
		}},
	}
	raw := marshalTestPluginPackage(t, pkg)
	if _, err := svc.SaveAuthoredPackage(context.Background(), raw, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveAuthoredPackage(context.Background(), raw, false); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second create err = %v", err)
	}
	missing := pkg
	missing.Plugin.ID = "missing"
	missing.Files = []PackageFile{{Path: PluginFileName, Content: "id: missing\nname: Missing\nversion: 0.1.0\n"}}
	if _, err := svc.SaveAuthoredPackage(context.Background(), marshalTestPluginPackage(t, missing), true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing update err = %v", err)
	}
}

func TestSaveAuthoredPackageRejectsRuntimePluginID(t *testing.T) {
	svc := NewService(t.TempDir(), nil)
	pkg := Package{
		Kind:          PluginPackageKind,
		SchemaVersion: PluginPackageSchemaVersion,
		Plugin:        PackagePlugin{ID: RuntimeWidgetAuthoringID, Version: "0.1.0"},
	}
	if _, err := svc.SaveAuthoredPackage(context.Background(), marshalTestPluginPackage(t, pkg), false); !errors.Is(err, ErrBuiltinPlugin) {
		t.Fatalf("save runtime plugin id err = %v", err)
	}
	if err := svc.DeleteDefinition(context.Background(), RuntimeWidgetAuthoringID); !errors.Is(err, ErrBuiltinPlugin) {
		t.Fatalf("delete runtime plugin id err = %v", err)
	}
}

func TestSaveAuthoredPackageDoesNotCommitWhenEnablementReadFails(t *testing.T) {
	homeDir := t.TempDir()
	svc := NewService(homeDir, &fakePluginConfig{enablementErr: errors.New("enablement unavailable")})
	pkg := Package{
		Kind:          PluginPackageKind,
		SchemaVersion: PluginPackageSchemaVersion,
		Plugin:        PackagePlugin{ID: "example", Version: "0.1.0"},
		Files: []PackageFile{{
			Path:    PluginFileName,
			Content: "id: example\nname: Example\nversion: 0.1.0\n",
		}},
	}
	if _, err := svc.SaveAuthoredPackage(context.Background(), marshalTestPluginPackage(t, pkg), false); err == nil || err.Error() != "enablement unavailable" {
		t.Fatalf("save err = %v, want enablement unavailable", err)
	}
	if _, err := os.Stat(filepath.Join(home.PluginsPath(homeDir), "example")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plugin was committed after enablement failure: %v", err)
	}
}

func TestResolveEndpointAutomaticallyUsesSoleConnection(t *testing.T) {
	homeDir := writeTestPlugin(t)
	svc := NewService(homeDir, fakeConnectionStore{items: map[string]*Connection{
		"github-main": {
			ID:           "github-main",
			Name:         "GitHub",
			PluginID:     "github",
			Auth:         Auth{Type: "bearer", Token: "secret"},
			Fields:       map[string]string{"hotelCode": "H001"},
			EndpointURLs: map[string]string{"github_rest": "https://github.example.com/api/v3"},
		},
	}})

	bindServiceTestConnection(t, svc, "session-1", "github", "")
	binding, err := svc.ResolveEndpoint(context.Background(), "session-1", "github_rest", "")
	if err != nil {
		t.Fatal(err)
	}
	if binding.ConnectionID != "github-main" || binding.Auth.Token != "secret" {
		t.Fatalf("unexpected binding: %+v", binding)
	}
	if binding.ConnectionFields["hotelCode"] != "H001" || len(binding.ConnectionFieldDefs) != 1 {
		t.Fatalf("connection fields not resolved: %+v", binding)
	}
	if binding.Endpoint.URL != "https://github.example.com/api/v3" {
		t.Fatalf("connection endpoint URL not resolved: %+v", binding.Endpoint)
	}
}

func TestResolveEndpointRequiresConnectionWhenMultipleConfigured(t *testing.T) {
	homeDir := writeTestPlugin(t)
	svc := NewService(homeDir, fakeConnectionStore{items: map[string]*Connection{
		"github-work": {
			ID: "github-work", Name: "Work", PluginID: "github",
			Account: &ConnectionAccount{ID: "42", Login: "octocat", Name: "The Octocat", Type: "User"},
			Auth:    Auth{MethodID: GitHubAppAuthMethodID, Type: AuthTypeOAuth2, Variant: GitHubAppAuthVariant, AccessToken: "work-token"},
		},
		"github-personal": {
			ID: "github-personal", Name: "Personal", PluginID: "github",
			Account: &ConnectionAccount{ID: "43", Login: "hubot", Name: "Hubot", Type: "User"},
			Auth:    Auth{MethodID: GitHubPATAuthMethodID, Type: AuthTypeBearer, Token: "test-key"},
		},
	}})

	_, err := svc.ResolveEndpoint(context.Background(), "session-1", "github_rest", "")
	var resolveErr *EndpointResolveError
	if !errors.As(err, &resolveErr) || resolveErr.Reason != "connection_required" || len(resolveErr.Connections) != 2 {
		t.Fatalf("expected connection choice error, got %#v", err)
	}
	for _, choice := range resolveErr.Connections {
		if choice.ID == "github-work" && (choice.AuthMethodID != GitHubAppAuthMethodID || choice.AuthVariant != GitHubAppAuthVariant || choice.Account == nil || choice.Account.Login != "octocat") {
			t.Fatalf("GitHub App choice is missing auth metadata: %+v", choice)
		}
		if choice.ID == "github-personal" && (choice.AuthMethodID != GitHubPATAuthMethodID || choice.AuthType != AuthTypeBearer || choice.Account == nil || choice.Account.Login != "hubot") {
			t.Fatalf("PAT choice is missing auth metadata: %+v", choice)
		}
	}

	if _, err := svc.ResolveEndpoint(context.Background(), "session-1", "github_rest", "Personal"); err == nil {
		t.Fatal("model supplied name bypassed user selection")
	}
	bindServiceTestConnection(t, svc, "session-1", "github", "github-personal")
	binding, err := svc.ResolveEndpoint(context.Background(), "session-1", "github_rest", "Personal")
	if err != nil {
		t.Fatal(err)
	}
	if binding.ConnectionID != "github-personal" {
		t.Fatalf("unexpected binding: %+v", binding)
	}
}

func TestLegacyGitHubOAuthRequiresReauthorization(t *testing.T) {
	connections := fakeConnectionStore{items: map[string]*Connection{
		"github-main": {
			ID: "github-main", PluginID: "github",
			Auth: Auth{MethodID: "github-oauth", Type: AuthTypeOAuth2, Variant: GitHubAppAuthVariant, AccessToken: "legacy-token"},
		},
	}}
	svc := NewService(t.TempDir(), connections)

	if _, err := svc.ReadyConnection(context.Background(), "github-main"); !errors.Is(err, ErrConnectionReauthorizationRequired) {
		t.Fatalf("err=%v", err)
	}
	view := ViewConnection(connections.items["github-main"])
	if !view.ReauthorizationRequired || view.TokenSet {
		t.Fatalf("legacy connection view=%+v", view)
	}
}

func TestSessionConnectionErrorsDescribeRequestedAccountWithoutSwitching(t *testing.T) {
	ctx := context.Background()
	connections := fakeConnectionStore{items: map[string]*Connection{}}
	for _, id := range []string{"work", "personal", "unconfigured"} {
		connections.items[id] = &Connection{ID: id, Name: id, PluginID: "github", Auth: Auth{MethodID: GitHubPATAuthMethodID, Type: AuthTypeBearer, Token: "secret-" + id}}
	}
	connections.items["unconfigured"].Auth.Token = ""
	connections.items["expired"] = &Connection{ID: "expired", PluginID: "github", Auth: Auth{MethodID: "github-oauth", Type: AuthTypeOAuth2, Variant: GitHubAppAuthVariant, AccessToken: "secret-legacy"}}
	connections.items["unrelated"] = &Connection{ID: "unrelated", PluginID: "another-plugin", Auth: Auth{Type: AuthTypeBearer, Token: "secret-other"}}
	svc := NewService(writeTestPlugin(t), connections)
	bindServiceTestConnection(t, svc, "session", "github", "personal")
	for _, tc := range []struct {
		ref, reason, status string
		recovery            bool
	}{
		{"work", "connection_not_selected", "available", true},
		{"missing", "connection_not_found", "", false},
		{"expired", "connection_reauthorization_required", "reauthorization_required", false},
		{"unconfigured", "connection_not_configured", "not_configured", false},
		{"unrelated", "connection_not_found", "", false},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			_, err := svc.ResolveEndpoint(ctx, "session", "github_rest", tc.ref)
			var detail *EndpointResolveError
			if !errors.As(err, &detail) || detail.Reason != tc.reason || detail.Connection != tc.ref || detail.CurrentConnectionID != "personal" || len(detail.Connections) != 4 {
				t.Fatalf("incorrect account diagnostic: %+v %v", detail, err)
			}
			found := false
			for _, choice := range detail.Connections {
				if choice.ID == "unrelated" {
					t.Fatal("another plugin's connection leaked")
				}
				if choice.ID == tc.ref {
					found = true
					if choice.Status != tc.status {
						t.Fatal(choice)
					}
				}
			}
			if found != (tc.status != "") {
				t.Fatal("requested connection missing or invented")
			}
			if (detail.Recovery != nil) != tc.recovery {
				t.Fatalf("incorrect recovery: %+v", detail.Recovery)
			}
			if tc.recovery && (detail.Recovery.Tool != "builtin_plugin_load" || detail.Recovery.Arguments["plugin_id"] != "github" || detail.Recovery.Arguments["connection_id"] != "work") {
				t.Fatal(detail.Recovery)
			}
			raw, _ := json.Marshal(detail)
			if strings.Contains(string(raw), "secret-") {
				t.Fatal("credentials leaked")
			}
			binding, err := svc.ResolveEndpoint(ctx, "session", "github_rest", "")
			if err != nil || binding.ConnectionID != "personal" {
				t.Fatal("diagnostic changed the binding", err)
			}
		})
	}
	// Names remain accepted, but recovery always uses the canonical ID.
	connections.items["work"].Name = "Work mailbox"
	_, err := svc.ResolveEndpoint(ctx, "session", "github_rest", "Work mailbox")
	var detail *EndpointResolveError
	if !errors.As(err, &detail) || detail.Recovery == nil || detail.Recovery.Arguments["connection_id"] != "work" {
		t.Fatal(err)
	}
	connections.items["unconfigured"].Name = "Work mailbox"
	_, err = svc.ResolveEndpoint(ctx, "session", "github_rest", "Work mailbox")
	if !errors.As(err, &detail) || detail.Reason != "connection_ambiguous" || detail.Recovery != nil {
		t.Fatalf("ambiguous account got a guessed recovery: %+v %v", detail, err)
	}
	_, err = svc.ResolveEndpoint(ctx, "session", "github_rest", "work")
	if !errors.As(err, &detail) || detail.Recovery == nil || detail.Recovery.Arguments["connection_id"] != "work" {
		t.Fatalf("canonical ID did not disambiguate: %+v %v", detail, err)
	}
}

func TestReadyConnectionRefreshesGitHubAppToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/refresh" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["provider"] != "github" || body["refresh_token"] != "refresh-old" {
			t.Fatalf("body=%+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access-new","refresh_token":"refresh-new","token_type":"bearer","expires_in":28800,"refresh_token_expires_in":15811200}`))
	}))
	t.Cleanup(server.Close)
	connections := fakeConnectionStore{items: map[string]*Connection{
		"github-main": {
			ID: "github-main", PluginID: "github",
			Auth: Auth{MethodID: GitHubAppAuthMethodID, Type: AuthTypeOAuth2, Variant: GitHubAppAuthVariant, AccessToken: "access-old", RefreshToken: "refresh-old", ExpiresAt: time.Now().Add(time.Minute)},
		},
	}}
	svc := NewService(t.TempDir(), connections).WithOAuthBroker(oauthbroker.New(server.URL, server.Client()))

	ready, err := svc.ReadyConnection(context.Background(), "github-main")
	if err != nil {
		t.Fatal(err)
	}
	if ready.Auth.AccessToken != "access-new" || ready.Auth.RefreshToken != "refresh-new" || !ready.Auth.ExpiresAt.After(time.Now().Add(7*time.Hour)) {
		t.Fatalf("ready=%+v", ready.Auth)
	}
	stored := connections.items["github-main"]
	if stored.Auth.AccessToken != "access-new" || stored.Auth.RefreshToken != "refresh-new" {
		t.Fatalf("stored=%+v", stored.Auth)
	}
}

func TestListEndpointBindingsFiltersKind(t *testing.T) {
	homeDir := writeTestPlugin(t)
	svc := NewService(homeDir, fakeConnectionStore{items: map[string]*Connection{
		"github-main": {ID: "github-main", Name: "GitHub", PluginID: "github", Auth: Auth{Type: "bearer", Token: "secret"}},
	}})

	bindings, err := svc.ListEndpointBindings(context.Background(), EndpointKindREST)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].EndpointName != "github_rest" || bindings[0].ConnectionID != "github-main" {
		t.Fatalf("unexpected bindings: %+v", bindings)
	}

	bindings, err = svc.ListEndpointBindings(context.Background(), EndpointKindMCP)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 0 {
		t.Fatalf("expected no mcp bindings, got %+v", bindings)
	}
}

func TestResolveEndpointUsesConnectionlessPluginWhenAuthNotRequired(t *testing.T) {
	homeDir := writeConnectionlessTestPlugin(t)
	svc := NewService(homeDir, nil)

	binding, err := svc.ResolveEndpoint(context.Background(), "session-1", "local_mcp", "")
	if err != nil {
		t.Fatal(err)
	}
	if binding.PluginID != "sequential-thinking" || binding.ConnectionID != "" || binding.Auth.Type != "" {
		t.Fatalf("unexpected connectionless binding: %+v", binding)
	}
	if binding.Endpoint.Kind != EndpointKindMCP || binding.Endpoint.Transport != EndpointTransportStdio {
		t.Fatalf("unexpected endpoint: %+v", binding.Endpoint)
	}
	if binding.Endpoint.Command != "platform-command" || len(binding.Endpoint.Args) != 2 || binding.Endpoint.Args[0] != "platform-arg" || binding.Endpoint.Env["PLATFORM_ENV"] != runtime.GOOS {
		t.Fatalf("platform endpoint override not applied: %+v", binding.Endpoint)
	}
}

func TestListEndpointBindingsIncludesConnectionlessPluginWhenAuthNotRequired(t *testing.T) {
	homeDir := writeConnectionlessTestPlugin(t)
	svc := NewService(homeDir, nil)

	bindings, err := svc.ListEndpointBindings(context.Background(), EndpointKindMCP)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].PluginID != "sequential-thinking" || bindings[0].ConnectionID != "" || bindings[0].EndpointName != "local_mcp" {
		t.Fatalf("unexpected bindings: %+v", bindings)
	}
}

func TestListDefinitionsAppliesMCPOverride(t *testing.T) {
	homeDir := writeConnectionlessTestPlugin(t)
	writeMCPOverride(t, homeDir, "sequential-thinking", `
mcp:
  local_mcp:
    command: docker
    args: ["run", "--rm", "-i", "mcp/sequential-thinking"]
    env:
      BASE_ENV: custom
      CUSTOM_ENV: "1"
`)
	svc := NewService(homeDir, nil)

	binding, err := svc.ResolveEndpoint(context.Background(), "session-1", "local_mcp", "")
	if err != nil {
		t.Fatal(err)
	}
	if binding.Endpoint.Command != "docker" || len(binding.Endpoint.Args) != 4 || binding.Endpoint.Args[0] != "run" {
		t.Fatalf("mcp override not applied: %+v", binding.Endpoint)
	}
	if binding.Endpoint.Env["BASE_ENV"] != "custom" || binding.Endpoint.Env["PLATFORM_ENV"] != runtime.GOOS || binding.Endpoint.Env["CUSTOM_ENV"] != "1" {
		t.Fatalf("mcp override env not merged: %+v", binding.Endpoint.Env)
	}
}

func TestListDefinitionsRejectsMCPOverrideForNonMCPEndpoint(t *testing.T) {
	homeDir := writeTestPlugin(t)
	writeMCPOverride(t, homeDir, "github", `
mcp:
  github_rest:
    command: docker
`)
	svc := NewService(homeDir, nil)

	if _, err := svc.ListDefinitions(context.Background()); err == nil {
		t.Fatal("expected mcp override for non-mcp endpoint to fail")
	}
}

func TestPutGetDeleteMCPOverride(t *testing.T) {
	homeDir := writeConnectionlessTestPlugin(t)
	svc := NewService(homeDir, nil)

	_, configured, err := svc.GetMCPOverride(context.Background(), "sequential-thinking", "local_mcp")
	if err != nil {
		t.Fatal(err)
	}
	if configured {
		t.Fatal("expected no initial mcp override")
	}

	override, err := svc.PutMCPOverride(context.Background(), "sequential-thinking", "local_mcp", MCPEndpointOverride{
		Command: "docker",
		Args:    stringSlicePtr("run", "--rm", "-i", "mcp/sequential-thinking"),
		Env:     map[string]string{"BASE_ENV": "custom"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if override.Command != "docker" {
		t.Fatalf("unexpected override: %+v", override)
	}
	got, configured, err := svc.GetMCPOverride(context.Background(), "sequential-thinking", "local_mcp")
	if err != nil {
		t.Fatal(err)
	}
	if !configured || got.Command != "docker" || got.Env["BASE_ENV"] != "custom" {
		t.Fatalf("unexpected stored override configured=%v override=%+v", configured, got)
	}

	if err := svc.DeleteMCPOverride(context.Background(), "sequential-thinking", "local_mcp"); err != nil {
		t.Fatal(err)
	}
	_, configured, err = svc.GetMCPOverride(context.Background(), "sequential-thinking", "local_mcp")
	if err != nil {
		t.Fatal(err)
	}
	if configured {
		t.Fatal("expected mcp override to be deleted")
	}
}

func TestMCPOverrideRejectsSymlinkWithoutTouchingTarget(t *testing.T) {
	homeDir := writeConnectionlessTestPlugin(t)
	outside := filepath.Join(t.TempDir(), "outside.yaml")
	original := []byte("outside content")
	if err := os.WriteFile(outside, original, 0o600); err != nil {
		t.Fatal(err)
	}
	overridePath := filepath.Join(home.PluginsPath(homeDir), "sequential-thinking", MCPOverrideFileName)
	if err := os.Symlink(outside, overridePath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	svc := NewService(homeDir, nil)

	if _, _, err := svc.GetMCPOverride(context.Background(), "sequential-thinking", "local_mcp"); err == nil {
		t.Fatal("expected symlinked mcp override read to fail")
	}
	if _, err := svc.PutMCPOverride(context.Background(), "sequential-thinking", "local_mcp", MCPEndpointOverride{Command: "docker"}); err == nil {
		t.Fatal("expected symlinked mcp override write to fail")
	}
	data, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(original) {
		t.Fatalf("outside target changed: %q", data)
	}
}

func TestReadSkillUsesSkillID(t *testing.T) {
	homeDir := writeTestPluginWithSkill(t)
	svc := NewService(homeDir, nil)

	detail, err := svc.ReadSkill(context.Background(), "github", "github-issues")
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != "github-issues" || detail.Path != "skills/issues/SKILL.md" || detail.Content != "---\nname: github-issues\ndescription: Read issues.\n---\n\n# GitHub Issues\n" {
		t.Fatalf("unexpected skill detail: %+v", detail)
	}

	detail, err = svc.ReadSkill(context.Background(), "github", "skills/issues/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if detail.ID != "github-issues" {
		t.Fatalf("expected path fallback to read same skill, got %+v", detail)
	}
}

func writeTestPlugin(t *testing.T) string {
	t.Helper()
	homeDir := t.TempDir()
	pluginDir := filepath.Join(home.PluginsPath(homeDir), "github")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, PluginFileName), []byte(`
id: github
name: GitHub
auth:
  required: true
  methods:
    - id: github-pat
      type: bearer
    - id: github-app
      type: oauth2
      provider: github
connection:
  fields:
    - id: hotelCode
      label: Hotel code
      required: true
      inject:
        - target: query
          methods: [GET, DELETE]
endpoints:
  github_rest:
    kind: rest
    url: https://api.github.com
    url_config:
      label: GitHub address
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return homeDir
}

func writeConnectionlessTestPlugin(t *testing.T) string {
	t.Helper()
	homeDir := t.TempDir()
	pluginDir := filepath.Join(home.PluginsPath(homeDir), "sequential-thinking")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, PluginFileName), []byte(`
id: sequential-thinking
name: Sequential Thinking
auth:
  required: false
endpoints:
  local_mcp:
    kind: mcp
    transport: stdio
    command: npx
    args: ["-y", "@modelcontextprotocol/server-sequential-thinking"]
    env:
      BASE_ENV: base
    platforms:
      `+runtime.GOOS+`:
        command: platform-command
        args: ["platform-arg", "@modelcontextprotocol/server-sequential-thinking"]
        env:
          PLATFORM_ENV: `+runtime.GOOS+`
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return homeDir
}

func writeMCPOverride(t *testing.T, homeDir, pluginID, content string) {
	t.Helper()
	dir := filepath.Join(home.PluginsPath(homeDir), pluginID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, MCPOverrideFileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stringSlicePtr(values ...string) *[]string {
	out := append([]string(nil), values...)
	return &out
}

func writeTestPluginWithSkill(t *testing.T) string {
	t.Helper()
	homeDir := t.TempDir()
	pluginDir := filepath.Join(home.PluginsPath(homeDir), "github")
	skillDir := filepath.Join(pluginDir, "skills", "issues")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, PluginFileName), []byte(`
id: github
name: GitHub
endpoints:
  github_rest:
    kind: rest
    url: https://api.github.com
skills:
  - skills/issues/SKILL.md
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: github-issues\ndescription: Read issues.\n---\n\n# GitHub Issues\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return homeDir
}

func bindServiceTestConnection(t *testing.T, svc *Service, sessionID, pluginID, connectionID string) {
	t.Helper()
	st, err := sqlitestore.Open(filepath.Join(t.TempDir(), "selection.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateSession(context.Background(), &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	svc.WithSessionConnections(st)
	if _, err := svc.SetSessionConnection(context.Background(), sessionID, pluginID, connectionID); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionIdentityTracksAccountsWithoutDependingOnProfileDecoration(t *testing.T) {
	c := &Connection{ID: "work", PluginID: "github", Auth: Auth{Type: "oauth2", MethodID: "github-app", AccessToken: "first"}, Account: &ConnectionAccount{ID: "42", Login: "old", Name: "Old", AvatarURL: "https://example.com/old"}}
	original := connectionIdentity(c)
	c.Auth.AccessToken = "refreshed"
	c.Account.Login = "renamed"
	c.Account.Name = "New"
	c.Account.AvatarURL = "https://example.com/new"
	if connectionIdentity(c) != original {
		t.Fatal("token rotation/profile update changed account identity")
	}
	c.Account.ID = "other"
	if connectionIdentity(c) == original {
		t.Fatal("different account kept session authorization")
	}
	c.Account = nil
	original = connectionIdentity(c)
	c.Auth.AccessToken = "other-secret"
	if connectionIdentity(c) == original {
		t.Fatal("unknown account credential replacement kept session authorization")
	}
}

func TestAutomaticConnectionSelectionRemainsUnavailable(t *testing.T) {
	for _, selection := range []string{"", ConnectionSelectionUser, ConnectionSelectionSingleActive} {
		if err := ValidateConnectionConfig(&ConnectionConfig{Selection: selection}); err != nil {
			t.Fatal(selection, err)
		}
	}
	if err := ValidateConnectionConfig(&ConnectionConfig{Selection: ConnectionSelectionAutomatic}); err == nil {
		t.Fatal("automatic mode unexpectedly enabled")
	}
}

func TestEmailCredentialRotationPreservesGrant(t *testing.T) {
	c := &Connection{ID: "mail", PluginID: "email", Auth: Auth{Type: "basic", MethodID: "gmail", Username: "user@gmail.com", Password: "old"}, Account: &ConnectionAccount{ID: "mb_verified", Type: "email"}, Fields: map[string]string{"smtpPassword": "old-smtp"}}
	before := connectionIdentity(c)
	c.Auth.Password = "new"
	c.Fields["smtpPassword"] = "new-smtp"
	if connectionIdentity(c) != before {
		t.Fatal("credential rotation revoked verified mailbox grant")
	}
	c.Account.ID = "mb_other"
	if connectionIdentity(c) == before {
		t.Fatal("another mailbox kept grant")
	}
}

func TestPluginEndpointDiscoveryDoesNotRefreshUnrelatedOAuthConnections(t *testing.T) {
	homeDir := writeTestPlugin(t)
	dir := filepath.Join(home.PluginsPath(homeDir), "email")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PluginFileName), []byte(`id: email
name: Email
auth:
  required: true
  methods:
    - id: icloud
      type: basic
endpoints:
  email:
    kind: rest
    adapter: email
`), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
	}))
	defer broker.Close()
	cfg := fakeConnectionStore{items: map[string]*Connection{
		"github-main": {ID: "github-main", PluginID: "github", Auth: Auth{Type: AuthTypeOAuth2, MethodID: GitHubAppAuthMethodID, Variant: GitHubAppAuthVariant, AccessToken: "expired", RefreshToken: "synthetic-refresh", ExpiresAt: time.Now().Add(-time.Hour)}},
		"email-main":  {ID: "email-main", PluginID: "email", Auth: Auth{Type: AuthTypeBasic, MethodID: "icloud", Username: "fixture@example.com", Password: "synthetic-password"}},
	}}
	svc := NewService(homeDir, cfg).WithOAuthBroker(oauthbroker.New(broker.URL, broker.Client()))
	bindings, err := svc.ListPluginEndpointBindings(context.Background(), "email", EndpointKindREST)
	if err != nil || len(bindings) != 1 || bindings[0].ConnectionID != "email-main" {
		t.Fatalf("email discovery: %v %v", bindings, err)
	}
	if _, _, err := svc.ResolveBoundEndpoint(context.Background(), "email", "email", "email-main"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("email discovery touched an unrelated OAuth provider")
	}
	if _, err := svc.ListPluginEndpointBindings(context.Background(), "github", EndpointKindREST); err == nil || calls.Load() != 1 {
		t.Fatal("selected provider's refresh failure must remain visible", err, calls.Load())
	}
}
