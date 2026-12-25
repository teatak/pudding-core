// Package api 注册 REST / SSE 路由(docs/technology-decisions.md 第 7 节)。
// 会话端点显式带 sessionID；项目、全局配置等端点按各自资源范围定义。
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/audio/runtimeassets"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/desktopcamera"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/githubapp"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/oauthbroker"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/pluginexec"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/turnfiles"
	"github.com/teatak/pudding-core/internal/widget"
	"golang.org/x/sync/singleflight"
)

type Server struct {
	remoteMu          sync.Mutex
	remoteSubscribers map[chan remoteChange]struct{}

	pluginHTTP *pluginexec.Executor
	engine     *engine.Engine
	store      store.Store
	turnFiles  *turnfiles.Replayer
	config     engine.ConfigSource
	home       string
	providers  providerWriter
	plugins    pluginService
	skills     skillService
	hub        *event.Hub
	voice      voiceController
	audioRT    *runtimeassets.Installer
	browser    browser.Service
	camera     desktopcamera.Capturer
	browserMCP browserMCPService
	debugMCP   debugMCPBinding
	browserMu  sync.Mutex
	// browserAllowedTabs is absent until a session's browser surface is explicitly closed or rebound.
	// Once present, only listed tabs are visible; an empty set means the session has no browser tab.
	browserAllowedTabs map[string]map[string]struct{}
	// Close versions survive reopening, so an in-flight sync cannot write into a later tab lifetime.
	browserSessionVersions map[string]uint64
	browserTabVersions     map[string]map[string]uint64
	// browserClosedTabs prevents delayed live snapshots from re-adopting explicitly closed tab IDs.
	browserClosedTabs map[string]map[string]struct{}
	browserToolOpens  map[string]*browserToolOpenWait
	codex             *codexaccount.Service
	oauthMu           sync.Mutex
	oauth             map[string]oauthStartState
	oauthBroker       *oauthbroker.Client
	github            *githubapp.Client

	widgetMu      sync.Mutex
	widgetBudget  map[string]*widgetRequestBudget
	providerSyncs singleflight.Group

	// attachmentMu serializes API attachment writes (including pre-insert clones)
	// with reclamation. SQLite remains the authority for session existence.
	attachmentMu sync.Mutex

	workspaceWriteWait time.Duration

	liveMu             sync.Mutex
	liveCall           *assistantCall
	assistantMu        sync.Mutex
	sessionLifecycleMu sync.Mutex
	sessionLifecycles  map[string]chan struct{}
}

type voiceController interface {
	Snapshot() voice.Bindings
	BindInput(sessionID string, enabled bool, modes ...voice.InputMode) (voice.Bindings, error)
	ReleaseSession(sessionID string) voice.Bindings
}

func New(eng *engine.Engine, s store.Store, cfg engine.ConfigSource, hub *event.Hub) *Server {
	providers, _ := cfg.(providerWriter)
	return &Server{pluginHTTP: pluginexec.New(nil), engine: eng, store: s, turnFiles: turnfiles.NewReplayer(s), workspaceWriteWait: defaultWorkspaceWriteWait, config: cfg, providers: providers, hub: hub, oauth: map[string]oauthStartState{}, oauthBroker: oauthbroker.New("", nil), github: githubapp.New("", nil)}
}

func (s *Server) WithOAuthBroker(client *oauthbroker.Client) *Server {
	if client != nil {
		s.oauthBroker = client
	}
	return s
}

func (s *Server) WithGitHubClient(client *githubapp.Client) *Server {
	if client != nil {
		s.github = client
	}
	return s
}

func (s *Server) WithPlugins(plugins pluginService) *Server {
	s.plugins = plugins
	if service, ok := plugins.(*plugin.Service); ok {
		if storage, ok := s.store.(plugin.SessionConnectionStore); ok {
			service.WithSessionConnections(storage)
		}
	}
	return s
}

func (s *Server) WithSkills(skills skillService) *Server {
	s.skills = skills
	return s
}

func (s *Server) WithHome(home string) *Server {
	s.home = strings.TrimSpace(home)
	return s
}

func (s *Server) WithBrowserMCP(handler browserMCPService) *Server {
	s.browserMCP = handler
	return s
}

func (s *Server) WithVoice(controller voiceController) *Server {
	s.voice = controller
	return s
}

func (s *Server) WithAudioRuntime(installer *runtimeassets.Installer) *Server {
	s.audioRT = installer
	return s
}

func (s *Server) WithBrowser(service browser.Service) *Server {
	s.browser = service
	return s
}

func (s *Server) WithCamera(capturer desktopcamera.Capturer) *Server {
	s.camera = capturer
	return s
}

// apiPrefixes 是需要 token 鉴权的 API 路径前缀;其余路径交给静态 UI。
var apiPrefixes = []string{
	"/remote", "/assistant", "/agent-mcp",
	"/studio/items", "/studio/widget-sources", "/widget-runs", "/widget-pages",
	"/scheduled-tasks", "/sessions", "/projects", "/settings", "/providers", "/tools", "/skills", "/skill-assets", "/usage", "/plugins", "/plugin-assets", "/plugin-skills", "/plugin-connections", "/plugin-oauth", "/mcp", "/desktop"}

type pluginService interface {
	ListDefinitions(ctx context.Context) ([]*plugin.Definition, error)
	InstallPackage(ctx context.Context, packageJSON []byte, expectedSHA256, sourceURL string) (*plugin.Definition, error)
	DeleteDefinition(ctx context.Context, id string) error
	ReadAsset(ctx context.Context, rel string) ([]byte, string, error)
	ReadSkill(ctx context.Context, pluginID, skillID string) (*plugin.SkillDetail, error)
	ReadSkillDetail(ctx context.Context, pluginID, skillID string) (*plugin.SkillDetail, error)
}

type pluginEnableService interface {
	SetEnabled(ctx context.Context, id string, enabled bool) (*plugin.Definition, error)
}

type browserMCPService interface {
	http.Handler
	BrowserSessions() []tool.BrowserMCPSessionSnapshot
}

