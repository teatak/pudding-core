// REST payload 的 web 侧镜像。Go 侧来源:internal/store/store.go(实体)
// 与 internal/api/server.go(请求/响应);字段名一一对应。
import { z } from "zod";
import { iconSpec, iconThemeColor } from "./icon";
import { studioItem } from "./studio";

// Renderer-owned JSON. New parts and formats do not change the Core protocol.
export const assistantAppearance = z.object({ version: z.number().int().positive().max(Number.MAX_SAFE_INTEGER) }).catchall(z.json());

export const assistantAppearanceFavorite = z.object({ id: z.string(), appearance: assistantAppearance });
export const assistant = z.object({
  id: z.literal("personal"), name: z.string(), userName: z.string(), appearance: assistantAppearance,
  appearanceHistory: z.array(assistantAppearance).max(6),
  appearanceFavorites: z.array(assistantAppearanceFavorite),
  sessionID: z.string().optional(),
  revision: z.number().int().positive(), createdAt: z.string(), updatedAt: z.string(),
});
export const assistantMemory = z.object({
  id: z.string(), content: z.string(), scope: z.enum(["personal", "project"]), source: z.enum(["user_settings", "conversation"]),
  projectID: z.string().optional(), revision: z.number().int().positive(),
  sourceSessionID: z.string().optional(), sourceTurnID: z.string().optional(),
  createdAt: z.string(), updatedAt: z.string(),
});
export const assistantSnapshot = z.object({ assistant: assistant.nullable(), memories: z.array(assistantMemory) });
export const openAssistantRequest = z.object({
  appearance: assistantAppearance,
  locale: z.enum(["zh-CN", "zh-TW", "en"]), provider: z.string().min(1).optional(), model: z.string().min(1).optional(),
}).refine(value => Boolean(value.provider) === Boolean(value.model));
const assistantName = z.string().trim().max(80).refine(value => !/[\r\n]/.test(value));
export const finishAssistantAppearanceEditRequest = z.object({ appearanceEditGroup: z.string().min(1).max(128) }).strict();
export const saveAssistantRequest = z.object({
  appearanceEditGroup: z.string().min(1).max(128).optional(),
  expectedRevision: z.number().int().nonnegative(), name: assistantName,
  userName: z.string().trim().max(80).refine(value => !/[\r\n]/.test(value)),
  appearance: assistantAppearance, communicationPreference: z.string().trim().max(2000),
}).strict();
export type Assistant = z.infer<typeof assistant>;
export type AssistantAppearance = z.infer<typeof assistantAppearance>;
export type AssistantSnapshot = z.infer<typeof assistantSnapshot>;
export type SaveAssistantInput = z.infer<typeof saveAssistantRequest>;

export const approvalMode = z.enum(["ask", "auto", "full"]);
export type ApprovalMode = z.infer<typeof approvalMode>;
export const approvalModel = z.object({
  codexAccountID: z.string().trim().min(1).optional(),
  enabled: z.boolean().default(false),
  provider: z.string().trim().min(1).optional(),
  model: z.string().trim().min(1).optional(),
}).strict().refine(value => Boolean(value.provider) === Boolean(value.model));
export type ApprovalModel = z.infer<typeof approvalModel>;

const createSessionFields = z.object({
  approvalMode: approvalMode.optional(),
  approvalModel: approvalModel.optional(),
  clientRequestID: z.string().regex(/^[A-Za-z0-9_-]{1,200}$/).optional(),
  title: z.string().optional(),
  projectID: z.string().optional(),
});
export const executionModel = z.union([
  z.object({ disabled: z.literal(true) }).strict(),
  z.object({
    provider: z.string().min(1), model: z.string().min(1), reasoningEffort: z.string().optional(), codexAccountID: z.string().trim().min(1).optional(),
    disabled: z.literal(true).optional(),
  }).strict(),
]);
export type ExecutionModel = z.infer<typeof executionModel>;
export const createSessionRequest = z.discriminatedUnion("externalAgent", [
  createSessionFields.extend({ externalAgent: z.literal(false).optional(), codexAccountID: z.string().trim().min(1).optional(), provider: z.string().min(1), model: z.string().min(1), executionModel: executionModel.optional() }),
  createSessionFields.extend({ externalAgent: z.literal(true), provider: z.never().optional(), model: z.never().optional() }),
]);

export const taskSchedule = z.object({
  kind: z.enum(["once", "daily", "weekly", "cron"]), timezone: z.string(),
  at: z.string().optional(), time: z.string().optional(), weekdays: z.array(z.number().int().min(0).max(6)).optional(),
  cron: z.string().trim().min(1).max(256).optional(),
  startsAt: z.iso.datetime({ offset: true }).optional(), endsAt: z.iso.datetime({ offset: true }).optional(),
}).refine(s => s.kind === "cron"
  ? s.cron?.split(/\s+/).length === 5 && !s.at && !s.time && !s.weekdays?.length
  : s.cron === undefined, { path: ["cron"], message: "Expected a five-field Cron expression only for cron schedules" })
  .refine(s => s.kind !== "once" || (!s.startsAt && !s.endsAt), { message: "Only recurring schedules accept time bounds" })
  .refine(s => !s.startsAt || !s.endsAt || Date.parse(s.startsAt) <= Date.parse(s.endsAt), { path: ["endsAt"], message: "End precedes start" });
export type TaskSchedule = z.infer<typeof taskSchedule>;
export const scheduledTask = z.object({
  id: z.string(), sessionID: z.string(), name: z.string(), prompt: z.string(), schedule: taskSchedule,
  enabled: z.boolean(), deleted: z.boolean().optional(), revision: z.number(), scheduleRevision: z.number(),
  nextAt: z.string().optional(), createdAt: z.string(), updatedAt: z.string(),
});
export const scheduledTaskRun = z.object({
  id: z.string(), taskID: z.string(), sessionID: z.string(), name: z.string(), prompt: z.string(),
  schedule: taskSchedule, skippedCount: z.number().optional(), definitionRevision: z.number(), source: z.enum(["scheduled", "manual"]), scheduledFor: z.string(), acceptedAt: z.string(),
  clientMessageID: z.string(), handoff: z.enum(["pending", "submitted", "skipped", "failed"]), reason: z.string().optional(), skippedThrough: z.string().optional(),
  status: z.enum(["pending", "queued", "running", "awaiting_approval", "awaiting_input", "completed", "failed", "cancelled", "skipped"]),
  queuedInputID: z.string().optional(), turnID: z.string().optional(), messageID: z.string().optional(), startedAt: z.string().optional(), finishedAt: z.string().optional(),
  detail: z.string().optional(), attentionID: z.string().optional(),
});
export const scheduledTaskView = scheduledTask.extend({
  sessionTitle: z.string(), sessionArchived: z.boolean(), state: z.enum(["enabled", "paused", "ended", "deleted"]),
  latestRun: scheduledTaskRun.optional(), activeRun: scheduledTaskRun.optional(),
});
export const scheduledTasksResponse = z.object({ tasks: z.array(scheduledTaskView) });
export const scheduledTaskRunsResponse = z.object({ runs: z.array(scheduledTaskRun), hasMore: z.boolean() });
export type ScheduledTask = z.infer<typeof scheduledTask>;
export type ScheduledTaskView = z.infer<typeof scheduledTaskView>;
export type ScheduledTaskRun = z.infer<typeof scheduledTaskRun>;
export const createScheduledTaskRequest = z.object({
  sessionID: z.string().min(1).optional(),
  newSession: z.object({ provider: z.string().trim().min(1), model: z.string().trim().min(1) }).optional(),
  requestID: z.string().min(1).max(256), name: z.string().trim().min(1).max(100), prompt: z.string().trim().min(1).max(65536), schedule: taskSchedule, delaySeconds: z.number().int().positive().optional(),
}).refine((value) => Boolean(value.sessionID) !== Boolean(value.newSession), { message: "Choose an existing session or create a new one" });
export const patchScheduledTaskRequest = z.object({ revision: z.number(), name: z.string().optional(), prompt: z.string().optional(), schedule: taskSchedule.optional(), enabled: z.boolean().optional() });

export const session = z.object({
  codexAccountID: z.string().trim().min(1).optional(),
  executionModel: executionModel.optional(),
  approvalMode,
  approvalModel: approvalModel.optional(),
  assistantTaskActive: z.boolean().optional(),
  assistantSessionID: z.string().optional(),
  id: z.string(),
  title: z.string(),
  provider: z.string(), // May be empty until a local model is selected.
  model: z.string(),
  reasoningEffort: z.string().optional(),
  reasoningModelKey: z.string().optional(),
  activeMode: z.enum(["chat", "work", "code"]),
  modeLease: z.enum(["none", "session"]),
  projectID: z.string().optional(),
  loadedPluginIDs: z.array(z.string()).optional(),
  pinned: z.boolean(),
  pinnedOrder: z.number(),
  createdAt: z.string(), // RFC3339
  updatedAt: z.string(),
  lastActivityAt: z.string(),
  archivedAt: z.string().optional(),
  running: z.boolean(), // 读取时从 turns 派生,rail 运行态指示
  backgroundProcessCount: z.number().int().nonnegative(),
});
export type Session = z.infer<typeof session>;

export const childSession = z.object({
 archivedAt: z.string().optional(), canArchive: z.boolean(), pendingUserInputs: z.number().int().nonnegative(),
 session, taskTitle: z.string(), status: z.enum(["idle", "queued", "running", "completed", "failed", "cancelled"]),
 latestTurnID: z.string().optional(), pendingApprovals: z.number().int().nonnegative(), resultCollected: z.boolean(), summary: z.string().optional(),
});
export type ChildSession = z.infer<typeof childSession>;
export const listChildSessionsResponse = z.object({ children: z.array(childSession) });

export const assistantTask = z.object({
 taskID:z.string(), assistantSessionID:z.string(), sessionID:z.string(), title:z.string(), sourceTurnID:z.string(), clientMessageID:z.string(), turnID:z.string().optional(), status:z.enum(["queued","running","completed","failed","cancelled"]), summary:z.string().optional(), resultCollected:z.boolean(), collectResult:z.boolean().default(true), createdAt:z.string(), pendingApprovals:z.number().int().nonnegative(), pendingUserInputs:z.number().int().nonnegative(),
});
export type AssistantTask = z.infer<typeof assistantTask>;
export const assistantTasksResponse = z.object({tasks:z.array(assistantTask)});


export const approveApprovalResponse = z.object({
  status: z.literal("approved"),
  session,
});
export type ApproveApprovalResponse = z.infer<typeof approveApprovalResponse>;

export const computerAppGrant = z.object({ appID: z.string(), createdAt: z.string() });
export type ComputerAppGrant = z.infer<typeof computerAppGrant>;
export const listComputerAppGrantsResponse = z.object({ grants: z.array(computerAppGrant) });


export const project = z.object({
  id: z.string(),
  name: z.string(),
  rootDirs: z.array(z.string()),
  createdAt: z.string(),
  updatedAt: z.string(),
  lastActivityAt: z.string(),
});
export type Project = z.infer<typeof project>;

export const listProjectsResponse = z.object({
  projects: z.array(project),
});

export const createProjectRequest = z.object({
  clientRequestID: z.string().regex(/^[A-Za-z0-9_-]{1,200}$/).optional(),
  name: z.string().optional(),
  rootDirs: z.array(z.string()),
});

export const patchProjectRequest = z.object({
  name: z.string().optional(),
  rootDirs: z.array(z.string()).optional(),
});

export const mergeProjectRequest = z.object({
  clientRequestID: z.string().regex(/^[A-Za-z0-9_-]{1,200}$/).optional(),
  expectedTargetUpdatedAt: z.string().datetime({ offset: true }).optional(),
  expectedSourceUpdatedAt: z.string().datetime({ offset: true }).optional(),
  sourceProjectID: z.string().min(1),
  name: z.string().min(1),
  rootDirs: z.array(z.string()),
});

export const sessionDirectoriesResponse = z.object({ rootDirs: z.array(z.string()) });
export const updateSessionDirectoriesRequest = z.object({ rootDirs: z.array(z.string().min(1)).max(128) }).strict();

export const projectBrowserRoot = z.object({
  id: z.string(),
  name: z.string(),
  path: z.string(),
  sources: z.array(z.enum(["project", "session", "turn", "scratch"])).optional(),
  temporary: z.boolean().optional(),
});
export type ProjectBrowserRoot = z.infer<typeof projectBrowserRoot>;

export const projectBrowserRootsResponse = z.object({
  projectID: z.string(),
  roots: z.array(projectBrowserRoot),
  temporary: z.boolean().optional(),
  workspaceLinks: z.object({
    root: z.string(),
    previousPaths: z.record(z.string(), z.string()),
  }).optional(),
});

export const projectTreeEntry = z.object({
  name: z.string(),
  path: z.string(),
  type: z.enum(["dir", "file", "symlink", "other"]),
  size: z.number().int().nonnegative().optional(),
  mtime: z.string().optional(),
});
export type ProjectTreeEntry = z.infer<typeof projectTreeEntry>;

export const projectTreeResponse = z.object({
  rootID: z.string(),
  path: z.string(),
  entries: z.array(projectTreeEntry),
  truncated: z.boolean(),
  totalCount: z.number().int().nonnegative(),
});
export type ProjectTreeResponse = z.infer<typeof projectTreeResponse>;

export const projectSearchMatch = z.object({
  rootID: z.string(),
  path: z.string(),
  line: z.number().int().positive(),
  lineStart: z.number().int().positive(),
  lineEnd: z.number().int().positive(),
  text: z.string(),
  excerpt: z.string(),
  truncated: z.boolean(),
});
export type ProjectSearchMatch = z.infer<typeof projectSearchMatch>;

export const projectSearchResponse = z.object({
  query: z.string(),
  matches: z.array(projectSearchMatch),
  matchCount: z.number().int().nonnegative(),
  filesScanned: z.number().int().nonnegative(),
  resultsCapped: z.boolean(),
  complete: z.boolean().optional(),
  skipped: z.record(z.string(), z.number().int().nonnegative()).optional(),
  caseSensitive: z.boolean(),
});
export type ProjectSearchResponse = z.infer<typeof projectSearchResponse>;

export const projectEntry = z.object({
  rootID: z.string(),
  path: z.string(),
  type: z.enum(["file", "dir"]),
});

export const projectFile = z.object({
  rootID: z.string(),
  path: z.string(),
  name: z.string(),
  content: z.string(),
  mime: z.string(),
  size: z.number().int().nonnegative(),
  mtime: z.string(),
  revision: z.string().min(1),
});
export type ProjectFile = z.infer<typeof projectFile>;

export const projectGitStatusFile = z.object({
  path: z.string(),
  originalPath: z.string().optional(),
  kind: z.enum(["modified", "added", "deleted", "renamed", "copied", "type_changed", "untracked", "conflicted", "changed"]),
  indexStatus: z.string().length(1),
  worktreeStatus: z.string().length(1),
});
export type ProjectGitStatusFile = z.infer<typeof projectGitStatusFile>;

export const projectGitStatus = z.object({
  revision: z.string().regex(/^[a-f0-9]{64}$/).optional(),
  rootID: z.string(),
  available: z.boolean(),
  head: z.string().optional(),
  branch: z.string().optional(),
  upstream: z.string().optional(),
  upstreamMissing: z.boolean().optional(),
  detached: z.boolean(),
  ahead: z.number().int().nonnegative(),
  behind: z.number().int().nonnegative(),
  clean: z.boolean(),
  files: z.array(projectGitStatusFile),
  fileCount: z.number().int().nonnegative(),
  stagedCount: z.number().int().nonnegative(),
  unstagedCount: z.number().int().nonnegative(),
  untrackedCount: z.number().int().nonnegative(),
  conflictedCount: z.number().int().nonnegative(),
  merging: z.boolean().optional(),
  mergeMessage: z.string().optional(),
});
export type ProjectGitStatus = z.infer<typeof projectGitStatus>;

export const projectGitBranch = z.object({
  name: z.string(),
  upstream: z.string().optional(),
  current: z.boolean(),
  remote: z.boolean(),
});
export type ProjectGitBranch = z.infer<typeof projectGitBranch>;

export const projectGitBranches = z.object({
  rootID: z.string(),
  branches: z.array(projectGitBranch),
});
export type ProjectGitBranches = z.infer<typeof projectGitBranches>;

export const projectGitDiff = z.object({
  rootID: z.string(),
  path: z.string(),
  originalPath: z.string().optional(),
  staged: z.boolean(),
  oldContent: z.string(),
  newContent: z.string(),
  binary: z.boolean(),
  tooLarge: z.boolean(),
});
export type ProjectGitDiff = z.infer<typeof projectGitDiff>;

export const projectGitRootRequest = z.object({
  rootID: z.string().min(1),
});

export const projectGitPathsRequest = projectGitRootRequest.extend({
  paths: z.array(z.string().min(1)).min(1).max(512),
});

export const projectGitResolveConflictsRequest = projectGitPathsRequest.extend({
  strategy: z.enum(["ours", "theirs"]),
});

export const projectGitCommitRequest = projectGitRootRequest.extend({
  clientRequestID: z.string().regex(/^[A-Za-z0-9_-]{1,200}$/).optional(),
  expectedRevision: z.string().regex(/^[a-f0-9]{64}$/).optional(),
  message: z.string().trim().min(1).max(16 * 1024),
  stageAll: z.boolean().default(false),
  amend: z.boolean().optional(),
});

export const projectGitUndoCommitRequest = projectGitRootRequest.extend({
  clientRequestID: z.string().regex(/^[A-Za-z0-9_-]{1,200}$/).optional(),
  expectedRevision: z.string().regex(/^[a-f0-9]{64}$/).optional(),
});