// Handler 返回根 handler:API 前缀走 token 鉴权 + cart 路由,
// 其余路径 serve 静态 web UI(HTML/JS 非敏感,数据全在 API 后面;
// static 为 nil 时只有 API)。
// token 经 Authorization: Bearer 或 ?token= 传递;后者服务 EventSource
// (浏览器 SSE 无法自定义 header)。
func (s *Server) Handler(token string, static http.Handler) http.Handler {
	app := cart.New()
	s.registerRemote(app)
	app.Route("/assistant").GET(s.getAssistant).PUT(s.saveAssistant).DELETE(s.deleteAssistant)
	app.Route("/assistant/open").POST(s.openAssistant)
	app.Route("/assistant/live").GET(s.assistantLiveProfiles).POST(s.startAssistantLive)
	app.Route("/assistant/live/models").GET(s.assistantLiveModels)
	app.Route("/assistant/live/control").POST(s.controlAssistantLive)
	app.Route("/assistant/live/frame").POST(s.shareLiveFrame)
	app.Route("/assistant/live/audio").GET(s.liveAudio)
	app.Route("/assistant/live/rtc").GET(s.liveRTC)
	app.Route("/assistant/live/preview").POST(s.previewAssistantLive)
	app.Route("/sessions/:id/assistant-tasks").GET(s.listAssistantTasks)
	app.Route("/assistant/appearance-history/finish").POST(s.finishAssistantAppearanceEdit)
	app.Route("/assistant/appearance-favorites").POST(s.saveAssistantAppearanceFavorite)
	app.Route("/assistant/appearance-favorites/:favoriteID").DELETE(s.deleteAssistantAppearanceFavorite)
	public := cart.New()

	app.Route("/studio/items/:itemID/runs").POST(s.widgetOnly(s.createWidgetRun))
	app.Route("/widget-runs/:runID").GET(s.getWidgetRun).PATCH(s.updateWidgetRun)
	app.Route("/widget-runs/:runID/notifications").POST(s.notifyWidgetRun)
	app.Route("/widget-runs/:runID/requests").PUT(s.setWidgetRequests)
	app.Route("/widget-runs/:runID/authorize-external").POST(s.authorizeExternalWidgetRun)
	app.Route("/widget-runs/:runID/participants").PUT(s.setWidgetParticipants)
	app.Route("/sessions/:id/widget-runs/:runID/authorize").POST(s.authorizeWidgetRun)
	app.Route("/studio/items/install").POST(s.installWidgetPackage)
	app.Route("/studio/widget-sources").GET(s.listWidgetSources).POST(s.addWidgetSource)
	app.Route("/studio/widget-sources/:sourceID").DELETE(s.removeWidgetSource)
	app.Route("/studio/items").GET(s.listStudioItems).POST(s.createStudioItem)
	app.Route("/studio/items/:itemID").GET(s.getStudioItem).PATCH(s.renameStudioItem).DELETE(s.deleteStudioItem)
	app.Route("/studio/items/:itemID/archive").POST(s.archiveStudioItem)
	app.Route("/studio/items/:itemID/restore").POST(s.restoreStudioItem)
	app.Route("/studio/items/:itemID/content").GET(s.getStudioContent).PUT(s.writePage)
	app.Route("/studio/items/:itemID/edit-operations").GET(s.getPageEditState).POST(s.changePageEdit)
	app.Route("/studio/items/:itemID/operations").POST(s.writeSheet)
	app.Route("/studio/items/:itemID/assets").POST(s.uploadPageAsset)
	app.Route("/studio/items/:itemID/assets/:filename").GET(s.getPageAsset)
	app.Route("/studio/items/:itemID/appearance").PATCH(s.patchStudioItemAppearance)
	app.Route("/studio/items/:itemID/revisions").GET(s.listStudioItemRevisions)
	app.Route("/studio/items/:itemID/revisions/:hash").GET(s.getStudioItemRevision)
	app.Route("/studio/items/:itemID/draft").GET(s.widgetOnly(s.getWidgetDraft)).POST(s.widgetOnly(s.startWidgetDraft))
	app.Route("/studio/items/:itemID/draft/file").GET(s.widgetOnly(s.getWidgetDraftFile)).PUT(s.widgetOnly(s.putWidgetDraftFile))
	app.Route("/studio/items/:itemID/draft/commit").POST(s.widgetOnly(s.commitWidgetDraft))
	app.Route("/studio/items/:itemID/build-receipts").POST(s.widgetOnly(s.widgetBuildReceipt))
	app.Route("/studio/items/:itemID/activate").POST(s.widgetOnly(s.activateWidget))
	app.Route("/studio/items/:itemID/bindings").PUT(s.widgetOnly(s.bindWidget))
	app.Route("/studio/items/:itemID/queries/:operationID").POST(s.widgetOnly(s.queryWidget))
	app.Route("/studio/items/:itemID/actions/:operationID/prepare").POST(s.widgetOnly(s.prepareWidgetAction))
	app.Route("/studio/items/:itemID/actions").GET(s.widgetOnly(s.listWidgetActions))
	app.Route("/studio/items/:itemID/pages/select").POST(s.widgetOnly(s.selectWidgetPage))
	app.Route("/studio/items/:itemID/pages/authorize").POST(s.widgetOnly(s.authorizeWidgetPage))
	app.Route("/studio/items/:itemID/pages").POST(s.widgetOnly(s.openWidgetPage)).DELETE(s.closeWidgetPages)
	app.Route("/widget-pages/:pageID").PUT(s.writeWidgetPage)
	app.Route("/studio/items/:itemID/data").GET(s.widgetOnly(s.getWidgetData)).PUT(s.widgetOnly(s.writeWidgetData))
	app.Route("/studio/items/:itemID/links").GET(s.widgetOnly(s.listWidgetLinks)).POST(s.widgetOnly(s.putWidgetLink))
	app.Route("/studio/items/:itemID/links/:linkID").DELETE(s.widgetOnly(s.deleteWidgetLink))
	app.Route("/studio/items/:itemID/action-runs/:actionID/execute").POST(s.widgetOnly(s.executeWidgetAction))

	app.Route("/scheduled-tasks").GET(s.listScheduledTasks).POST(s.createScheduledTask)
	app.Route("/scheduled-tasks/:taskID").GET(s.getScheduledTask).PATCH(s.updateScheduledTask).DELETE(s.updateScheduledTask)
	app.Route("/scheduled-tasks/:taskID/runs").GET(s.listScheduledTaskRuns).POST(s.runScheduledTask)
	app.Route("/sessions/:id/scheduled-task-runs/:runID").GET(s.getScheduledTaskRun)
	app.Route("/sessions").POST(s.createSession).GET(s.listSessions)
	app.Route("/sessions/search").POST(s.searchSessionMessages)
	app.Route("/sessions/:id").GET(s.getSession).PATCH(s.patchSession).DELETE(s.deleteSession)
	app.Route("/sessions/:id/clone").POST(s.cloneSession)
	app.Route("/sessions/:id/mcp-agents").GET(s.listAgents).POST(s.inviteAgent)
	app.Route("/sessions/:id/mcp-agents/:binding").DELETE(s.removeAgent)
	app.Route("/agent-mcp/:action").POST(s.agentCommand)
	app.Route("/sessions/:id/archive").POST(s.archiveSession)
	app.Route("/sessions/:id/restore").POST(s.restoreSession)
	app.Route("/sessions/:id/plugins/:pluginID").DELETE(s.unloadSessionPlugin)
	app.Route("/sessions/:id/plugins/:pluginID/connection").GET(s.getSessionPluginConnection).PUT(s.setSessionPluginConnection)
	app.Route("/sessions/:id/submit").POST(s.submit)
	app.Route("/sessions/:id/turns/:turnID/steer").POST(s.steerTurn)
	app.Route("/sessions/:id/turns/:turnID/retry").POST(s.retryTurn)
	app.Route("/sessions/:id/input-requests/:requestID").GET(s.getUserInputRequest).POST(s.actOnUserInput)
	app.Route("/sessions/:id/cancel").POST(s.cancel)
	app.Route("/sessions/:id/children").GET(s.listChildSessions)
	app.Route("/sessions/:id/children/archive").POST(s.archiveCompletedSubtasks)
	app.Route("/sessions/:id/children/:childID/archive").POST(s.archiveSubtask)
	app.Route("/sessions/:id/children/:childID/restore").POST(s.restoreSubtask)
	app.Route("/sessions/:id/collaboration/stop").POST(s.stopCollaboration)
	app.Route("/sessions/:id/compact").POST(s.compactSession)
	app.Route("/sessions/:id/approvals").GET(s.listApprovals)
	app.Route("/sessions/:id/directories").GET(s.sessionDirectories).PUT(s.setSessionDirectories)
	app.Route("/sessions/:id/command-approvals").GET(s.commandApprovals).DELETE(s.revokeCommandApprovals)
	app.Route("/sessions/:id/computer-app-grants").GET(s.listComputerAppGrants)
	app.Route("/sessions/:id/computer-app-grants/:appID").DELETE(s.revokeComputerAppGrant)
	app.Route("/sessions/:id/approvals/:approvalID/approve").POST(s.approveApproval)
	app.Route("/sessions/:id/approvals/:approvalID/deny").POST(s.denyApproval)
	app.Route("/sessions/:id/events").GET(s.sessionEvents)
	app.Route("/sessions/:id/usage").GET(s.getSessionUsage)
	app.Route("/sessions/:id/turns").GET(s.listTurns)
	app.Route("/sessions/:id/output-turns").GET(s.listOutputTurns)
	app.Route("/sessions/:id/turn-outline").GET(s.listTurnOutline)
	app.Route("/sessions/:id/turns/:turnID").GET(s.getTurn)
	app.Route("/sessions/:id/turns/:turnID/file-changes/:changeID").GET(s.getTurnFileChange)
	app.Route("/sessions/:id/turns/:turnID/file-changes/undo").POST(s.undoTurnFileChanges)
	app.Route("/sessions/:id/turns/:turnID/file-changes/redo").POST(s.redoTurnFileChanges)
	app.Route("/sessions/:id/messages/search").POST(s.searchMessagesInSession)
	app.Route("/sessions/:id/messages").GET(s.listMessages)
	app.Route("/sessions/:id/processes").GET(s.listBackgroundProcesses)
	app.Route("/sessions/:id/processes/:processID").GET(s.getBackgroundProcess).DELETE(s.stopBackgroundProcess)
	app.Route("/sessions/:id/attachments").POST(s.uploadAttachment)
	app.Route("/sessions/:id/attachments/*path").GET(s.getAttachment)
	app.Route("/sessions/:id/desktop/screenshot").POST(s.desktopScreenshot)
	app.Route("/sessions/:id/desktop/photo").POST(s.desktopPhoto)
	app.Route("/sessions/:id/audio/bindings").GET(s.getAudioBindings)
	app.Route("/sessions/:id/audio/stream").GET(s.streamAudioInput)
	app.Route("/sessions/:id/audio/input").POST(s.bindAudioInput)
	app.Route("/sessions/:id/audio/asr-recordings").DELETE(s.clearASRRecordings)
	app.Route("/sessions/:id/browser/state").GET(s.getBrowserState).DELETE(s.clearBrowserState)
	app.Route("/sessions/:id/browser/history").GET(s.listBrowserHistory).DELETE(s.clearBrowserHistory)
	app.Route("/sessions/:id/browser/history/:historyID").DELETE(s.deleteBrowserHistory)
	app.Route("/sessions/:id/browser/close").POST(s.closeBrowserSession)
	app.Route("/sessions/:id/browser/open").POST(s.openBrowserSession)
	app.Route("/sessions/:id/browser/tabs").GET(s.listBrowserTabs).POST(s.createBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID").GET(s.getBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/recover").POST(s.recoverBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/adopt").POST(s.adoptBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/sync").POST(s.syncBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/open").POST(s.openBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/back").POST(s.backBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/forward").POST(s.forwardBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/reload").POST(s.reloadBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/observe").POST(s.observeBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/screenshot").POST(s.screenshotBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/click").POST(s.clickBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/type").POST(s.typeBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/select").POST(s.selectBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/scroll").POST(s.scrollBrowserTab)
	app.Route("/sessions/:id/browser/tabs/:tabID/release").POST(s.releaseBrowserTab)
	app.Route("/sessions/:id/queued-inputs").GET(s.listQueuedInputs)
	app.Route("/sessions/:id/queued-inputs/reorder").POST(s.reorderQueuedInputs)
	app.Route("/sessions/:id/queued-inputs/:clientMessageID").PATCH(s.patchQueuedInput)
	app.Route("/sessions/:id/queued-inputs/:clientMessageID/steer").POST(s.steerQueuedInput)
	app.Route("/sessions/:id/library").GET(s.listLibrary)
	app.Route("/sessions/:id/library/favorites").POST(s.putLibraryFavorite)
	app.Route("/sessions/:id/library/favorites/:favoriteID").DELETE(s.deleteLibraryFavorite)
	app.Route("/sessions/:id/studio/items/:itemID/open").POST(s.openStudioItem)
	app.Route("/sessions/:id/studio/mounts").GET(s.listStudioMounts)
	app.Route("/sessions/:id/studio/mounts/:mountID").DELETE(s.deleteStudioMount)
	app.Route("/sessions/:id/project/search").GET(s.searchProjectFiles)
	app.Route("/sessions/:id/project/tree").GET(s.listProjectTree)
	app.Route("/sessions/:id/project/save-roots").POST(s.prepareProjectSaveRoots)
	app.Route("/sessions/:id/output-image").GET(s.getSessionOutputImage)
	app.Route("/sessions/:id/project/file").GET(s.getProjectFile).PUT(s.putProjectFile).POST(s.createProjectFile)
	app.Route("/sessions/:id/project/entry").GET(s.getProjectEntry)
	app.Route("/sessions/:id/project/entries").POST(s.createProjectEntry).PATCH(s.renameProjectEntry).DELETE(s.deleteProjectEntry)
	app.Route("/sessions/:id/project/entries/copy").POST(s.copyProjectEntry)
	app.Route("/sessions/:id/project/entries/move").POST(s.moveProjectEntry)
	app.Route("/sessions/:id/project/git/status").GET(s.getProjectGitStatus)
	app.Route("/sessions/:id/project/git/diff").GET(s.getProjectGitDiff)
	app.Route("/sessions/:id/project/git/init").POST(s.initializeProjectGit)
	app.Route("/sessions/:id/project/git/stage").POST(s.stageProjectGit)
	app.Route("/sessions/:id/project/git/unstage").POST(s.unstageProjectGit)
	app.Route("/sessions/:id/project/git/discard").POST(s.discardProjectGit)
	app.Route("/sessions/:id/project/git/commit").POST(s.commitProjectGit)
	app.Route("/sessions/:id/project/git/commit/undo").POST(s.undoProjectGitCommit)
	app.Route("/sessions/:id/project/git/commit/diff").GET(s.getProjectGitCommitDiff)
	app.Route("/sessions/:id/project/git/commit/file-diff").GET(s.getProjectGitCommitFileDiff)
	app.Route("/sessions/:id/project/git/log").GET(s.getProjectGitLog)
	// A distinct route keeps older daemons from silently ignoring model selection.
	app.Route("/sessions/:id/project/git/commit/draft").POST(s.generateProjectGitCommitMessage)
	app.Route("/sessions/:id/project/git/commit/generate").POST(s.generateProjectGitCommitMessage)
	app.Route("/sessions/:id/project/git/fetch").POST(s.fetchProjectGit)
	app.Route("/sessions/:id/project/git/pull").POST(s.pullProjectGit)
	app.Route("/sessions/:id/project/git/push").POST(s.pushProjectGit)
	app.Route("/sessions/:id/project/git/sync").POST(s.syncProjectGit)
	app.Route("/sessions/:id/project/git/publish").POST(s.publishProjectGit)
	app.Route("/sessions/:id/project/git/branches").GET(s.listProjectGitBranches).POST(s.createProjectGitBranch)
	app.Route("/sessions/:id/project/git/branches/switch").POST(s.switchProjectGitBranch)
	app.Route("/sessions/:id/project/git/branches/rename").POST(s.renameProjectGitBranch)
	app.Route("/sessions/:id/project/git/branches/delete").POST(s.deleteProjectGitBranch)
	app.Route("/sessions/:id/project/git/merge").POST(s.mergeProjectGit)
	app.Route("/sessions/:id/project/git/merge/abort").POST(s.abortProjectGitMerge)
	app.Route("/sessions/:id/project/git/conflicts/resolve").POST(s.resolveProjectGitConflicts)
	app.Route("/sessions/:id/project/resources/:rootID/*path").GET(s.getProjectResource)
	app.Route("/projects").GET(s.listProjects).POST(s.createProject)
	app.Route("/projects/:id/merge").POST(s.mergeProject)
	app.Route("/projects/:id").GET(s.getProject).PATCH(s.patchProject).DELETE(s.deleteProject)
	app.Route("/settings").GET(s.getSettings).PUT(s.putSettings).DELETE(s.resetSettings)
	app.Route("/settings/audio").GET(s.getAudioConfig).PUT(s.putAudioConfig).DELETE(s.resetAudioConfig)
	app.Route("/settings/audio/runtime").GET(s.getAudioRuntime)
	app.Route("/settings/audio/runtime/install").POST(s.startAudioRuntimeInstall)
	app.Route("/settings/audio/runtime/cancel").POST(s.cancelAudioRuntimeInstall)
	app.Route("/settings/user-prompt").GET(s.getUserPrompt).PUT(s.putUserPrompt)
	app.Route("/providers").GET(s.listProviders).POST(s.createProvider)
	app.Route("/providers/models").POST(s.probeProviderModels)
	app.Route("/providers/:name").GET(s.getProvider).PATCH(s.patchProvider).DELETE(s.deleteProvider)
	app.Route("/providers/:name/models").GET(s.listProviderModels)
	app.Route("/providers/:name/sync").POST(s.syncProviderModels)
	app.Route("/tools/builtin").GET(s.listBuiltinTools)
	app.Route("/tools/command-shell").GET(s.getCommandShell)
	app.Route("/tools/web").GET(s.getWebTools).PATCH(s.patchWebTools).PUT(s.patchWebTools)
	app.Route("/desktop/about").GET(s.desktopAbout)
	app.Route("/desktop/local-agent-catalog").GET(s.localAgentCatalog)
	app.Route("/desktop/agents").GET(s.agentProfiles).POST(s.agentProfiles)
	app.Route("/desktop/agents/:id").PATCH(s.agentProfiles).DELETE(s.agentProfiles)
	app.Route("/desktop/agent-test").POST(s.testAgent)
	app.Route("/desktop/acp-catalog").GET(s.acpCatalog)
	app.Route("/desktop/acp-quota").GET(s.acpQuota)
	app.Route("/desktop/local-agent-quota").GET(s.localAgentQuota)
	app.Route("/desktop/codex/account").GET(s.codexStatus)
	app.Route("/desktop/codex/models").GET(s.codexModels)
	app.Route("/desktop/codex/account/:action").POST(s.codexAccountAction)
	app.Route("/desktop/save-file").POST(s.desktopSaveFile)
	app.Route("/desktop/reveal-file").POST(s.desktopRevealFile)
	app.Route("/mcp/browser-sessions").GET(s.listBrowserMCPSessions)
	app.Route("/skills").GET(s.listSkills)
	app.Route("/skills/:id").DELETE(s.deleteSkill)
	app.Route("/skill-assets/*path").GET(s.getSkillAsset)
	app.Route("/plugins").GET(s.listPlugins)
	app.Route("/plugins/sources").GET(s.listPluginSources).POST(s.addPluginSource)
	app.Route("/plugins/sources/:sourceID").DELETE(s.removePluginSource)
	app.Route("/plugins/install").POST(s.installPlugin)
	app.Route("/plugins/mcp").POST(s.importMCPPlugins)
	app.Route("/plugins/:id/enabled").PUT(s.putPluginEnabled)
	app.Route("/plugins/:id/connection-bindings").GET(s.getPluginConnectionBindings).PATCH(s.patchPluginConnectionBindings)
	app.Route("/plugins/:id/mcp-config").GET(s.getMCPPluginConfig).PUT(s.putMCPPluginConfig)
	app.Route("/plugins/:id/mcp-overrides/:endpoint").GET(s.getPluginMCPOverride).PUT(s.putPluginMCPOverride).DELETE(s.deletePluginMCPOverride)
	app.Route("/plugins/:id/mcp").GET(s.getPluginMCPStatus)
	app.Route("/plugins/:id").DELETE(s.deletePlugin)
	app.Route("/plugin-assets/*path").GET(s.getPluginAsset)
	app.Route("/plugin-skills/*path").GET(s.getPluginSkill)
	app.Route("/plugin-connections").GET(s.listPluginConnections)
	app.Route("/plugin-connections/:id/login").POST(s.loginPluginConnection)
	app.Route("/plugin-connections/:id").GET(s.getPluginConnection).PUT(s.putPluginConnection).DELETE(s.deletePluginConnection)
	app.Route("/plugin-oauth/start").POST(s.startPluginOAuth)
	app.Route("/plugin-oauth/complete").POST(s.completePluginOAuth)
	public.Route("/oauth/callback/:provider").GET(s.pluginOAuthCallback)
	public.Route("/desktop/health").GET(desktopHealth(token))
	app.Route("/usage/daily").GET(s.getDailyUsage)
	authed := withAuth(token, app)
	debugMCPAuthed := withAuth(token, http.HandlerFunc(s.serveDebugMCP))
	var mcpAuthed http.Handler
	if s.browserMCP != nil {
		mcpAuthed = withAuth(token, s.browserMCP)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/local-agent-mcp" {
			s.serveLocalAgentMCP(w, r)
			return
		}
		if r.URL.Path == "/mcp" {
			debugMCPAuthed.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/mcp/ws" && mcpAuthed != nil {
			mcpAuthed.ServeHTTP(w, r)
			return
		}
		if isPublicOAuthPath(r.URL.Path) {
			public.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/desktop/health" {
			public.ServeHTTP(w, r)
			return
		}
		for _, prefix := range apiPrefixes {
			if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
				authed.ServeHTTP(w, r)
				return
			}
		}
		if static == nil {
			http.NotFound(w, r)
			return
		}
		static.ServeHTTP(w, r)
	})
	return withCORS(handler)
}