export const projectGitCommitLogEntry = z.object({
  hash: z.string(),
  shortHash: z.string(),
  subject: z.string(),
  author: z.string(),
  authoredAt: z.string(),
  unpushed: z.boolean(),
});
export type ProjectGitCommitLogEntry = z.infer<typeof projectGitCommitLogEntry>;

export const projectGitCommitLog = z.object({
  rootID: z.string(),
  commits: z.array(projectGitCommitLogEntry),
});
export type ProjectGitCommitLog = z.infer<typeof projectGitCommitLog>;

export const projectGitCommitDiffFile = z.object({
  path: z.string(),
  originalPath: z.string().optional(),
  kind: z.enum(["added", "modified", "deleted", "renamed"]).optional(),
  additions: z.number().int().nonnegative(),
  deletions: z.number().int().nonnegative(),
  binary: z.boolean().optional(),
});

export const projectGitCommitDiff = z.object({
  rootID: z.string(),
  hash: z.string(),
  shortHash: z.string(),
  subject: z.string(),
  author: z.string(),
  authoredAt: z.string(),
  files: z.array(projectGitCommitDiffFile),
  additions: z.number().int().nonnegative(),
  deletions: z.number().int().nonnegative(),
  patch: z.string(),
  truncated: z.boolean(),
});
export type ProjectGitCommitDiff = z.infer<typeof projectGitCommitDiff>;

export const projectGitGenerateCommitMessageRequest = projectGitRootRequest.extend({
  codexAccountID: z.string().trim().min(1).optional(),
  provider: z.string().trim().min(1),
  model: z.string().trim().min(1),
  language: z.string().trim().max(64).optional(),
});

export const projectGitGenerateCommitMessageResponse = z.object({
  message: z.string(),
});
export type ProjectGitGenerateCommitMessageResponse = z.infer<typeof projectGitGenerateCommitMessageResponse>;

export const projectGitBranchRequest = projectGitRootRequest.extend({
  clientRequestID: z.string().regex(/^[A-Za-z0-9_-]{1,200}$/).optional(),
  expectedRevision: z.string().regex(/^[a-f0-9]{64}$/).optional(),
  name: z.string().trim().min(1).max(1024),
});

export const projectEntryMutation = z.object({
  rootID: z.string(),
  name: z.string(),
  path: z.string(),
  type: z.enum(["dir", "file"]),
});
export type ProjectEntryMutation = z.infer<typeof projectEntryMutation>;

export const createProjectEntryRequest = z.object({
  rootID: z.string().min(1),
  parentPath: z.string().min(1),
  name: z.string().min(1),
  type: z.enum(["dir", "file"]),
});

export const renameProjectEntryRequest = z.object({
  rootID: z.string().min(1),
  path: z.string().min(1),
  name: z.string().min(1),
});

export const transferProjectEntryRequest = z.object({
  sourceRootID: z.string().min(1),
  sourcePath: z.string().min(1),
  targetRootID: z.string().min(1),
  targetParentPath: z.string().min(1),
  name: z.string().min(1).optional(),
  unique: z.boolean().optional(),
});

export const saveProjectFileRequest = z.object({
  rootID: z.string().min(1),
  path: z.string().min(1),
  content: z.string(),
  expectedRevision: z.string().min(1),
});

export const studioMount = z.object({
  origin: studioItem.shape.origin,
  id: z.string(),
  sessionID: z.string(),
  sourceSessionID: z.string().optional(),
  createdBySessionID: z.string().optional(),
  updatedBySessionID: z.string().optional(),
  kind: z.preprocess((v) => (v === "doc" || v === "note" ? "page" : v), z.enum(["page", "sheet", "widget"])),
  title: z.string().optional(),
  icon: studioItem.shape.icon,
  iconColor: z.string().optional(),
  itemID: z.string(),
  revision: z.number().int(),
  visible: z.boolean(),
  createdAt: z.string(),
  updatedAt: z.string(),
});
export type StudioMount = z.infer<typeof studioMount>;

export const listStudioMountsResponse = z.object({
  items: z.array(studioMount),
});

export const libraryEntry = z.object({
 id: z.string(), kind: z.enum(["studio", "web"]), sourceSessionID: z.string(),
 savedItemID: z.string().optional(), url: z.string().optional(),
 title: z.string().optional(), createdAt: z.string(), updatedAt: z.string(), favoriteID: z.string().optional(),
 icon: studioItem.shape.icon, iconColor: z.string().optional(),
 itemKind: z.string().optional(), revision: z.number().optional(), sourceSessionTitle: z.string().optional(), sourceSessionAvailable: z.boolean(),
 sourceProjectName: z.string().optional(), available: z.boolean(),
});
export type LibraryEntry = z.infer<typeof libraryEntry>;
export const listLibraryResponse = z.object({ entries: z.array(libraryEntry) });
export const putLibraryFavoriteRequest = z.discriminatedUnion("kind", [
 z.object({kind: z.literal("studio"), savedItemID: z.string().min(1)}),
 z.object({kind: z.literal("web"), url: z.string().url(), title: z.string().optional()}),
]);
export type LibraryFavoriteInput = z.infer<typeof putLibraryFavoriteRequest>;
export const browserMCPTool = z.object({
  name: z.string(),
  description: z.string().optional(),
  capability: z.enum(["chat", "work", "code"]).optional(),
  pluginID: z.string().optional(),
});
export type BrowserMCPTool = z.infer<typeof browserMCPTool>;

export const browserMCPSession = z.object({
  id: z.string(),
  runtimeID: z.string(),
  runtime: z.string(),
  connectedAt: z.string(),
  serverName: z.string().optional(),
  serverVersion: z.string().optional(),
  tools: z.array(browserMCPTool),
});
export type BrowserMCPSession = z.infer<typeof browserMCPSession>;

export const listBrowserMCPSessionsResponse = z.object({
  sessions: z.array(browserMCPSession),
});

export const browserState = z.object({
  hasState: z.boolean(),
  sessionID: z.string(),
  tabID: z.string().optional(),
  url: z.string().optional(),
  title: z.string().optional(),
  faviconURL: z.string().optional(),
  mode: z.enum(["headless", "webview", "external"]).optional(),
  processMode: z.enum(["headless", "webview", "external"]).optional(),
  recoverable: z.boolean().optional(),
  createdAt: z.string().optional(),
  updatedAt: z.string().optional(),
});
export type BrowserState = z.infer<typeof browserState>;

export const browserHistoryEntry = z.object({
  id: z.string(),
  url: z.string(),
  title: z.string().optional(),
  faviconURL: z.string().optional(),
  visitedAt: z.string(),
  createdAt: z.string(),
  updatedAt: z.string(),
});
export type BrowserHistoryEntry = z.infer<typeof browserHistoryEntry>;

export const listBrowserHistoryResponse = z.object({
  history: z.array(browserHistoryEntry),
});

// provider profile 的设置视图:apiKey 来自本地配置,编辑时可回显;apiKeySet 用于列表状态。
export const providerProtocol = z.enum(["openai-compatible", "openai-responses", "google", "anthropic"]);

export const localAgentModel = z.object({
  id: z.string(), displayName: z.string(),
  canPlan: z.boolean().optional(), canExecute: z.boolean().optional(),
  canSteer: z.boolean().optional(),
  reasoningOptions: z.array(z.object({ value: z.string(), name: z.string() })),
  defaultReasoning: z.string(),
});
export const localAgentCatalog = z.object({
  status: z.enum(["ready", "not_installed"]), models: z.array(localAgentModel),
  image: z.boolean(), audio: z.boolean(), embeddedContext: z.boolean(),
});
export type LocalAgentModel = z.infer<typeof localAgentModel>;
export type LocalAgentCatalog = z.infer<typeof localAgentCatalog>;

export const localAgentQuota = z.object({
  groups: z.array(z.object({
    name: z.string(),
    windows: z.array(z.object({
      window: z.enum(["5h", "weekly"]),
      remainingFraction: z.number().min(0).max(1),
      resetAt: z.iso.datetime({ offset: true }).optional(),
      disabled: z.boolean().optional(),
    })),
  })),
});

export const codexAccountState = z.object({
  installed: z.boolean(), active: z.string(), pending: z.boolean(), notice: z.string().optional(),
  accounts: z.array(z.object({ id: z.string(), email: z.string().optional(), signedIn: z.boolean(), planEnabled: z.boolean() })),
});
export const codexAccountActionResult = z.object({ authorizationURL: z.string().optional() });
export const codexModels = z.object({ models: z.array(localAgentModel) });

export const providerModelLimits = z.object({
  maxOutputTokens: z.number().optional(),
});

export const providerModelOptions = z.object({
  openai: z.record(z.string(), z.unknown()).optional(),
  google: z.record(z.string(), z.unknown()).optional(),
  anthropic: z.record(z.string(), z.unknown()).optional(),
});

export const providerModel = z.object({
  id: z.string().trim().min(1),
  displayName: z.string().optional(),
  contextWindow: z.number().optional(),
  costMultiplier: z.number().optional(),
  capabilities: z
    .object({
      image: z.boolean().optional(),
      audio: z.boolean().optional(),
      tools: z.boolean().optional(),
    })
    .optional(),
  limits: providerModelLimits.optional(),
  providerOptions: providerModelOptions.optional(),
  unavailable: z.boolean().optional(),
});
export type ProviderModel = z.infer<typeof providerModel>;

export const providerProfile = z.object({
  id: z.string(),
  displayName: z.string(),
  brand: z.string().optional(),
  group: z.string().optional(),
  protocol: providerProtocol,
  baseURL: z.string(),
  apiKeySet: z.boolean(),
  // 配置的可选模型清单;选择器只显示这里的内容,没有默认模型语义。
  models: z.array(providerModel),
});
export type ProviderProfile = z.infer<typeof providerProfile>;

export const createProviderRequest = z.object({
  id: z.string().min(1),
  displayName: z.string().min(1),
  brand: z.string().optional(),
  group: z.string().optional(),
  protocol: providerProtocol,
  baseURL: z.string().optional(),
  apiKey: z.string().optional(),
  models: z.array(providerModel).optional(),
});

// apiKey 传非空才覆盖;清除走 DELETE 后重建
export const patchProviderRequest = z.object({
  displayName: z.string().optional(),
  brand: z.string().optional(),
  group: z.string().optional(),
  protocol: providerProtocol.optional(),
  baseURL: z.string().optional(),
  apiKey: z.string().optional(),
  models: z.array(providerModel).optional(),
});

export const listProvidersResponse = z.object({ providers: z.array(providerProfile) });

export const providerModelCandidate = providerModel.pick({ id: true, displayName: true, contextWindow: true, costMultiplier: true, capabilities: true, limits: true });
export type ProviderModelCandidate = z.infer<typeof providerModelCandidate>;
export const listModelsResponse = z.object({ models: z.array(providerModelCandidate) });

export const probeProviderModelsRequest = z.object({
  protocol: providerProtocol,
  baseURL: z.string().optional(),
  apiKey: z.string().optional(),
  brand: z.string().optional(),
});

export const attachment = z.object({
  id: z.string(),
  name: z.string(),
  attachmentKey: z.string(),
  url: z.string(),
  mime: z.string(),
  size: z.number(),
  origin: z.string().optional(),
  sourcePath: z.string().optional(),
  createdAt: z.string().optional(),
  audioTranscript: z.string().optional(),
});
export type Attachment = z.infer<typeof attachment>;

export const localFolder = z.object({
  id: z.string(),
  name: z.string(),
  path: z.string(),
  origin: z.string().optional(),
});
export type LocalFolder = z.infer<typeof localFolder>;

export const projectReference = z.object({
  id: z.string(),
  name: z.string(),
  path: z.string(),
  sourcePath: z.string(),
  rootID: z.string(),
  kind: z.enum(["file", "dir"]),
  startLine: z.number().int().positive().optional(),
  startColumn: z.number().int().positive().optional(),
  endLine: z.number().int().positive().optional(),
  endColumn: z.number().int().positive().optional(),
});
export type ProjectReference = z.infer<typeof projectReference>;

export const modelOutput = z.object({
  version: z.number().int(),
  textFields: z.array(z.object({
    path: z.string(), title: z.string().optional(), each: z.string().optional(),
    optional: z.boolean().optional(), overflow: z.string().optional(),
  })),
});
export type ModelOutputSpec = z.infer<typeof modelOutput>;

export const toolApproval = z.object({
  source: z.enum(["user", "model", "rule"]),
  reason: z.enum(["safe_read", "outside_scope", "unverified", "no_reviewer", "review_disabled", "review_unavailable", "no_allow_once"]).optional(),
  status: z.enum(["approved", "denied", "cancelled"]),
  review: z.object({
    model: z.string(),
    decision: z.enum(["allow", "deny", "ask", "failed", "invalid", "timeout"]),
    reason: z.string().optional(),
    durationMs: z.number(),
    inputTokens: z.number().optional(),
    outputTokens: z.number().optional(),
    cost: z.number().optional(),
  }).optional(),
});
export type ToolApproval = z.infer<typeof toolApproval>;

export const contentPart = z.discriminatedUnion("type", [
  z.object({ type: z.literal("text"), text: z.string() }),
  z.object({ type: z.literal("thought"), text: z.string() }),
  z.object({
    type: z.literal("ui_context"),
    surface: z.enum(["project", "studio", "browser", "terminal", "file_preview"]),
    resource: z.enum(["project_file", "project_diff", "studio_item", "browser_tab", "terminal", "file"]).optional(),
    id: z.string().optional(),
    name: z.string().optional(),
    path: z.string().optional(),
    url: z.string().optional(),
    kind: z.string().optional(),
    rootID: z.string().optional(),
    selectionText: z.string().max(16 * 1024).optional(),
  }),
  z.object({
    type: z.literal("tool_use"),
    id: z.string().optional(),
    toolKind: z.string().optional(),
    name: z.string().optional(),
    args: z.unknown().optional(),
  }),
  z.object({
    type: z.literal("tool_result"),
    id: z.string().optional(),
    name: z.string().optional(),
    ok: z.boolean().optional(),
    content: z.string().optional(),
    modelOutput: modelOutput.optional(),
    mcpResult: z.unknown().optional(),
    summaryKind: z.string().optional(),
    summaryCount: z.number().optional(),
    approval: toolApproval.optional(),
    attachments: z.array(attachment).optional(),
  }),
  z.object({
    type: z.literal("form_result"),
    title: z.string(),
    schema: z.record(z.string(), z.unknown()),
    result: z.record(z.string(), z.unknown()),
  }),
  attachment.extend({ type: z.literal("attachment") }),
  localFolder.extend({ type: z.literal("local_folder") }),
  projectReference.extend({ type: z.literal("project_reference") }),
]);
export type ContentPart = z.infer<typeof contentPart>;

export const userInputRequest = z.object({
  id: z.string(), sessionID: z.string(), turnID: z.string(), title: z.string(),
  args: z.record(z.string(), z.unknown()),
  status: z.enum(["waiting", "awaiting_user", "answered", "timeout", "dismissed", "cancelled", "failed"]),
  deadline: z.string().optional(),
});
export const userInputReply = z.object({
  request: userInputRequest,
  turnID: z.string().optional(), userMessageID: z.string().optional(),
  queued: z.boolean().optional(), duplicate: z.boolean().optional(),
});

export const message = z
  .object({
    id: z.string(),
    sessionID: z.string(),
    turnID: z.string(),
    role: z.enum(["user", "assistant", "tool", "system", "summary"]),
    kind: z.enum(["text", "thought", "tool_use", "tool_result", "summary", "collaboration_result", "assistant_task_result"]),
    text: z.string(),
    parts: z.array(contentPart),
    turnIndex: z.number().int(),
    metadata: z.unknown().optional(),
    clientMessageID: z.string().optional(), // 仅 user message,overlay 对账键
    interrupted: z.boolean().optional(),
    createdAt: z.string(),
  })
  .superRefine((value, ctx) => {
    if (value.text.trim() && value.parts.length === 0) {
      ctx.addIssue({
        code: z.ZodIssueCode.custom,
        message: "message.parts is required when message.text is present",
        path: ["parts"],
      });
    }
  });
export type Message = z.infer<typeof message>;

export const turnFileChange = z.object({
  id: z.string(),
  sessionID: z.string(),
  turnID: z.string(),
  rootPath: z.string(),
  path: z.string(),
  originalPath: z.string().optional(),
  kind: z.enum(["added", "modified", "deleted", "renamed"]),
  // command_observed marks explicit targets observed around a foreground command.
  origin: z.enum(["structured", "command_observed"]).default("structured"),
  additions: z.number().int().nonnegative(),
  deletions: z.number().int().nonnegative(),
  binary: z.boolean(),
  tooLarge: z.boolean(),
  oldSize: z.number().int().nonnegative(),
  newSize: z.number().int().nonnegative(),
  oldContent: z.string().optional(),
  newContent: z.string().optional(),
  snapshotVersion: z.number().int().nonnegative().default(0),
  reversible: z.boolean().default(false),
  createdAt: z.string(),
});
export type TurnFileChange = z.infer<typeof turnFileChange>;

export const searchSessionMessagesRequest = z.object({
  sessionIDs: z.array(z.string().min(1)).min(1).max(200),
  query: z.string().trim().min(1),
  limit: z.number().int().min(1).max(100).optional(),
});

export const searchSessionMessagesResponse = z.object({
  messages: z.array(message),
  matchTerms: z.array(z.string()),
});

export const searchMessagesInSessionRequest = z.object({
  query: z.string().trim().min(1),
});

export const searchMessagesInSessionResponse = searchSessionMessagesResponse;