func withAuth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if validBearerToken(r, token) {
			source := "desktop"
			if r.Header.Get(engine.RequestSourceHeader) != "" {
				source = "remote"
			}
			r = r.WithContext(engine.WithRequestSource(r.Context(), source))
			runtimeID := strings.TrimSpace(r.Header.Get(plugin.RuntimeIDHeader))
			if runtimeID != "" {
				r = r.WithContext(plugin.WithRuntimeID(r.Context(), runtimeID))
			}
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	})
}

func validBearerToken(r *http.Request, daemonToken string) bool {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == r.Header.Get("Authorization") {
		token = ""
	}
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(daemonToken)) == 1
}

func isPublicOAuthPath(path string) bool {
	return strings.HasPrefix(path, "/oauth/callback/")
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/"
}

type createSessionReq struct {
	CodexAccountID  string                `json:"codexAccountID,omitempty"`
	ApprovalModel   *store.ApprovalModel  `json:"approvalModel,omitempty"`
	ExecutionModel  *store.ExecutionModel `json:"executionModel,omitempty"`
	ApprovalMode    store.ApprovalMode    `json:"approvalMode"`
	ClientRequestID *string               `json:"clientRequestID"`
	ExternalAgent   bool                  `json:"externalAgent"`
	Title           string                `json:"title"`
	Provider        string                `json:"provider"`
	Model           string                `json:"model"`
	ProjectID       string                `json:"projectID"`
}

// The paired gateway sets "relay" only for a session mode selection. The
// request remains remote for every other check, including the AI reviewer.
func canSetSessionApproval(r *http.Request, reviewer *store.ApprovalModel) bool {
	return engine.IsDesktopRequest(r.Context()) || (reviewer == nil && r.Header.Get(engine.RequestSourceHeader) == "relay")
}