export const localAgentContext = z.object({
  reason: z.enum(["first_use", "directory_changed", "session_unavailable"]),
});
export type LocalAgentContext = z.infer<typeof localAgentContext>;

export const conversationTurn = z.object({
  localAgentContext: localAgentContext.optional(),
  retryOfTurnID: z.string().optional(),
  id: z.string(),
  sessionID: z.string(),
  clientMessageID: z.string(),
  status: z.enum(["running", "completed", "failed", "cancelled"]),
  provider: z.string().optional(),
  model: z.string().optional(),
  mode: z.enum(["chat", "work", "code"]).optional(),
  error: z.string().optional(),
  createdAt: z.string(),
  updatedAt: z.string(),
  messages: z.array(message),
  fileChanges: z.array(turnFileChange).optional(),
  fileChangeState: z.enum(["applied", "undone"]).optional(),
  fileChangeRevision: z.number().int().positive().optional(),
});
export type ConversationTurn = z.infer<typeof conversationTurn>;

export const turnOutlineEntry = z.object({
  id: z.string(),
  retryOfTurnID: z.string().optional(),
  createdAt: z.string(),
  prompt: z.string(),
  answer: z.string(),
  topicTitle: z.string().optional(), // Starts a topic at this turn; subsequent turns inherit it.
});
export type TurnOutlineEntry = z.infer<typeof turnOutlineEntry>;
export const turnOutlineResponse = z.object({ turns: z.array(turnOutlineEntry) });

export const turnFileChangeActionRequest = z.object({
  expectedRevision: z.number().int().positive(),
});

export const turnFileChangeActionResponse = z.object({
  revision: z.number().int().positive(),
  state: z.enum(["applied", "undone"]),
});
export type TurnFileChangeActionResponse = z.infer<typeof turnFileChangeActionResponse>;

export const queuedInputStatus = z.enum(["queued", "editing", "cancelled", "promoted"]);

export const queuedInput = z.object({
  sessionID: z.string(),
  clientMessageID: z.string(),
  text: z.string(),
  parts: z.array(contentPart).optional(),
  status: queuedInputStatus,
  provider: z.string().optional(),
  model: z.string().optional(),
  mode: z.enum(["chat", "work", "code"]).optional(),
  modelConfig: z.unknown().optional(),
  turnID: z.string().optional(),
  createdAt: z.string(),
  updatedAt: z.string(),
});
export type QueuedInput = z.infer<typeof queuedInput>;

export const submitRequest = z
  .object({
    clientMessageID: z.string().min(1),
    kind: z.enum(["user", "system"]).optional(),
    reasoningEffort: z.string().optional(),
    text: z.string().optional().default(""),
    parts: z.array(contentPart).optional(),
  })
  .superRefine((value, ctx) => {
    if (value.kind === "system") {
      if (!value.text.trim() || (value.parts?.length ?? 0) > 0) {
        ctx.addIssue({ code: z.ZodIssueCode.custom, message: "system submit requires text only" });
      }
      return;
    }
    if ((value.parts?.length ?? 0) === 0) {
      ctx.addIssue({ code: z.ZodIssueCode.custom, message: "submit requires parts" });
    }
  });

// 202 新 turn 或 queued input;200 + duplicate=true 幂等重放
export const submitResponse = z.object({
  duplicate: z.boolean().optional(),
  queued: z.boolean().optional(),
  turnID: z.string().optional(),
  userMessageID: z.string().optional(),
  status: queuedInputStatus.optional(),
  clientMessageID: z.string().optional(),
});

export const retryTurnRequest = z.object({ clientMessageID: z.string().trim().min(1) });

export const steerRequest = z.object({
  clientMessageID: z.string().min(1),
  text: z.string().optional().default(""),
  parts: z.array(contentPart).min(1),
});

export const steerResponse = z.object({
  duplicate: z.boolean().optional(),
  turnID: z.string(),
  userMessageID: z.string(),
});

export const steerQueuedInputRequest = z.object({
  turnID: z.string().min(1),
});

export const compactResponse = z.object({
  turnID: z.string(),
  summaryMessageID: z.string(),
  status: z.literal("completed"),
  sourceMessages: z.number(),
  tailMessages: z.number(),
  summaryChars: z.number(),
});

export const pendingApproval = z.object({
 sourceTitle: z.string().optional(),
  id: z.string(),
  sessionID: z.string(),
  turnID: z.string(),
  callID: z.string().optional(),
  approvalKind: z.string(),
  targetMode: z.enum(["work", "code"]).optional(),
  title: z.string().optional(),
  reason: z.string().optional(),
  risk: z.string().optional(),
  payload: z.unknown().optional(),
  createdAt: z.string(),
});
export type PendingApproval = z.infer<typeof pendingApproval>;

export const listPendingApprovalsResponse = z.object({ approvals: z.array(pendingApproval) });

const turnTokenUsage = z.object({
  inputUncachedTokens: z.number(),
  inputCachedTokens: z.number(),
  cacheCreationTokens: z.number(),
  outputContentTokens: z.number(),
  outputReasoningTokens: z.number(),
});

export const sessionUsage = z.object({
  sessionID: z.string(),
  contextSource: z.enum(["estimate", "agent"]).optional(),
  contextWindow: z.number(),
  contextUsedTokens: z.number().nullable().optional(),
  contextUsageRatio: z.number().min(0).max(1).optional(),
  contextEstimatedTokens: z.number(),
  contextRawEstimatedTokens: z.number(),
  inputCalibrationFactor: z.number(),
  inputCalibrationSamples: z.number(),
  messageEstimatedTokens: z.number(),
  promptOverheadEstimatedTokens: z.number(),
  systemPromptEstimatedTokens: z.number(),
  toolsSchemaEstimatedTokens: z.number(),
  autoCompactThresholdTokens: z.number(),
  requestCount: z.number(),
  lastUsageScope: z.enum(["request", "turn"]).optional(),
  lastTurnUsage: turnTokenUsage.nullable().optional(),
  lastTurnRoleUsage: z.array(z.object({
    role: z.enum(["planner", "executor", "other"]),
    provider: z.string(),
    model: z.string(),
    tokens: turnTokenUsage.nullable(),
  })).optional(),
  lastPromptTokens: z.number(),
  lastInputUncachedTokens: z.number(),
  lastInputCachedTokens: z.number(),
  lastCacheCreationTokens: z.number(),
  lastOutputContentTokens: z.number(),
  lastOutputReasoningTokens: z.number(),
  lastOutputTokens: z.number(),
  cumulativeInputUncachedTokens: z.number(),
  cumulativeInputCachedTokens: z.number(),
  cumulativeCacheCreationTokens: z.number(),
  cumulativeOutputContentTokens: z.number(),
  cumulativeOutputReasoningTokens: z.number(),
  cumulativeInputTokens: z.number(),
  cumulativeOutputTokens: z.number(),
  cumulativeTotalTokens: z.number(),
  updatedAt: z.string().optional(),
});
export type SessionUsage = z.infer<typeof sessionUsage>;

export const dailyModelUsageStat = z.object({
  model: z.string(),
  requestCount: z.number(),
  inputUncachedTokens: z.number(),
  inputCachedTokens: z.number(),
  cacheCreationTokens: z.number(),
  outputContentTokens: z.number(),
  outputReasoningTokens: z.number(),
  totalTokens: z.number(),
});
export type DailyModelUsageStat = z.infer<typeof dailyModelUsageStat>;

export const dailyUsageStat = z.object({
  date: z.string(),
  requestCount: z.number(),
  inputUncachedTokens: z.number(),
  inputCachedTokens: z.number(),
  cacheCreationTokens: z.number(),
  outputContentTokens: z.number(),
  outputReasoningTokens: z.number(),
  totalTokens: z.number(),
  models: z.array(dailyModelUsageStat).optional(),
});
export type DailyUsageStat = z.infer<typeof dailyUsageStat>;
export const dailyUsageResponse = z.object({ days: z.array(dailyUsageStat) });

export const audioInputMode = z.enum(["transcribe", "raw"]);
export type AudioInputMode = z.infer<typeof audioInputMode>;
export const audioBindings = z.object({
  inputOwner: z.string(),
  inputMode: z.union([audioInputMode, z.literal("")]).default(""),
  inputLevel: z.number().default(0),
});
export type AudioBindings = z.infer<typeof audioBindings>;
export const audioBindingsResponse = z.object({ bindings: audioBindings });
export const audioBindingRequest = z.object({ enabled: z.boolean(), mode: audioInputMode.optional() });
export const audioBindingResponse = z.object({
  ok: z.boolean(),
  bindings: audioBindings,
});