func (s *Server) createSession(c *cart.Context) error {
	var req createSessionReq
	// body 可为空(EOF);非空但坏 JSON 必须拒绝,否则会静默建出空会话。
	if err := decode(c, &req); err != nil && !errors.Is(err, io.EOF) {
		return badRequest(c, "invalid json body")
	}
	if (req.ApprovalMode != "" || req.ApprovalModel != nil) && !canSetSessionApproval(c.Request, req.ApprovalModel) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "approval_mode_desktop_required"})
		return nil
	}
	req.Provider = strings.TrimSpace(req.Provider)
	ctx := c.Request.Context()
	if s.remoteAgentDenied(ctx, req.Provider) || req.ExecutionModel != nil && s.remoteAgentDenied(ctx, req.ExecutionModel.Provider) {
		return badRequest(c, "unsupported local agent")
	}
	req.Model = strings.TrimSpace(req.Model)
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	if req.ExternalAgent && (req.Provider != "" || req.Model != "" || req.ExecutionModel != nil) {
		return badRequest(c, "external agent session must start without a local model")
	}
	if !req.ExternalAgent && (req.Provider == "" || req.Model == "") {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "no_model"})
		return nil
	}
	if req.ClientRequestID != nil {
		key := *req.ClientRequestID
		if len(key) == 0 || len(key) > 200 || strings.IndexFunc(key, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) >= 0 {
			return badRequest(c, "invalid_client_request_id")
		}
	}
	if err := s.bindCodexAccounts(req.Provider, &req.CodexAccountID, req.ExecutionModel, req.ApprovalModel); err != nil {
		return codexGrantFailure(c, err)
	}
	sess := &store.Session{ID: store.NewSessionID(), Title: req.Title, Provider: req.Provider, CodexAccountID: req.CodexAccountID, Model: req.Model, ProjectID: req.ProjectID, ApprovalMode: req.ApprovalMode, ApprovalModel: req.ApprovalModel, ExecutionModel: req.ExecutionModel}
	var err error
	if req.ClientRequestID != nil {
		sess, err = s.store.CreateSessionOnce(c.Request.Context(), *req.ClientRequestID, sess)
	} else {
		err = s.store.CreateSession(c.Request.Context(), sess)
	}
	if err != nil {
		return s.fail(c, err)
	}
	s.enrichSessionProcesses(sess)
	c.JSON(http.StatusCreated, sess)
	return nil
}

type createProjectReq struct {
	ClientRequestID *string  `json:"clientRequestID"`
	Name            string   `json:"name"`
	RootDirs        []string `json:"rootDirs"`
}

func (s *Server) createProject(c *cart.Context) error {
	var req createProjectReq
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return badRequest(c, "invalid json body")
	}
	project := &store.Project{
		ID:       store.NewID("proj"),
		Name:     req.Name,
		RootDirs: req.RootDirs,
	}
	var keys []string
	if req.ClientRequestID != nil {
		keys = []string{*req.ClientRequestID}
	}
	if err := s.store.CreateProject(c.Request.Context(), project, keys...); err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusCreated, project)
	return nil
}

func (s *Server) listProjects(c *cart.Context) error {
	projects, err := s.store.ListProjects(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"projects": projects})
	return nil
}

func (s *Server) getProject(c *cart.Context) error {
	id, _ := c.Param("id")
	project, err := s.store.GetProject(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, project)
	return nil
}

func (s *Server) patchProject(c *cart.Context) error {
	id, _ := c.Param("id")
	var upd store.ProjectUpdate
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&upd); err != nil {
		return badRequest(c, "invalid json body")
	}
	project, err := s.store.UpdateProject(c.Request.Context(), id, upd)
	if err != nil {
		return s.fail(c, err)
	}
	if upd.RootDirs != nil {
		cleanupErr := s.engine.RevokeProjectCommandApprovals(id)
		if err := s.revokeProjectBrowserFileAccess(c.Request.Context(), project.ID); err != nil {
			return s.browserError(c, err)
		}
		if cleanupErr != nil {
			return s.fail(c, cleanupErr)
		}
	}
	c.JSON(http.StatusOK, project)
	return nil
}

type mergeProjectReq struct {
	ClientRequestID         *string    `json:"clientRequestID"`
	ExpectedTargetUpdatedAt *time.Time `json:"expectedTargetUpdatedAt"`
	ExpectedSourceUpdatedAt *time.Time `json:"expectedSourceUpdatedAt"`
	SourceProjectID         string     `json:"sourceProjectID"`
	Name                    string     `json:"name"`
	RootDirs                []string   `json:"rootDirs"`
}

func (s *Server) mergeProject(c *cart.Context) error {
	targetID, _ := c.Param("id")
	var req mergeProjectReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	req.SourceProjectID = strings.TrimSpace(req.SourceProjectID)
	if req.SourceProjectID == "" {
		return badRequest(c, "source project id is required")
	}
	targetSessionIDs, err := s.projectSessionIDs(c.Request.Context(), targetID)
	if err != nil {
		return s.fail(c, err)
	}
	sourceSessionIDs, err := s.projectSessionIDs(c.Request.Context(), req.SourceProjectID)
	if err != nil {
		return s.fail(c, err)
	}
	if req.ClientRequestID != nil && *req.ClientRequestID == "" {
		return badRequest(c, "invalid_project")
	}
	option := store.ProjectMergeOptions{ExpectedTargetUpdatedAt: req.ExpectedTargetUpdatedAt, ExpectedSourceUpdatedAt: req.ExpectedSourceUpdatedAt}
	if req.ClientRequestID != nil {
		option.ClientRequestID = *req.ClientRequestID
	}
	name := req.Name
	rootDirs := req.RootDirs
	project, err := s.store.MergeProjects(c.Request.Context(), targetID, req.SourceProjectID, store.ProjectUpdate{
		Name:     &name,
		RootDirs: &rootDirs,
	}, option)
	if err != nil {
		return s.fail(c, err)
	}
	seenSessionIDs := make(map[string]bool, len(targetSessionIDs)+len(sourceSessionIDs))
	cleanupErr := errors.Join(s.engine.RevokeProjectCommandApprovals(targetID), s.engine.RevokeProjectCommandApprovals(req.SourceProjectID))
	for _, sessionID := range append(targetSessionIDs, sourceSessionIDs...) {
		if seenSessionIDs[sessionID] {
			continue
		}
		seenSessionIDs[sessionID] = true
		if err := s.revokeBrowserFileAccess(c.Request.Context(), sessionID); err != nil {
			return s.browserError(c, err)
		}
	}
	if cleanupErr != nil {
		return s.fail(c, cleanupErr)
	}
	c.JSON(http.StatusOK, project)
	return nil
}

func (s *Server) deleteProject(c *cart.Context) error {
	id, _ := c.Param("id")
	sessionIDs, err := s.projectSessionIDs(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	for _, sessionID := range sessionIDs {
		if err := s.revokeBrowserFileAccess(c.Request.Context(), sessionID); err != nil {
			return s.browserError(c, err)
		}
	}
	if err := s.store.DeleteProject(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	cleanupErr := s.engine.RevokeProjectCommandApprovals(id)
	for _, sessionID := range sessionIDs {
		if err := s.revokeBrowserFileAccess(c.Request.Context(), sessionID); err != nil {
			return s.browserError(c, err)
		}
	}
	if cleanupErr != nil {
		return s.fail(c, cleanupErr)
	}
	c.String(http.StatusNoContent, "")
	return nil
}

func (s *Server) projectSessionIDs(ctx context.Context, projectID string) ([]string, error) {
	sessions, err := s.store.ListSessions(ctx, store.SessionListOptions{Scope: store.SessionListAll})
	if err != nil {
		return nil, err
	}
	projectID = strings.TrimSpace(projectID)
	out := make([]string, 0)
	for _, session := range sessions {
		if session != nil && session.ArchivedAt == nil && strings.TrimSpace(session.ProjectID) == projectID {
			out = append(out, session.ID)
		}
	}
	return out, nil
}

func (s *Server) revokeProjectBrowserFileAccess(ctx context.Context, projectID string) error {
	sessionIDs, err := s.projectSessionIDs(ctx, projectID)
	if err != nil {
		return err
	}
	for _, sessionID := range sessionIDs {
		if err := s.revokeBrowserFileAccess(ctx, sessionID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) listSessions(c *cart.Context) error {
	options := store.SessionListOptions{Scope: store.SessionListActive}
	switch scope := strings.TrimSpace(c.Request.URL.Query().Get("scope")); scope {
	case "", string(store.SessionListActive):
	case string(store.SessionListArchived):
		options.Scope = store.SessionListArchived
	default:
		return badRequest(c, "invalid session scope")
	}
	options.Query = strings.TrimSpace(c.Request.URL.Query().Get("query"))
	sessions, err := s.store.ListSessions(c.Request.Context(), options)
	if err != nil {
		return s.fail(c, err)
	}
	if err := s.enrichAssistantTaskSources(c.Request.Context(), sessions); err != nil {
		return s.fail(c, err)
	}
	for _, session := range sessions {
		s.enrichSessionProcesses(session)
	}
	c.JSON(http.StatusOK, map[string]any{"sessions": sessions})
	return nil
}

func (s *Server) getSession(c *cart.Context) error {
	id, _ := c.Param("id")
	sess, err := s.store.GetSession(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	if err := s.enrichAssistantTaskSources(c.Request.Context(), []*store.Session{sess}); err != nil {
		return s.fail(c, err)
	}
	s.enrichSessionProcesses(sess)
	c.JSON(http.StatusOK, sess)
	return nil
}

func (s *Server) getSessionUsage(c *cart.Context) error {
	id, _ := c.Param("id")
	usage, err := s.engine.SessionUsage(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, usage)
	return nil
}

func (s *Server) patchSession(c *cart.Context) error {
	id, _ := c.Param("id")
	var upd store.SessionUpdate
	if err := decode(c, &upd); err != nil {
		return badRequest(c, "invalid json body")
	}
	if (upd.ApprovalMode != nil || upd.ApprovalModel != nil) && !canSetSessionApproval(c.Request, upd.ApprovalModel) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "approval_mode_desktop_required"})
		return nil
	}
	if m := upd.ExecutionModel; m != nil && isRemoteLocalAgent(c.Request.Context(), m.Provider) {
		if !s.engine.SupportsRemoteLocalAgent(strings.TrimSpace(m.Provider)) {
			return badRequest(c, "unsupported local agent")
		}
		if err := s.engine.CheckLocalAgentConversation(engine.AllowRemoteConversation(c.Request.Context()), id); err != nil {
			return s.fail(c, err)
		}
	}
	if upd.Provider != nil {
		provider := strings.TrimSpace(*upd.Provider)
		if provider == "" {
			return badRequest(c, "provider is required")
		}
		if ctx := c.Request.Context(); isRemoteLocalAgent(ctx, provider) {
			if !s.engine.SupportsRemoteLocalAgent(provider) {
				return badRequest(c, "unsupported local agent")
			}
			if err := s.engine.CheckLocalAgentConversation(engine.AllowRemoteConversation(ctx), id); err != nil {
				return s.fail(c, err)
			}
		}
		upd.Provider = &provider
	}
	provider := ""
	if upd.Provider != nil {
		provider = *upd.Provider
	}
	if upd.CodexAccountID != nil && (provider != codexaccount.Provider || *upd.CodexAccountID == "") {
		return badRequest(c, "invalid Codex model selection")
	}
	if err := s.bindCodexAccounts(provider, upd.CodexAccountID, upd.ExecutionModel, upd.ApprovalModel); err != nil {
		return codexGrantFailure(c, err)
	}
	if upd.CodexAccountID != nil {
		if _, err := s.engine.CheckCodexChildDispatch(c.Request.Context(), id, *upd.CodexAccountID); err != nil {
			return s.fail(c, err)
		}
	}
	if upd.Model != nil {
		model := strings.TrimSpace(*upd.Model)
		if model == "" {
			return badRequest(c, "model is required")
		}
		upd.Model = &model
	}
	if upd.ProjectID != nil {
		projectID := strings.TrimSpace(*upd.ProjectID)
		upd.ProjectID = &projectID
	}
	projectChanged := false
	if upd.ProjectID != nil {
		before, err := s.store.GetSession(c.Request.Context(), id)
		if err != nil {
			return s.fail(c, err)
		}
		projectChanged = before.ProjectID != *upd.ProjectID
	}
	sess, err := s.store.UpdateSession(c.Request.Context(), id, upd)
	if err != nil {
		return s.fail(c, err)
	}
	if upd.ApprovalMode != nil {
		s.engine.InvalidateSessionCommandApprovals(id)
		children, err := s.store.ListChildSessions(c.Request.Context(), id)
		if err != nil {
			return s.fail(c, err)
		}
		for _, child := range children {
			s.engine.InvalidateSessionCommandApprovals(child.ID)
		}
		s.hub.Publish(event.Event{Kind: event.SessionApprovalChanged, SessionID: id})
	}
	if projectChanged || (upd.ActiveMode != nil && *upd.ActiveMode != store.ModeCode) {
		s.engine.RevokeCommandApprovals(id)
	}
	if upd.ProjectID != nil {
		if err := s.revokeBrowserFileAccess(c.Request.Context(), id); err != nil {
			return s.browserError(c, err)
		}
	}
	if err := s.enrichAssistantTaskSources(c.Request.Context(), []*store.Session{sess}); err != nil {
		return s.fail(c, err)
	}
	s.enrichSessionProcesses(sess)
	c.JSON(http.StatusOK, sess)
	return nil
}

func (s *Server) unloadSessionPlugin(c *cart.Context) error {
	id, _ := c.Param("id")
	pluginID, _ := c.Param("pluginID")
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return badRequest(c, "app id is required")
	}
	sess, err := s.store.GetSession(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	loaded := make([]string, 0, len(sess.LoadedPluginIDs))
	for _, loadedID := range sess.LoadedPluginIDs {
		if loadedID != pluginID {
			loaded = append(loaded, loadedID)
		}
	}
	if len(loaded) != len(sess.LoadedPluginIDs) {
		sess, err = s.store.UpdateSession(c.Request.Context(), id, store.SessionUpdate{LoadedPluginIDs: &loaded})
		if err != nil {
			return s.fail(c, err)
		}
	}
	if err := s.enrichAssistantTaskSources(c.Request.Context(), []*store.Session{sess}); err != nil {
		return s.fail(c, err)
	}
	s.enrichSessionProcesses(sess)
	c.JSON(http.StatusOK, sess)
	return nil
}

func (s *Server) deleteSession(c *cart.Context) error {
	id, _ := c.Param("id")
	if err := s.purgeSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	c.String(http.StatusNoContent, "")
	return nil
}

func (s *Server) archiveSession(c *cart.Context) error {
	id, _ := c.Param("id")
	unlock, err := s.lockSessionLifecycle(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	defer unlock()
	// Archive first closes admission and cancels queued inputs atomically. A
	// finishing turn therefore cannot promote another input while cleanup runs.
	// The store accepts an existing archive so a cancelled request can retry
	// joining work and releasing resources under the same lifecycle lock.
	session, err := s.store.ArchiveSession(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	// Queued assignments are already cancelled, even if joining work fails.
	// An idle target has no finishing turn to notify their source conversations.
	defer s.engine.AssignedWorkChanged()
	children, err := s.cancelSessionWork(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	s.releaseSessionResources(c.Request.Context(), id, false)
	for _, child := range children {
		s.releaseSessionResources(c.Request.Context(), child.ID, false)
	}
	c.JSON(http.StatusOK, session)
	return nil
}

func (s *Server) restoreSession(c *cart.Context) error {
	id, _ := c.Param("id")
	unlock, err := s.lockSessionLifecycle(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	defer unlock()
	session, err := s.store.RestoreSession(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	s.enrichSessionProcesses(session)
	c.JSON(http.StatusOK, session)
	return nil
}

func (s *Server) purgeSession(ctx context.Context, id string) error {
	return s.purgeSessionWith(ctx, id, s.store.PrepareSessionDeletion, s.store.DeleteSession)
}

func (s *Server) purgeSessionWith(ctx context.Context, id string, prepare, remove func(context.Context, string) error) error {
	unlock, err := s.lockSessionLifecycle(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	// A child can be deleted independently. Close its admission too, while
	// keeping the public archive operation scoped to complete session groups.
	if err := prepare(ctx, id); err != nil {
		return err
	}
	children, err := s.cancelSessionWork(ctx, id)
	if err != nil {
		return err
	}
	if err := remove(ctx, id); err != nil {
		return err
	}
	s.attachmentMu.Lock()
	defer s.attachmentMu.Unlock()
	svc := attachment.NewService(s.home)
	cleanupErr := svc.DeleteSession(id)
	s.releaseSessionResources(ctx, id, true)
	for _, child := range children {
		s.releaseSessionResources(ctx, child.ID, true)
		cleanupErr = errors.Join(cleanupErr, svc.DeleteSession(child.ID))
	}
	s.engine.NotifyAgyCleanup()
	if cleanupErr != nil {
		slog.Warn("remove session attachments failed; janitor will retry", "sessionID", id, "err", cleanupErr)
	}
	return cleanupErr
}

func (s *Server) cancelSessionWork(ctx context.Context, id string) ([]*store.Session, error) {
	// Admission is already closed. Cancel the entire group before joining any
	// member, so a child blocked on a tool cannot survive resource cleanup.
	if err := s.engine.Cancel(id); err != nil && !errors.Is(err, engine.ErrNoRunningTurn) {
		return nil, err
	}
	children, err := s.store.ListChildSessions(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.engine.WaitSession(ctx, id); err != nil {
		return nil, err
	}
	for _, child := range children {
		if err := s.engine.WaitSession(ctx, child.ID); err != nil {
			return nil, err
		}
	}
	return children, nil
}

func (s *Server) releaseSessionResources(ctx context.Context, id string, removeScratch bool) {
	s.engine.ReleaseSessionResources(id)
	if removeScratch {
		if err := home.RemoveSessionWorkspace(s.home, id); err != nil {
			slog.Warn("remove session workspace failed", "sessionID", id, "err", err)
		}
		if err := home.RemoveSessionArtifacts(s.home, id); err != nil {
			slog.Warn("remove session artifacts failed", "sessionID", id, "err", err)
		}
		if err := home.RemoveMCPScreenshots(s.home, id); err != nil {
			slog.Warn("remove MCP screenshots failed", "sessionID", id, "err", err)
		}
	}
	if s.voice != nil {
		s.voice.ReleaseSession(id)
	}
	if s.browser != nil {
		_ = s.browser.ReleaseSession(ctx, id)
	}
}

const (
	archiveRetention       = 30 * 24 * time.Hour
	archiveCleanupInterval = time.Hour
)

func (s *Server) RunArchiveJanitor(ctx context.Context) {
	cleanup := func() {
		if err := s.purgeExpiredSessionArchives(ctx, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("purge expired session archives failed", "err", err)
		}
		if err := s.purgeExpiredStudioArchives(ctx, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("purge expired studio archives failed", "err", err)
		}
		if err := s.reclaimOrphanAttachments(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("reclaim orphan attachments failed", "err", err)
		}
	}
	cleanup()
	ticker := time.NewTicker(archiveCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}

func (s *Server) purgeExpiredSessionArchives(ctx context.Context, now time.Time) error {
	ids, err := s.store.ListExpiredArchivedSessionIDs(ctx, now.Add(-archiveRetention))
	if err != nil {
		return err
	}
	var purgeErr error
	for _, id := range ids {
		if err := s.purgeSession(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			purgeErr = errors.Join(purgeErr, fmt.Errorf("purge session %s: %w", id, err))
		}
	}
	return purgeErr
}

type submitReq struct {
	ClientMessageID string              `json:"clientMessageID"`
	Text            string              `json:"text"`
	Parts           []store.ContentPart `json:"parts,omitempty"`
	Kind            string              `json:"kind,omitempty"`
	ReasoningEffort string              `json:"reasoningEffort,omitempty"`
}

func (s *Server) submit(c *cart.Context) error {
	id, _ := c.Param("id")
	var req submitReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	parts := store.NormalizeContentParts(req.Parts)
	if req.Kind != "system" {
		parts = store.UserInputParts(req.Text, req.Parts)
		attachments, err := s.normalizeSubmitAttachments(c.Request.Context(), id, store.AttachmentsFromParts(parts))
		if errors.Is(err, errAttachmentHomeUnavailable) {
			c.JSON(http.StatusInternalServerError, map[string]string{"error": "attachment_home_unavailable"})
			return nil
		}
		if errors.Is(err, errInvalidAttachment) {
			return badRequest(c, "invalid attachments")
		}
		if err != nil {
			return s.fail(c, err)
		}
		parts = store.UserInputPartsWithAttachments(req.Text, parts, attachments)
	}
	res, err := s.engine.Submit(engine.AllowRemoteConversation(c.Request.Context()), engine.SubmitInput{
		SessionID:       id,
		ClientMessageID: req.ClientMessageID,
		Text:            req.Text,
		Parts:           parts,
		Kind:            req.Kind,
		ReasoningEffort: req.ReasoningEffort,
	})
	switch {
	case errors.Is(err, engine.ErrEmptyInput):
		return badRequest(c, "parts and clientMessageID are required")
	case errors.Is(err, engine.ErrTurnRunning):
		c.JSON(http.StatusConflict, map[string]string{"error": "turn_running"})
		return nil
	case errors.Is(err, engine.ErrNoModel):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "no_model"})
		return nil
	case errors.Is(err, engine.ErrProviderConfig):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "provider_config"})
		return nil
	case err != nil:
		return s.fail(c, err)
	}
	if res.Duplicate {
		c.JSON(http.StatusOK, res)
		return nil
	}
	c.JSON(http.StatusAccepted, res)
	return nil
}

func (s *Server) steerTurn(c *cart.Context) error {
	id, _ := c.Param("id")
	turnID, _ := c.Param("turnID")
	var req submitReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	parts := store.UserInputParts(req.Text, req.Parts)
	attachments, err := s.normalizeSubmitAttachments(c.Request.Context(), id, store.AttachmentsFromParts(parts))
	if errors.Is(err, errAttachmentHomeUnavailable) {
		c.JSON(http.StatusInternalServerError, map[string]string{"error": "attachment_home_unavailable"})
		return nil
	}
	if errors.Is(err, errInvalidAttachment) {
		return badRequest(c, "invalid attachments")
	}
	if err != nil {
		return s.fail(c, err)
	}
	parts = store.UserInputPartsWithAttachments(req.Text, parts, attachments)
	res, err := s.engine.Steer(engine.AllowRemoteConversation(c.Request.Context()), engine.SteerInput{
		SessionID:       id,
		TurnID:          turnID,
		ClientMessageID: req.ClientMessageID,
		Text:            req.Text,
		Parts:           parts,
	})
	switch {
	case errors.Is(err, engine.ErrEmptyInput):
		return badRequest(c, "parts and clientMessageID are required")
	case errors.Is(err, engine.ErrTurnNotActive):
		c.JSON(http.StatusConflict, map[string]string{"error": "turn_not_active"})
		return nil
	case err != nil:
		return s.fail(c, err)
	}
	if res.Duplicate {
		c.JSON(http.StatusOK, res)
		return nil
	}
	c.JSON(http.StatusAccepted, res)
	return nil
}

func (s *Server) listQueuedInputs(c *cart.Context) error {
	id, _ := c.Param("id")
	inputs, err := s.store.ListQueuedInputs(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, queuedInputsResponse(c.Request.Context(), inputs))
	return nil
}

type patchQueuedInputReq struct {
	Text   *string              `json:"text"`
	Status *string              `json:"status"`
	Parts  *[]store.ContentPart `json:"parts"`
}

func (s *Server) patchQueuedInput(c *cart.Context) error {
	id, _ := c.Param("id")
	clientMessageID, _ := c.Param("clientMessageID")
	var req patchQueuedInputReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	var text *string
	if req.Text != nil {
		next := strings.TrimSpace(*req.Text)
		if next == "" && (req.Parts == nil || len(store.NormalizeContentParts(*req.Parts)) == 0) {
			return badRequest(c, "text is required")
		}
		text = &next
	}
	if req.Parts != nil {
		if text == nil {
			return badRequest(c, "text is required with parts")
		}
		parts := store.UserInputParts(*text, *req.Parts)
		attachments, err := s.normalizeSubmitAttachments(c.Request.Context(), id, store.AttachmentsFromParts(parts))
		if errors.Is(err, errInvalidAttachment) {
			return badRequest(c, "invalid attachments")
		}
		if err != nil {
			return s.fail(c, err)
		}
		parts = store.UserInputPartsWithAttachments(*text, parts, attachments)
		req.Parts = &parts
	}
	var status *store.QueuedInputStatus
	if req.Status != nil {
		next := store.QueuedInputStatus(strings.TrimSpace(*req.Status))
		switch next {
		case store.QueuedInputQueued, store.QueuedInputEditing, store.QueuedInputCancelled:
			status = &next
		default:
			return badRequest(c, "invalid status")
		}
	}
	if text == nil && status == nil {
		return badRequest(c, "text or status is required")
	}
	ctx := c.Request.Context()
	cancelOnly := text == nil && status != nil && *status == store.QueuedInputCancelled
	if !engine.IsDesktopRequest(ctx) && !cancelOnly {
		_, queued, err := s.store.LookupSubmission(ctx, id, clientMessageID)
		if err != nil {
			return s.fail(c, err)
		}
		if queued != nil && acp.IsProvider(queued.Provider) {
			if !s.engine.SupportsRemoteLocalAgent(queued.Provider) {
				return badRequest(c, "unsupported local agent")
			}
			if err := s.engine.CheckLocalAgentConversation(engine.AllowRemoteConversation(ctx), id); err != nil {
				return s.fail(c, err)
			}
		}
	}
	res, err := s.store.UpdateQueuedInput(ctx, store.UpdateQueuedInputInput{
		SessionID:       id,
		ClientMessageID: clientMessageID,
		Text:            text,
		Parts:           req.Parts,
		Status:          status,
	})
	if err != nil {
		return s.fail(c, err)
	}
	if res.Input != nil && (res.Input.Status == store.QueuedInputQueued || res.Input.Status == store.QueuedInputCancelled) {
		s.engine.TryDrainQueued(id)
		s.engine.AssignedWorkChanged()
	}
	c.JSON(http.StatusOK, queuedInputResponse(c.Request.Context(), res.Input))
	return nil
}

type steerQueuedInputReq struct {
	TurnID string `json:"turnID"`
}

func (s *Server) steerQueuedInput(c *cart.Context) error {
	id, _ := c.Param("id")
	clientMessageID, _ := c.Param("clientMessageID")
	var req steerQueuedInputReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	req.TurnID = strings.TrimSpace(req.TurnID)
	if req.TurnID == "" {
		return badRequest(c, "turnID is required")
	}
	res, err := s.engine.SteerQueuedInput(engine.AllowRemoteConversation(c.Request.Context()), id, req.TurnID, clientMessageID)
	switch {
	case errors.Is(err, engine.ErrEmptyInput):
		return badRequest(c, "turnID and clientMessageID are required")
	case errors.Is(err, engine.ErrTurnNotActive):
		c.JSON(http.StatusConflict, map[string]string{"error": "turn_not_active"})
		return nil
	case errors.Is(err, store.ErrQueueBlocked):
		c.JSON(http.StatusConflict, map[string]string{"error": "queued_input_editing"})
		return nil
	case err != nil:
		return s.fail(c, err)
	}
	if res.Duplicate {
		c.JSON(http.StatusOK, res)
		return nil
	}
	c.JSON(http.StatusAccepted, res)
	return nil
}

func (s *Server) cancel(c *cart.Context) error {
	id, _ := c.Param("id")
	if _, err := s.store.GetSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	if err := s.engine.Cancel(id); err != nil {
		c.JSON(http.StatusConflict, map[string]string{"error": "no_running_turn"})
		return nil
	}
	c.JSON(http.StatusAccepted, map[string]string{"status": "cancelling"})
	return nil
}

type compactReq struct {
	Hint            string `json:"hint"`
	ClientMessageID string `json:"clientMessageID"`
}

func (s *Server) compactSession(c *cart.Context) error {
	id, _ := c.Param("id")
	var req compactReq
	if err := decode(c, &req); err != nil && !errors.Is(err, io.EOF) {
		return badRequest(c, "invalid json body")
	}
	res, err := s.engine.Compact(c.Request.Context(), engine.CompactInput{
		SessionID:       id,
		Hint:            req.Hint,
		ClientMessageID: req.ClientMessageID,
	})
	switch {
	case errors.Is(err, engine.ErrTurnRunning):
		c.JSON(http.StatusConflict, map[string]string{"error": "turn_running"})
		return nil
	case errors.Is(err, engine.ErrCompactRunning):
		c.JSON(http.StatusConflict, map[string]string{"error": "compact_running"})
		return nil
	case errors.Is(err, engine.ErrCompactEmpty):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "compact_empty"})
		return nil
	case errors.Is(err, store.ErrHistoryChanged):
		c.JSON(http.StatusConflict, map[string]string{"error": "compact_history_changed"})
		return nil
	case errors.Is(err, engine.ErrCompactNotReduced):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "compact_not_reduced"})
		return nil
	case errors.Is(err, engine.ErrCompactIncomplete):
		c.JSON(http.StatusBadGateway, map[string]string{"error": "compact_incomplete", "detail": err.Error()})
		return nil
	case errors.Is(err, engine.ErrCompactSummaryEmpty):
		c.JSON(http.StatusBadGateway, map[string]string{"error": "compact_summary_empty"})
		return nil
	case errors.Is(err, engine.ErrContextBudget):
		c.JSON(http.StatusRequestEntityTooLarge, map[string]string{"error": "context_budget_exceeded", "detail": err.Error()})
		return nil
	case errors.Is(err, engine.ErrNoModel):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "no_model"})
		return nil
	case errors.Is(err, engine.ErrProviderConfig):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "provider_config"})
		return nil
	case err != nil:
		return s.fail(c, err)
	}
	c.JSON(http.StatusAccepted, res)
	return nil
}