export const audioDriverConfig = z.object({
  type: z.string(),
  captureSampleRate: z.number(),
  playbackSampleRate: z.number(),
  channels: z.number(),
  periodMillis: z.number(),
});
export const audioASRVADConfig = z.object({
  modelPath: z.string(),
  threshold: z.number(),
  minEnergy: z.number(),
  minSilenceMillis: z.number(),
  minSpeechMillis: z.number(),
  windowSize: z.number(),
  prerollMillis: z.number(),
});
export const audioASRConfig = z.object({
  enabled: z.boolean().optional(),
  saveAudio: z.boolean().optional(),
  engine: z.string(),
  modelPath: z.string(),
  tokensPath: z.string(),
  language: z.string(),
  useITN: z.boolean().optional(),
  numThreads: z.number(),
  provider: z.string(),
  vad: audioASRVADConfig,
});
export const audioAECConfig = z.object({
  enabled: z.boolean().optional(),
  model: z.string(),
});
export const audioNSConfig = z.object({
  enabled: z.boolean().optional(),
  model: z.string(),
  level: z.string(),
});
export const audioConfig = z.object({
  version: z.number(),
  driver: audioDriverConfig,
  asr: audioASRConfig,
  aec: audioAECConfig,
  ns: audioNSConfig,
});
export type AudioConfig = z.infer<typeof audioConfig>;
export const audioConfigResponse = z.object({
  path: z.string(),
  config: audioConfig,
});
export type AudioConfigResponse = z.infer<typeof audioConfigResponse>;
export const clearASRRecordingsResponse = z.object({
  ok: z.boolean(),
  attachments: z.number(),
  messages: z.number(),
  queuedInputs: z.number(),
  deleteErrors: z.number().optional(),
});
export type ClearASRRecordingsResponse = z.infer<typeof clearASRRecordingsResponse>;
export const audioRuntimeFile = z.object({
  label: z.string(),
  path: z.string(),
  kind: z.string(),
  exists: z.boolean(),
});
export const audioRuntimeStatus = z.object({
  ok: z.boolean(),
  installed: z.boolean(),
  disabled: z.boolean().optional(),
  running: z.boolean(),
  state: z.string(),
  release: z.string(),
  profile: z.string(),
  platformKey: z.string(),
  currentAsset: z.string().optional(),
  assetIndex: z.number().optional(),
  assetTotal: z.number().optional(),
  bytesDownloaded: z.number().optional(),
  bytesTotal: z.number().optional(),
  message: z.string().optional(),
  error: z.string().optional(),
  required: z.array(audioRuntimeFile),
  missing: z.array(audioRuntimeFile),
});
export type AudioRuntimeStatus = z.infer<typeof audioRuntimeStatus>;

export const desktopAboutRow = z.object({
  key: z.string(),
  value: z.string(),
});
export const desktopAboutSection = z.object({
  id: z.string(),
  title: z.string(),
  rows: z.array(desktopAboutRow),
});
export type DesktopAboutSection = z.infer<typeof desktopAboutSection>;
export const desktopAboutResponse = z.object({
  sections: z.array(desktopAboutSection),
});

export const browserTab = z.object({
  id: z.string(),
  sessionID: z.string(),
  targetID: z.string().optional(),
  url: z.string(),
  title: z.string(),
  faviconURL: z.string().optional(),
  mode: z.enum(["headless", "webview", "external"]).optional(),
  canGoBack: z.boolean().optional(),
  canGoForward: z.boolean().optional(),
  createdAt: z.string(),
  updatedAt: z.string(),
});
export type BrowserTab = z.infer<typeof browserTab>;

export const browserBounds = z.object({ x: z.number(), y: z.number(), width: z.number(), height: z.number() });

export const observedBrowserElement = z.object({
  focused: z.boolean().optional(),
  ref: z.string().optional(),
  index: z.number(),
  tag: z.string(),
  text: z.string().optional(),
  href: z.string().optional(),
  role: z.string().optional(),
  ariaLabel: z.string().optional(),
  selector: z.string().optional(),
  inputType: z.string().optional(),
  disabled: z.boolean().optional(),
  selected: z.boolean().optional(),
  value: z.string().optional(),
  optionCount: z.number().int().nonnegative().optional(),
  optionOffset: z.number().int().nonnegative().optional(),
  nextOptionOffset: z.number().int().nonnegative().optional(),
  options: z.array(z.object({label:z.string(), value:z.string(), selected:z.boolean(), disabled:z.boolean()})).optional(),
  bounds: browserBounds,
});

const browserObservationFilter = {
  include: z.enum(["both", "text", "controls", "table"]).optional(),
  query: z.string().trim().min(1).optional(),
  linkFilter: z.string().trim().min(1).optional(),
  mainOnly: z.boolean().optional(),
  wholeBlock: z.boolean().optional(),
};
export const browserObservation = z.object({
  ...browserObservationFilter,
  table: z.object({
    index: z.number().int().nonnegative(), count: z.number().int().nonnegative(),
    name: z.string().optional(), headers: z.array(z.string()), rows: z.array(z.array(z.string())),
    offset: z.number().int().nonnegative(), totalRows: z.number().int().nonnegative(),
  }).optional(),
  observationID: z.string(),
  coordinateSpace: z.literal("viewport_css_pixels"),
  tab: browserTab,
  title: z.string(),
  url: z.string(),
  readyState: z.string(),
  viewport: z.object({ width: z.number(), height: z.number(), devicePixelRatio: z.number(), scrollX: z.number(), scrollY: z.number() }),
  text: z.string(),
  textChars: z.number(),
  textMode: z.enum(["document", "viewport"]).optional(),
  textOffset: z.number().int().nonnegative(),
  nextTextOffset: z.number().int().nonnegative().nullable(),
  truncated: z.boolean(),
  elements: z.array(observedBrowserElement),
  controlTree: z.array(z.object({
    depth: z.number().int().nonnegative(),
    role: z.string().optional(),
    name: z.string().optional(),
    elementIndex: z.number().int().nonnegative().optional(),
  })).optional(),
  unavailableFrames: z.array(z.string()).optional(),
  totalElements: z.number().int().nonnegative(),
  nextOffset: z.number().int().nonnegative().nullable(),
  scrollContainers: z.array(z.object({ ref: z.string().optional(), selector: z.string(), bounds: browserBounds, scrollX: z.number(), scrollY: z.number(), maxScrollX: z.number(), maxScrollY: z.number() })),
});
export type BrowserObservation = z.infer<typeof browserObservation>;

export const browserScreenshot = z.object({
  observationID: z.string(),
  tab: browserTab,
  mime: z.string(),
  dataBase64: z.string(),
  size: z.number(),
  width: z.number().optional(),
  height: z.number().optional(),
  viewportWidth: z.number().optional(),
  viewportHeight: z.number().optional(),
  deviceScaleFactor: z.number().optional(),
  captureBounds: browserBounds,
  capturedAt: z.string(),
});
export type BrowserScreenshot = z.infer<typeof browserScreenshot>;

export const browserActionResult = z.object({
  tab: browserTab,
  action: z.string(),
  result: z.record(z.string(), z.unknown()).nullable(),
});
export type BrowserActionResult = z.infer<typeof browserActionResult>;

export const listBrowserTabsResponse = z.object({
  tabs: z.array(browserTab),
  processMode: z.enum(["headless", "webview", "external"]).optional(),
});

export const backgroundProcess = z.object({
  processID: z.string(),
  turnID: z.string().optional(),
  callID: z.string().optional(),
  status: z.string(),
  running: z.boolean(),
  cwd: z.string(),
  command: z.string(),
  shell: z.string().optional(),
  exitCode: z.number().optional(),
  signal: z.string().optional(),
  verificationWarning: z.object({ code: z.literal("pipeline_exit_status"), message: z.string() }).optional(),
  startedAt: z.string(),
  finishedAt: z.string().optional(),
  reason: z.string().optional(),
  error: z.string().optional(),
  execution: z.enum(["sandbox", "host"]),
  sandboxKind: z.string().optional(),
  sandboxDenied: z.boolean().optional(),
  tty: z.boolean().optional(),
});
export type BackgroundProcess = z.infer<typeof backgroundProcess>;

export const listBackgroundProcessesResponse = z.object({
  processes: z.array(backgroundProcess),
});

export const backgroundProcessOutputChunk = z.object({
  offset: z.number().int().nonnegative(),
  stream: z.enum(["stdout", "stderr"]),
  content: z.string(),
});

export const backgroundProcessLog = z.object({
  process: backgroundProcess,
  output: z.array(backgroundProcessOutputChunk),
  oldestOffset: z.number().int().nonnegative(),
  nextOffset: z.number().int().nonnegative(),
  tailOffset: z.number().int().nonnegative(),
  truncated: z.boolean(),
  hasMore: z.boolean(),
});
export type BackgroundProcessLog = z.infer<typeof backgroundProcessLog>;