type approveApprovalReq struct {
	OptionID    string   `json:"optionID"`
	Scope       string   `json:"scope"`
	ProjectDirs []string `json:"projectDirs"`
}

func (s *Server) commandApprovals(c *cart.Context) error {
	id, _ := c.Param("id")
	if _, err := s.store.GetSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, s.engine.CommandApprovals(id))
	return nil
}

func (s *Server) revokeCommandApprovals(c *cart.Context) error {
	id, _ := c.Param("id")
	if _, err := s.store.GetSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	s.engine.RevokeCommandApprovals(id)
	if err := s.revokeBrowserFileAccess(c.Request.Context(), id); err != nil {
		return s.browserError(c, err)
	}
	c.JSON(http.StatusOK, s.engine.CommandApprovals(id))
	return nil
}

type approvalView struct {
	SourceTitle  string          `json:"sourceTitle,omitempty"`
	ID           string          `json:"id"`
	SessionID    string          `json:"sessionID"`
	TurnID       string          `json:"turnID"`
	CallID       string          `json:"callID,omitempty"`
	ApprovalKind string          `json:"approvalKind"`
	TargetMode   string          `json:"targetMode,omitempty"`
	Title        string          `json:"title,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	Risk         string          `json:"risk,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	CreatedAt    string          `json:"createdAt"`
}