export const browserOpenRequest = z.object({ url: z.string().min(1) });
export const browserSyncRequest = z.object({
  targetID: z.string().optional(),
  url: z.string(),
  title: z.string().optional(),
  faviconURL: z.string().optional(),
  canGoBack: z.boolean().optional(),
  canGoForward: z.boolean().optional(),
  historyVisit: z.boolean().optional(),
});
export const browserObserveRequest = z.object({
  ...browserObservationFilter,
  tableIndex: z.number().int().nonnegative().optional(),
  textMode: z.enum(["document", "viewport"]).optional(),
  textOffset: z.number().int().nonnegative().optional(),
  optionOffset: z.number().int().nonnegative().optional(),
  maxTextChars: z.number().optional(),
  maxElements: z.number().optional(),
  offset: z.number().int().nonnegative().optional(),
}).refine(req => req.tableIndex === undefined || req.include === "table", {
  path: ["tableIndex"], message: "tableIndex requires include=table",
}).refine(req => !req.linkFilter || (req.include !== "controls" && req.include !== "table"), {
  path: ["linkFilter"], message: "linkFilter requires text output",
}).refine(req => !req.mainOnly || (req.include !== "controls" && req.include !== "table"), {
  path: ["mainOnly"], message: "mainOnly requires text output",
}).refine(req => !req.wholeBlock || (req.query && req.include !== "controls" && req.include !== "table"), {
  path: ["wholeBlock"], message: "wholeBlock requires a text query",
});
export const browserScreenshotRequest = z.object({
  clip: z.object({
    x: z.number().nonnegative(), y: z.number().nonnegative(),
    width: z.number().positive(), height: z.number().positive(),
  }).optional(),
}).strict();
export const browserClickRequest = z.object({
  observationID: z.string().optional(),
  selector: z.string().optional(),
  x: z.number().optional(),
  y: z.number().optional(),
  method: z.enum(["auto", "pointer"]).optional(),
  button: z.enum(["left", "right"]).optional(),
  clickCount: z.union([z.literal(1), z.literal(2)]).optional(),
  modifiers: z.array(z.enum(["Alt", "Control", "Meta", "Shift", "ControlOrMeta"])).optional(),
});
export const browserTypeRequest = z.object({
  selector: z.string().optional(),
  text: z.string(),
  clear: z.boolean().optional(),
  commit: z.boolean().optional(),
}).refine(input => input.text.length > 0 || input.clear === true, "text or clear is required");
export const browserSelectRequest = z.object({
  selector: z.string().min(1),
  label: z.string().optional(),
  value: z.string().optional(),
  labels: z.array(z.string()).max(100).optional(),
  values: z.array(z.string()).max(100).optional(),
}).refine(input => [input.label, input.value, input.labels, input.values].filter(value => value !== undefined).length === 1, "exactly one of label, value, labels or values is required");
export const browserScrollRequest = z.object({
  selector: z.string().optional(),
  deltaX: z.number().optional(),
  deltaY: z.number().optional(),
  readText: z.boolean().optional(),
  mainOnly: z.boolean().optional(),
  linkFilter: z.string().trim().min(1).optional(),
  maxTextChars: z.number().optional(),
}).refine(req => req.readText || !(req.mainOnly || req.linkFilter || req.maxTextChars), {
  path: ["readText"], message: "mainOnly, linkFilter and maxTextChars require readText",
});

export const listSessionsResponse = z.object({ sessions: z.array(session) });
export const listMessagesResponse = z.object({ messages: z.array(message), hasMore: z.boolean() });
export const listTurnsResponse = z.object({ turns: z.array(conversationTurn), hasMore: z.boolean() });
export const listQueuedInputsResponse = z.object({ queuedInputs: z.array(queuedInput) });
export const patchQueuedInputRequest = z.object({
  text: z.string().optional(),
  parts: z.array(contentPart).optional(),
  status: z.enum(["queued", "editing", "cancelled"]).optional(),
});
export const reorderQueuedInputsRequest = z.object({ clientMessageIDs: z.array(z.string().min(1)) });
export const settingsResponse = z.object({ settings: z.record(z.string(), z.string()) });
export const userPromptResponse = z.object({
  path: z.string(),
  content: z.string(),
  exists: z.boolean(),
});

export const builtinTool = z.object({
  id: z.string(),
  description: z.string(),
  capability: z.enum(["chat", "work", "code"]),
  inputSchema: z.unknown().optional(),
});
export type BuiltinTool = z.infer<typeof builtinTool>;

export const listBuiltinToolsResponse = z.object({ tools: z.array(builtinTool) });

// Whether the Windows command tool can find PowerShell 7; other platforms report not_required.
export const commandShellStatus = z.object({
  state: z.enum(["installed", "missing", "not_required"]),
  path: z.string().optional(),
});
export type CommandShellStatus = z.infer<typeof commandShellStatus>;

export const skill = z.object({
  id: z.string(),
  name: z.string(),
  description: z.string().optional(),
  scope: z.literal("global"),
  source: z.enum(["builtin", "user"]),
  system: z.boolean(),
  path: z.string().optional(),
  iconPath: z.string().optional(),
});
export type Skill = z.infer<typeof skill>;

export const listSkillsResponse = z.object({ skills: z.array(skill) });

export const webToolProvider = z.object({
  name: z.string(),
  apiKey: z.string().optional(),
  apiKeySet: z.boolean(),
});
export type WebToolProvider = z.infer<typeof webToolProvider>;

export const webToolsConfig = z.object({
  searchProvider: z.string().optional(),
  fetchProvider: z.string().optional(),
  providers: z.array(webToolProvider),
});
export type WebToolsConfig = z.infer<typeof webToolsConfig>;

export const pluginEndpointPlatformOverride = z.object({
  url: z.string().optional(),
  command: z.string().optional(),
  args: z.array(z.string()).optional(),
  env: z.record(z.string(), z.string()).optional(),
  headers: z.record(z.string(), z.string()).optional(),
});

export const pluginEndpointURLConfig = z.object({
  label: z.string(),
  description: z.string().optional(),
  placeholder: z.string().optional(),
  required: z.boolean().optional(),
});

export const pluginEndpoint = z.object({
  adapter: z.literal("email").optional(),
  widgetWrites:z.boolean().optional(),
  kind: z.enum(["rest", "graphql", "mcp"]),
  transport: z.enum(["stdio", "streamable_http"]).optional(),
  url: z.string().optional(),
  urlConfig: pluginEndpointURLConfig.optional(),
  command: z.string().optional(),
  args: z.array(z.string()).optional(),
  env: z.record(z.string(), z.string()).optional(),
  headers: z.record(z.string(), z.string()).optional(),
  platforms: z.record(z.string(), pluginEndpointPlatformOverride).optional(),
  description: z.string().optional(),
});
export type PluginEndpoint = z.infer<typeof pluginEndpoint>;

export const pluginMCPOverride = z.object({
  transport: z.enum(["stdio", "streamable_http"]).optional(),
  url: z.string().optional(),
  command: z.string().optional(),
  args: z.array(z.string()).optional(),
  env: z.record(z.string(), z.string()).optional(),
  headers: z.record(z.string(), z.string()).optional(),
});
export type PluginMCPOverride = z.infer<typeof pluginMCPOverride>;

export const pluginMCPOverrideResponse = z.object({
  configured: z.boolean(),
  override: pluginMCPOverride,
});
export type PluginMCPOverrideResponse = z.infer<typeof pluginMCPOverrideResponse>;

export const pluginSkillRef = z.object({
  id: z.string().optional(),
  name: z.string().optional(),
  description: z.string().optional(),
  path: z.string(),
});
export type PluginSkillRef = z.infer<typeof pluginSkillRef>;

export const pluginSkillDetail = pluginSkillRef.extend({
  content: z.string(),
});
export type PluginSkillDetail = z.infer<typeof pluginSkillDetail>;

export const pluginToolRef = z.object({
  name: z.string(),
  description: z.string().optional(),
});
export type PluginToolRef = z.infer<typeof pluginToolRef>;

export const pluginIconThemeColor = iconThemeColor;
export type PluginIconThemeColor = z.infer<typeof pluginIconThemeColor>;
export const pluginIconSpec = iconSpec;
export type PluginIconSpec = z.infer<typeof pluginIconSpec>;

export const pluginSessionLogin = z.object({
  endpoint: z.string(), path: z.string(), encoding: z.enum(["form", "json"]),
  inputs: z.array(z.object({ id: z.string(), label: z.string().optional(), secret: z.boolean().optional(), required: z.boolean().optional() })),
  parameters: z.record(z.string(), z.string()).optional(),
  bodyFields: z.record(z.string(), z.string()), outputs: z.record(z.string(), z.string()),
  accountInput: z.string().optional(), successField: z.string().optional(), errorCodeField: z.string().optional(),
  challenges: z.record(z.string(), z.array(z.string())).optional(), expiresInField: z.string().optional(),
});

export const pluginAuthMethod = z.object({
  session: pluginSessionLogin.optional(),
  id: z.string().optional(),
  type: z.string(),
  provider: z.string().optional(),
  label: z.string().optional(),
  default: z.boolean().optional(),
  prefix: z.string().optional(),
  header: z.string().optional(),
  tokenExchange: z
    .object({
      url: z.string(),
      bodyFields: z.record(z.string(), z.string()),
      accessTokenField: z.string(),
      expiresInField: z.string().optional(),
      tokenType: z.string().optional(),
    })
    .optional(),
});
export const pluginAuthConfig = z.object({
  required: z.boolean().optional(),
  methods: z.array(pluginAuthMethod).optional(),
});

export const pluginConnectionFieldInject = z.object({
  target: z.string(),
  name: z.string().optional(),
  methods: z.array(z.string()).optional(),
});

export const pluginConnectionField = z.object({
  id: z.string(),
  label: z.string().optional(),
  description: z.string().optional(),
  placeholder: z.string().optional(),
  required: z.boolean().optional(),
  secret: z.boolean().optional(),
  inject: z.array(pluginConnectionFieldInject).optional(),
});
export const pluginConnectionBindings = z.object({ bindings: z.record(z.string(), z.string()), legacyBindings: z.record(z.string(), z.string()).optional() });
export type PluginConnectionBindings = z.infer<typeof pluginConnectionBindings>;
export const pluginConnectionConfig = z.object({
  selection: z.enum(["user", "single_active", "automatic"]).optional(),
  fields: z.array(pluginConnectionField).optional(),
});

export const pluginDefinition = z.object({
  apiVersion: z.string().optional(),
  kind: z.enum(["plugin", "mcp"]),
  id: z.string(),
  name: z.string(),
  version: z.string().optional(),
  description: z.string().optional(),
  icon: pluginIconSpec.optional(),
  auth: pluginAuthConfig.optional(),
  connection: pluginConnectionConfig.optional(),
  endpoints: z.record(z.string(), pluginEndpoint).optional(),
  skills: z.array(pluginSkillRef).optional(),
  tools: z.array(pluginToolRef).optional(),
  path: z.string().optional(),
  sourceURL: z.string().optional(),
  packageSHA256: z.string().optional(),
  source: z.enum(["builtin", "installed"]),
  runtime: z.string().optional(),
  enabled: z.boolean(),
  canUninstall: z.boolean(),
  requiredMode: z.enum(["chat", "work", "code"]),
  defaultSkillID: z.string().optional(),
});
export type PluginDefinition = z.infer<typeof pluginDefinition>;

export const pluginLibrarySource = z.object({
  id: z.string(),
  url: z.string(),
  official: z.boolean(),
});
export type PluginLibrarySource = z.infer<typeof pluginLibrarySource>;
export const pluginSourcesResponse = z.object({ sources: z.array(pluginLibrarySource) });

export const installPluginRequest = z.object({
  pluginID: z.string().optional(),
  pluginVersion: z.string().optional(),
  packageJSON: z.string().min(1),
  packageSHA256: z.string().optional(),
  sourceURL: z.string().optional(),
});

export const pluginConnection = z.object({
  id: z.string(),
  name: z.string().optional(),
  pluginID: z.string(),
  authType: z.string().optional(),
  authMethodID: z.string().optional(),
  authVariant: z.string().optional(),
  tokenSet: z.boolean(),
  account: z.object({
    id: z.string(),
    login: z.string(),
    name: z.string().optional(),
    avatarURL: z.string().optional(),
    type: z.string().optional(),
  }).optional(),
  reauthorizationRequired: z.boolean().optional(),
  header: z.string().optional(),
  fields: z.record(z.string(), z.string()).optional(),
  secretFieldsSet: z.record(z.string(), z.boolean()).optional(),
  endpointURLs: z.record(z.string(), z.string()).optional(),
  endpointInsecureTLS: z.record(z.string(), z.boolean()).optional(),
  prefix: z.string().optional(),
  username: z.string().optional(),
  createdAt: z.string().optional(),
  updatedAt: z.string().optional(),
});
export type PluginConnection = z.infer<typeof pluginConnection>;

export const pluginSessionLoginResponse = z.discriminatedUnion("status", [
  z.object({ status: z.literal("success"), connection: pluginConnection }),
  z.object({ status: z.literal("challenge"), code: z.string(), inputs: z.array(z.string()) }),
  z.object({ status: z.literal("error"), code: z.string() }),
]);

export const pluginMCPTool = z.object({
  name: z.string(),
  providerName: z.string().optional(),
  title: z.string().optional(),
  description: z.string().optional(),
  inputSchema: z.unknown().optional(),
});
export type PluginMCPTool = z.infer<typeof pluginMCPTool>;

export const pluginMCPEndpointStatus = z.object({
  pluginID: z.string(),
  endpointName: z.string(),
  connectionID: z.string().optional(),
  transport: z.string().optional(),
  configured: z.boolean().optional(),
  status: z.string(),
  error: z.string().optional(),
  tools: z.array(pluginMCPTool).optional(),
});
export type PluginMCPEndpointStatus = z.infer<typeof pluginMCPEndpointStatus>;

export const pluginMCPStatusResponse = z.object({
  pluginID: z.string(),
  endpoints: z.array(pluginMCPEndpointStatus),
});
export type PluginMCPStatusResponse = z.infer<typeof pluginMCPStatusResponse>;

export const listPluginsResponse = z.object({ plugins: z.array(pluginDefinition) });
export const pluginMCPConfigRequest = z.object({
  configJSON: z.string().min(1),
  name: z.string().optional(),
});
export const pluginMCPConfigResponse = z.object({ configJSON: z.string() });
export const importMCPPluginsResponse = z.object({ plugins: z.array(pluginDefinition) });
export const listPluginConnectionsResponse = z.object({ connections: z.array(pluginConnection) });

export const startPluginOAuthRequest = z.object({
  pluginID: z.string().min(1),
  authMethodID: z.string().optional(),
  connectionID: z.string().optional(),
  connectionName: z.string().optional(),
  fields: z.record(z.string(), z.string()).optional(),
  endpointURLs: z.record(z.string(), z.string()).optional(),
  endpointInsecureTLS: z.record(z.string(), z.boolean()).optional(),
});
export const startPluginOAuthResponse = z.object({
  authorizationURL: z.string().url(),
});

export const completePluginOAuthRequest = z.object({
  provider: z.string().min(1),
  ticket: z.string().optional(),
  state: z.string().min(1),
  error: z.string().optional(),
});

export const patchWebToolsRequest = z.object({
  searchProvider: z.string().optional(),
  fetchProvider: z.string().optional(),
  providers: z
    .record(
      z.string(),
      z.object({
        apiKey: z.string().optional(),
      }),
    )
    .optional(),
});

// 409 响应体:submit → turn_running;cancel → no_running_turn;
// POST /providers 重名 → profile_exists
export const conflictResponse = z.object({
  error: z.enum(["turn_running", "no_running_turn", "profile_exists"]),
});

// Remote access control stays loopback/startup-token guarded. Electron exposes
// only scoped pairing requests and authenticated whitelisted business methods.
// LAN origins are HTTP IPv4; relay origins are HTTPS. The gateway supplies exact origins.
export const remoteScope = z.object({ mode: z.enum(["lan", "relay"]), origin: z.string() });
export const remoteDevice = remoteScope.extend({
  id: z.string(), name: z.string(), createdAt: z.string(), expiresAt: z.string(),
});
export const remotePairing = remoteScope.extend({
  id: z.string(), expiresAt: z.string(),
});
export const remoteAccess = z.object({
  desktopID: z.string(), lanHostname: z.boolean().optional(), devices: z.array(remoteDevice), pairings: z.array(remotePairing),
});
export const remotePairingCode = z.object({ id: z.string(), code: z.string(), expiresAt: z.string() });
export const remotePairingRequest = remoteScope.extend({ code: z.string(), deviceName: z.string() });
export const remotePairingClaim = z.object({ token: z.string(), device: remoteDevice });
export const remoteAuthorizeInput = remoteScope.extend({ token: z.string() });
export const remoteAuthorization = z.object({ desktopID: z.string(), device: remoteDevice, canSetApprovalMode: z.boolean().optional() });
export const remoteModels = z.object({ models: z.array(z.object({
  provider: z.string(), model: z.string(), label: z.string().optional(),
  providerLabel: z.string(), providerBrand: z.string().optional(), providerProtocol,
  configuration: providerModel,
})), agents: z.array(z.object({ id: z.string(), displayName: z.string() })).optional() });
export const remoteChanged = z.object({deviceID: z.string().optional(), pairingID: z.string().optional()});
export type RemoteModel = z.infer<typeof remoteModels>["models"][number];
export type RemoteDevice = z.infer<typeof remoteDevice>;
export type RemotePairing = z.infer<typeof remotePairing>;
export type RemoteAccess = z.infer<typeof remoteAccess>;

// Automatic selection is reserved; the daemon currently rejects it.
export const sessionPluginConnection = z.object({
 pluginID: z.string(), selection: z.enum(["user", "single_active", "automatic"]),
 connectionID: z.string().optional(), required: z.boolean(), connections: z.array(pluginConnection),
});
export type SessionPluginConnection = z.infer<typeof sessionPluginConnection>;