func (s *Server) listApprovals(c *cart.Context) error {
	id, _ := c.Param("id")
	pending := s.engine.PendingApprovals(id)
	children, err := s.store.ListChildSessions(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	titles := make(map[string]string)
	for _, child := range children {
		pending = append(pending, s.engine.PendingApprovals(child.ID)...)
		titles[child.ID] = child.Title
	}
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].CreatedAt.Equal(pending[j].CreatedAt) {
			return pending[i].ID < pending[j].ID
		}
		return pending[i].CreatedAt.Before(pending[j].CreatedAt)
	})

	views := make([]approvalView, 0, len(pending))
	for _, approval := range pending {
		views = append(views, approvalView{
			SourceTitle:  titles[approval.SessionID],
			ID:           approval.ID,
			SessionID:    approval.SessionID,
			TurnID:       approval.TurnID,
			CallID:       approval.CallID,
			ApprovalKind: approval.Kind,
			TargetMode:   publicApprovalTargetMode(approval),
			Title:        approval.Title,
			Reason:       approval.Reason,
			Risk:         approval.Risk,
			Payload:      approval.Payload,
			CreatedAt:    approval.CreatedAt.Format(time.RFC3339),
		})
	}
	c.JSON(http.StatusOK, map[string]any{"approvals": views})
	return nil
}

func (s *Server) approveApproval(c *cart.Context) error {
	id, _ := c.Param("id")
	approvalID, _ := c.Param("approvalID")
	var req approveApprovalReq
	if err := decode(c, &req); err != nil && !errors.Is(err, io.EOF) {
		return badRequest(c, "invalid json body")
	}
	scope := engine.ApprovalScope(strings.TrimSpace(req.Scope))
	if scope == "" {
		scope = engine.ApprovalScopeTurn
	}
	if scope != engine.ApprovalScopeTurn && scope != engine.ApprovalScopeSession {
		return badRequest(c, "invalid approval scope")
	}
	var sess *store.Session
	var err error
	if req.OptionID != "" {
		sess, err = s.engine.ResolveLocalPermission(c.Request.Context(), id, approvalID, req.OptionID)
	} else {
		sess, err = s.engine.ApproveApprovalWithSession(c.Request.Context(), id, approvalID, scope, req.ProjectDirs)
	}
	if err != nil {
		if errors.Is(err, engine.ErrApprovalScopeUnsupported) {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "approval_scope_unsupported"})
			return nil
		}
		if errors.Is(err, engine.ErrApprovalContextChanged) {
			c.JSON(http.StatusConflict, map[string]string{"error": "approval_context_changed"})
			return nil
		}
		if errors.Is(err, engine.ErrApprovalNotFound) {
			c.JSON(http.StatusNotFound, map[string]string{"error": "not_found"})
			return nil
		}
		return s.fail(c, err)
	}
	s.enrichSessionProcesses(sess)
	c.JSON(http.StatusAccepted, map[string]any{"status": "approved", "session": sess})
	return nil
}

func publicApprovalTargetMode(approval engine.ApprovalRequest) string {
	return string(approval.TargetMode)
}

type denyApprovalReq struct {
	Reason string `json:"reason"`
}

func (s *Server) denyApproval(c *cart.Context) error {
	id, _ := c.Param("id")
	approvalID, _ := c.Param("approvalID")
	var req denyApprovalReq
	if err := decode(c, &req); err != nil && !errors.Is(err, io.EOF) {
		return badRequest(c, "invalid json body")
	}
	if err := s.engine.DenyApproval(c.Request.Context(), id, approvalID, strings.TrimSpace(req.Reason)); err != nil {
		if errors.Is(err, engine.ErrApprovalNotFound) {
			c.JSON(http.StatusNotFound, map[string]string{"error": "not_found"})
			return nil
		}
		return s.fail(c, err)
	}
	c.JSON(http.StatusAccepted, map[string]string{"status": "denied"})
	return nil
}

func (s *Server) listMessages(c *cart.Context) error {
	id, _ := c.Param("id")
	before := strings.TrimSpace(c.Request.URL.Query().Get("before"))
	limit, err := pageLimit(c.Request.URL.Query().Get("limit"))
	if err != nil {
		return badRequest(c, "invalid limit")
	}
	page, err := s.store.ListMessagesPage(c.Request.Context(), id, before, limit)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"messages": page.Messages, "hasMore": page.HasMore})
	return nil
}

// Only clients requesting this representation reconstruct an omitted text
// from the single tool result. Keep the default JSON and stored messages intact.
const compactTurnsAccept = "application/json; format=compact-turns"

type compactTurnMessage struct {
	*store.Message
	Text *string `json:"text,omitempty"`
}

type compactTurn struct {
	*store.ConversationTurn
	Messages []compactTurnMessage `json:"messages"`
}

func compactTurnForResponse(turn *store.ConversationTurn) compactTurn {
	messages := make([]compactTurnMessage, len(turn.Messages))
	for i, msg := range turn.Messages {
		messages[i] = compactTurnMessage{Message: msg, Text: &msg.Text}
		if msg.Kind == store.MessageKindToolResult && len(msg.Parts) == 1 &&
			msg.Parts[0].Type == store.ContentPartToolResult && msg.Text != "" && msg.Text == msg.Parts[0].Content {
			messages[i].Text = nil
		}
	}
	return compactTurn{ConversationTurn: turn, Messages: messages}
}

func (s *Server) listOutputTurns(c *cart.Context) error {
	id, _ := c.Param("id")
	page, err := s.store.ListOutputTurns(c.Request.Context(), id, c.Request.URL.Query().Get("before"), 5)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"turns": page.Turns, "hasMore": page.HasMore})
	return nil
}

func (s *Server) listTurns(c *cart.Context) error {
	id, _ := c.Param("id")
	before := strings.TrimSpace(c.Request.URL.Query().Get("before"))
	limit, err := pageLimit(c.Request.URL.Query().Get("limit"))
	if err != nil {
		return badRequest(c, "invalid limit")
	}
	page, err := s.store.ListTurnsPage(c.Request.Context(), id, before, limit)
	if err != nil {
		return s.fail(c, err)
	}
	for _, turn := range page.Turns {
		if err := s.linkQueuedCallTurns(c.Request.Context(), turn); err != nil {
			return s.fail(c, err)
		}
	}
	c.Response.Header().Add("Vary", "Accept")
	if c.Request.Header.Get("Accept") == compactTurnsAccept {
		turns := make([]compactTurn, len(page.Turns))
		for i, turn := range page.Turns {
			turns[i] = compactTurnForResponse(turn)
		}
		c.JSON(http.StatusOK, map[string]any{"turns": turns, "hasMore": page.HasMore})
	} else {
		c.JSON(http.StatusOK, map[string]any{"turns": page.Turns, "hasMore": page.HasMore})
	}
	return nil
}

func (s *Server) getTurn(c *cart.Context) error {
	id, _ := c.Param("id")
	turnID, _ := c.Param("turnID")
	turn, err := s.store.GetConversationTurn(c.Request.Context(), id, turnID)
	if err != nil {
		return s.fail(c, err)
	}
	if err := s.linkQueuedCallTurns(c.Request.Context(), turn); err != nil {
		return s.fail(c, err)
	}
	c.Response.Header().Add("Vary", "Accept")
	if c.Request.Header.Get("Accept") == compactTurnsAccept {
		c.JSON(http.StatusOK, compactTurnForResponse(turn))
	} else {
		c.JSON(http.StatusOK, turn)
	}
	return nil
}

func (s *Server) listTurnOutline(c *cart.Context) error {
	id, _ := c.Param("id")
	turns, err := s.store.ListTurnOutline(c.Request.Context(), id)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"turns": turns})
	return nil
}

func (s *Server) getTurnFileChange(c *cart.Context) error {
	id, _ := c.Param("id")
	turnID, _ := c.Param("turnID")
	changeID, _ := c.Param("changeID")
	change, err := s.store.GetTurnFileChange(c.Request.Context(), id, turnID, changeID)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, change)
	return nil
}

func (s *Server) undoTurnFileChanges(c *cart.Context) error {
	return s.replayTurnFileChanges(c, turnfiles.ReplayUndo)
}

func (s *Server) redoTurnFileChanges(c *cart.Context) error {
	return s.replayTurnFileChanges(c, turnfiles.ReplayRedo)
}

func (s *Server) replayTurnFileChanges(c *cart.Context, direction turnfiles.ReplayDirection) error {
	id, _ := c.Param("id")
	turnID, _ := c.Param("turnID")
	_, roots, ok := s.sessionWorkspace(c)
	if !ok {
		return nil
	}
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, root.Path)
	}
	var req struct {
		ExpectedRevision int64 `json:"expectedRevision"`
	}
	if err := decode(c, &req); err != nil || req.ExpectedRevision <= 0 || req.ExpectedRevision > 9007199254740991 {
		return badRequest(c, "turn_file_changes_invalid_revision")
	}
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), paths)
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	result, err := s.turnFiles.Apply(c.Request.Context(), id, turnID, direction, paths, req.ExpectedRevision)
	if err != nil {
		switch {
		case errors.Is(err, turnfiles.ErrReplayUnauthorized):
			return projectFileError(c, http.StatusForbidden, "turn_file_changes_unauthorized")
		case errors.Is(err, turnfiles.ErrReplayConflict), errors.Is(err, store.ErrTurnFileChangeConflict), errors.Is(err, turnfiles.ErrReplayInvalidState), errors.Is(err, store.ErrTurnRunning):
			return projectFileError(c, http.StatusConflict, "turn_file_changes_conflict")
		case errors.Is(err, turnfiles.ErrReplayNotReversible):
			return projectFileError(c, http.StatusUnprocessableEntity, "turn_file_changes_not_reversible")
		default:
			return s.fail(c, err)
		}
	}
	c.JSON(http.StatusOK, result)
	return nil
}

func pageLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	if limit < 0 {
		return 0, errors.New("limit must be non-negative")
	}
	if limit > 200 {
		limit = 200
	}
	return limit, nil
}

func (s *Server) getSettings(c *cart.Context) error {
	kv, err := s.config.Settings(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"settings": kv})
	return nil
}

func (s *Server) putSettings(c *cart.Context) error {
	var kv map[string]string
	if err := decode(c, &kv); err != nil {
		return badRequest(c, "invalid json body")
	}
	if _, changed := kv[config.SettingDeveloperLiveAudioDiagnostics]; changed && !engine.IsDesktopRequest(c.Request.Context()) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "desktop_required"})
		return nil
	}
	settings, ok := s.config.(interface {
		SetSettings(context.Context, map[string]string) error
	})
	if !ok {
		return badRequest(c, "settings are read-only")
	}
	if err := settings.SetSettings(c.Request.Context(), kv); err != nil {
		if errors.Is(err, config.ErrInvalidSetting) {
			return badRequest(c, err.Error())
		}
		return s.fail(c, err)
	}
	if _, changed := kv[config.SettingDeveloperApprovalDiagnostics]; changed {
		if err := s.engine.ReloadCommandApprovalDiagnostics(c.Request.Context()); err != nil {
			return s.fail(c, err)
		}
	}
	c.String(http.StatusNoContent, "")
	return nil
}

func (s *Server) resetSettings(c *cart.Context) error {
	settings, ok := s.config.(interface {
		ResetSettings(context.Context) (map[string]string, error)
	})
	if !ok {
		return badRequest(c, "settings reset is unavailable")
	}
	kv, err := settings.ResetSettings(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	if err := s.engine.ReloadCommandApprovalDiagnostics(c.Request.Context()); err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"settings": kv})
	return nil
}

type audioConfigView struct {
	Path   string             `json:"path"`
	Config config.AudioConfig `json:"config"`
}

func (s *Server) getAudioConfig(c *cart.Context) error {
	audio, ok := s.config.(interface {
		Audio(context.Context) (config.AudioConfig, error)
	})
	if !ok {
		return badRequest(c, "audio config is read-only")
	}
	cfg, err := audio.Audio(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, audioConfigView{Path: filepath.Join(s.home, "config", "audio.yaml"), Config: cfg})
	return nil
}

func (s *Server) putAudioConfig(c *cart.Context) error {
	var req config.AudioConfig
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	audio, ok := s.config.(interface {
		SetAudio(context.Context, config.AudioConfig) (config.AudioConfig, error)
	})
	if !ok {
		return badRequest(c, "audio config is read-only")
	}
	cfg, err := audio.SetAudio(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, config.ErrInvalidSetting) {
			return badRequest(c, err.Error())
		}
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, audioConfigView{Path: filepath.Join(s.home, "config", "audio.yaml"), Config: cfg})
	return nil
}

func (s *Server) resetAudioConfig(c *cart.Context) error {
	audio, ok := s.config.(interface {
		ResetAudio(context.Context) (config.AudioConfig, error)
	})
	if !ok {
		return badRequest(c, "audio config reset is unavailable")
	}
	cfg, err := audio.ResetAudio(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, audioConfigView{Path: filepath.Join(s.home, "config", "audio.yaml"), Config: cfg})
	return nil
}

func audioRuntimeProfile(c *cart.Context) string {
	if c.Request.URL.Query().Get("profile") == runtimeassets.LiveProfile {
		return runtimeassets.LiveProfile
	}
	return runtimeassets.VoiceProfile
}

func (s *Server) getAudioRuntime(c *cart.Context) error {
	if s.audioRT == nil {
		c.JSON(http.StatusOK, runtimeassets.UnsupportedStatus())
		return nil
	}
	cfg, err := s.currentAudioConfig(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, s.audioRT.Status(cfg, audioRuntimeProfile(c)))
	return nil
}

func (s *Server) startAudioRuntimeInstall(c *cart.Context) error {
	if s.audioRT == nil {
		c.JSON(http.StatusOK, runtimeassets.UnsupportedStatus())
		return nil
	}
	cfg, err := s.currentAudioConfig(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, s.audioRT.Start(cfg, audioRuntimeProfile(c)))
	return nil
}

func (s *Server) cancelAudioRuntimeInstall(c *cart.Context) error {
	if s.audioRT == nil {
		c.JSON(http.StatusOK, runtimeassets.UnsupportedStatus())
		return nil
	}
	c.JSON(http.StatusOK, s.audioRT.Cancel(audioRuntimeProfile(c)))
	return nil
}

func (s *Server) currentAudioConfig(ctx context.Context) (config.AudioConfig, error) {
	audio, ok := s.config.(interface {
		Audio(context.Context) (config.AudioConfig, error)
	})
	if !ok {
		return config.AudioConfig{}, errors.New("audio config is read-only")
	}
	cfg, err := audio.Audio(ctx)
	if err != nil {
		return config.AudioConfig{}, err
	}
	return cfg.WithDefaults(), nil
}

type clearASRRecordingsResponse struct {
	OK           bool `json:"ok"`
	Attachments  int  `json:"attachments"`
	Messages     int  `json:"messages"`
	QueuedInputs int  `json:"queuedInputs"`
	DeleteErrors int  `json:"deleteErrors,omitempty"`
}

func (s *Server) clearASRRecordings(c *cart.Context) error {
	sessionID, _ := c.Param("id")
	sessionID = strings.TrimSpace(sessionID)
	if _, err := s.store.GetSession(c.Request.Context(), sessionID); err != nil {
		return s.fail(c, err)
	}
	results := make([]*store.AttachmentCleanupResult, 0, 2)
	for _, origin := range []string{attachment.OriginASRAudio, attachment.OriginVoiceAudio} {
		result, err := s.store.RemoveAttachmentsByOrigin(c.Request.Context(), sessionID, origin)
		if err != nil {
			return s.fail(c, err)
		}
		results = append(results, result)
	}
	attachments := make([]store.AttachmentCleanupItem, 0)
	messages := 0
	queuedInputs := 0
	for _, result := range results {
		attachments = append(attachments, result.Attachments...)
		messages += result.MessageCount
		queuedInputs += result.QueuedInputCount
	}
	deleteErrors := 0
	if strings.TrimSpace(s.home) != "" {
		service := attachment.NewService(s.home)
		seen := make(map[string]bool, len(attachments))
		for _, item := range attachments {
			key := item.SessionID + "\x00" + item.Attachment.AttachmentKey
			if seen[key] {
				continue
			}
			seen[key] = true
			if err := service.Delete(item.SessionID, item.Attachment.AttachmentKey); err != nil {
				deleteErrors++
			}
		}
	}
	c.JSON(http.StatusOK, clearASRRecordingsResponse{
		OK:           true,
		Attachments:  len(attachments),
		Messages:     messages,
		QueuedInputs: queuedInputs,
		DeleteErrors: deleteErrors,
	})
	return nil
}

func (s *Server) getUserPrompt(c *cart.Context) error {
	prompts, ok := s.config.(interface {
		UserPrompt(context.Context) (*config.UserPromptView, error)
	})
	if !ok {
		return badRequest(c, "user prompt is read-only")
	}
	view, err := prompts.UserPrompt(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, view)
	return nil
}

func (s *Server) putUserPrompt(c *cart.Context) error {
	var req struct {
		Content string `json:"content"`
	}
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	prompts, ok := s.config.(interface {
		SetUserPrompt(context.Context, string) (*config.UserPromptView, error)
	})
	if !ok {
		return badRequest(c, "user prompt is read-only")
	}
	view, err := prompts.SetUserPrompt(c.Request.Context(), req.Content)
	if err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, view)
	return nil
}

func (s *Server) fail(c *cart.Context, err error) error {
	if errors.Is(err, codexaccount.ErrAccountChanged) {
		return codexFailure(c, err)
	}
	if isLocalAgentFailure(err) {
		return localAgentFailure(c, err)
	}
	if errors.Is(err, errWorkspaceBusy) {
		return projectFileError(c, http.StatusConflict, "workspace_busy")
	}
	if errors.Is(err, credentialstore.ErrUnavailable) {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": credentialstore.ErrUnavailable.Error()})
		return nil
	}
	if errors.Is(err, widget.ErrIncompatibleSDK) {
		c.JSON(http.StatusConflict, map[string]string{"error": "widget_sdk_incompatible", "detail": err.Error()})
		return nil
	}
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, map[string]string{"error": "not_found"})
		return nil
	}
	if errors.Is(err, store.ErrInvalidSession) {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "no_model"})
		return nil
	}
	if errors.Is(err, store.ErrSubtaskArchiveBusy) {
		c.JSON(http.StatusConflict, map[string]string{"error": "subtask_archive_busy"})
		return nil
	}
	if errors.Is(err, store.ErrInvalidSessionRelation) {
		return badRequest(c, "invalid_session_relation")
	}
	if errors.Is(err, store.ErrAssistantConversationProtected) {
		c.JSON(http.StatusConflict, map[string]string{"error": "assistant_conversation_protected"})
		return nil
	}
	if errors.Is(err, store.ErrInvalidProject) {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid_project"})
		return nil
	}
	if errors.Is(err, store.ErrProjectRequestConflict) {
		c.JSON(http.StatusConflict, map[string]string{"error": "project_request_conflict"})
		return nil
	}
	if errors.Is(err, store.ErrProjectMergeConflict) {
		c.JSON(http.StatusConflict, map[string]string{"error": "project_merge_conflict"})
		return nil
	}
	c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
	return nil
}

func badRequest(c *cart.Context, msg string) error {
	c.JSON(http.StatusBadRequest, map[string]string{"error": msg})
	return nil
}

func decode(c *cart.Context, v any) error {
	return json.NewDecoder(c.Request.Body).Decode(v)
}
