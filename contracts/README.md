# Public client contracts

## Extension compatibility and Hub sources

Widget SDK and Plugin API are independent stable semantic versions. Their current
versions are `widget.json.sdkVersion` and `plugin.json.apiVersion` (Widget SDK 1.2.0 and Plugin API 1.3.0).
An extension declares the minimum version it needs; the host accepts the same
major with a requirement no newer than its own version. Compatible additions
increment minor, compatible fixes increment patch, and breaking changes increment
major. Preview channels belong to extension releases, not API version syntax.
Do not add a Pudding application-version requirement.

Legacy Widget SDK `"1"` maps to 1.0.0; legacy plugins without `api_version` use
1.0.0, and existing catalog `pudding_plugin: "^1.0.0"` remains accepted. This does
not retroactively certify every historical package against every old host.
Widget source and distribution SDK declarations must agree. Plugin package v2
records `plugin.api_version`, matching `plugin.yaml.api_version`; package v1 stays
readable. Installation rejects unsupported requirements before replacement.
Installed incompatible widgets cannot execute and show an update instruction;
plugins stay listed but cannot enable or resolve endpoints. Files, connections,
storage and saved enablement preferences remain intact. Build receipts describe
the actual compiler SDK and must match the running host; they are not minimum
package requirements.

`hub.mjs`/`hub.d.mts` define the public root Hub index. Each stable source ID has
one current catalog per type. Persisted source references contain the index URL
and `source` query parameter, not the catalog directory. Only the index resolves
that identity to its current download URL. Existing official install ownership
is retained through exact aliases; another index or source ID cannot adopt it.
The Hub keeps a generated copy of this public validator for PR checks without
requiring access to a separate Core checkout.

`runtime.json` is the single source for `protocolVersion` and browser capacity limits.
The Go daemon embeds it through this package; desktop generates `web/contracts/` from the same pinned revision.
`api.ts` and `events.ts` are the TypeScript/Zod client validation definitions for the REST and SSE protocol.
Server structs and lifecycle semantics remain owned by core; verify both sides when changing a wire field.

Paired Relay devices receive `canSetApprovalMode` in their authorization.
They can set `approvalMode` to `ask`, `auto` or `full` on session creation or
PATCH. LAN devices can still resolve individual requests. After a mode change,
`session.approval.changed` tells clients to refresh the session and its inherited
approvals. This live event has no sequence number.

For `local_agent:codex`, `codexAccountID` identifies a saved registration.
Pass it alongside the provider and model on session creation or PATCH.
The session, `executionModel`, `approvalModel` and Git commit message request can
each specify their own registration. A chat account change leaves the global
default, already queued turns and running turns unchanged. Each registration
keeps its own Codex thread. An unavailable explicit registration requires
reconnecting or choosing another account. A reviewer following the conversation
uses that turn's account. Older explicit reviewer and Git selections without an
account ID continue to use the default.

Desktop clients can set `approvalModel` on session creation or PATCH. AI approval
is off by default and only runs in `auto` mode. Set `approvalModel: {enabled: true}`
to follow the conversation model, or include both `provider` and `model` to pick
a reviewer. PATCH replaces the object when present and preserves it when omitted.
Send the same pair with `enabled: false` to remember a selection without using it.
When AI approval is off or the reviewer cannot approve a pending action, Pudding
asks the user. Child sessions inherit their parent's approval policy.
For `ask` and `deny`, the optional `approval.requested.payload.modelReview.reason`
gives a brief explanation from the reviewer. The same text remains available as
`approval.review.reason` on the tool event and saved result after the user decides.

For ACP tool calls, `turn.tool` events and the stored `tool_use` part carry
an optional `toolKind` for display. It is the latest category supplied by the
agent, independent of the original name, arguments and permission decision.
Clients must tolerate absent and unfamiliar categories.

In ordinary generic ACP chats, `auto` allows verified reads of regular files
inside authorized roots once. Such approvals carry `source: "rule"` and
`reason: "safe_read"`. Generic ACP chats require an explicit reviewer on
the session for AI approval. Without an enabled provider and model pair,
commands and edits that need approval go to the user.
Manual fallbacks expose a policy code in `payload.approvalReason` while pending
and `approval.reason` on completion. Agent commands run outside Pudding's sandbox.

Project Git adds independent `POST /sessions/:id/project/git/fetch`, `/pull` and
`/push` operations. They reuse `projectGitRootRequest` and return `projectGitStatus`.
Fetch refreshes Git's configured default remote (including the current branch's
non-origin upstream) without changing working files; a repository without any
remote returns `git_remote_unavailable`. Pull fetches and fast-forwards only,
without pushing. Push sends existing commits and does not require a clean
worktree. Pull and push require an upstream; first publication still uses
`/publish`. `/sync` retains its pull-then-push behavior for existing clients.
Status reads remain local and do not fetch: ahead/behind compare the locally
known upstream refs, not a freshly queried remote. Optional `upstreamMissing`
indicates that the configured upstream cannot be resolved locally, for example
after a successful fetch prunes a deleted remote branch. Preserve `upstream`
and do not display its unavailable comparison as zero ahead/behind. Git API errors include an
optional bounded `detail`, with URL credentials, queries and fragments removed.
Operation failures use `git_fetch_failed`, `git_pull_failed` or `git_push_failed`;
existing precondition and timeout codes remain unchanged. Clients should refresh
local status after failures because an earlier operation may already have
completed, such as the pull before a failed sync push. This is an additive API
extension; request schemas, handshake version and database schema are
unchanged.

Project code sessions accept an optional `executionModel` on create or update.
It holds a provider, model and optional reasoning effort. Setting `disabled: true`
pauses execution and can retain the selection. Each queued turn snapshots both
roles. Local agent catalogs advertise `canPlan` and `canExecute` independently.
An omitted flag leaves that role unavailable. API models need tool support.
The primary model can complete small tasks directly under normal approvals.
Only a submitted plan starts the executor. After handoff the primary model
reviews the receipt without write access for the rest of the turn. Usage
totals cover both roles, while the context window tracks the primary model.

Session usage separates `contextUsedTokens` from `contextEstimatedTokens`.
For API models, used tokens are the latest matching provider/model request's
reported input plus output, while estimated tokens describe the next request.
For local agents, used tokens come from their context occupancy report.
When only a fraction is available, `contextUsageRatio` is in [0, 1]. It can
drive a progress indicator without inventing token counts or a window size.
`contextUsedTokens: null` means no measurement is available; it is not zero.
This is a reported snapshot, so edits and tools can change the next request
estimate before another usage report arrives. Successful compaction invalidates
the pre-compaction snapshot until the next normal request reports usage.
Compaction costs still count toward session totals and, when performed within
an active conversation turn, that turn's total. They do not replace the normal
request snapshot or its input calibration.

`builtin_browser_press_key` and `/browser/tabs/press-key` accept either a single
`key` with optional `modifiers` and positive `repeat`, or a `sequence` of such
steps. A step can also contain just `text` (ASCII letters, digits and spaces),
e.g. `{"sequence":[{"key":"Backspace","repeat":5},{"text":"dual"}]}`.
The host validates at most 64 expanded presses before focusing the optional
selector once. Each key follows the current focus. Batch results report
`count` and delivery status. Check the page before retrying interrupted input.

Protocol 69 adds persisted `ConversationTurn.localAgentContext` and the
`turn.local_agent_context` SSE event for automatic ACP context handoff.
Submission no longer accepts `localAgentHandoff` or returns a handoff confirmation.

Protocol 68 extends browser click with `button` (`left`/`right`), `clickCount`
(1/2, double click is left-only), and keyboard `modifiers` including ControlOrMeta.
Select accepts exactly one of label/value/labels/values; arrays replace the full
selection of a native multiple select and an empty array clears it. Validation
precedes mutation and the complete selected set is read back.
`/browser/tabs/drag` / `builtin_browser_drag` accepts source/target objects with
an observed selector or x/y plus observationID, optional frameID/windowID,
modifiers and durationMs (100..2000, default 400). Both endpoints must belong to
the same frame/window. Use refs for loaded offscreen elements. The browser keeps
visible endpoints in place, scrolls before pressing when both can fit, and scrolls
while dragging for longer distances. Coordinates are validated before scrolling.
Pointer capture and native HTML5 drag data are supported.
Cross-frame/window dragging is unsupported. File upload uses the upload tool. Cancellation
balances mouse release, cancels native dragging and removes drag interception.
An interrupted gesture is never automatically replayed. Core and Desktop must
be updated together; older click and scalar select requests remain valid.

Protocol 67 adds `/browser/tabs/dialog` / `builtin_browser_dialog`: inspect the
current alert/confirm/prompt or respond using its exact dialogID and an explicit
accept boolean. promptText preserves the distinction between omitted and empty.
The route bypasses the blocked page's command queue. `browser_dialog_open` means
an action may already have run; inspect/respond, then verify without replaying.
IDs are scoped to tab/window/session, change for consecutive dialogs, and expire
when the dialog is dismissed, navigated away from, or destroyed. beforeunload
continues to use the existing close flow.

Protocol 66 adds `/browser/tabs/hover` / `builtin_browser_hover`, using a trusted
pointer move without pressing any button. The hover lifecycle prepares/restores
the browser surface, including frame and popup targets.
`wait` adds `newTab` / `newWindow`, requiring `knownIDs` from before the triggering
action (an explicit empty array is valid). Matches are scoped to the opener and
return `targets[]`; an optional URL filter is exact. Read-only CSS/text/URL waits
follow an iframe's native FrameTreeNode across renderer swaps and return its
current frameID. Removed/replaced frames and stale element refs still fail;
input is never replayed to recover from navigation.
Core and Desktop must be updated together.

Protocol 65 adds explicit `frameID` / `windowID` browser targets. Observe returns
native frame IDs (including cross-origin/OOPIF) and session/tab-owned popup IDs.
Observe, click, type, select, scroll, key and wait accept both target fields;
screenshot accepts windowID and defaults to that window's full viewport. Close with
windowID closes only that popup and never deletes its owning tab's persisted state.
Popup targets are live-only: closing the owning tab/session releases them. Refs are
scoped to their document; stale/detached frames fail instead of falling back.
Core and Desktop must be updated together.

Protocol 64 adds managed browser `press-key` and `wait` bridge endpoints and
`builtin_browser_press_key` / `builtin_browser_wait` tools. Keys use paired CDP
down/up events with optional modifiers and target focus. Waits support visible,
hidden, text, textAbsent, exact url and urlChanged conditions (default 5s, cap 15s).
Bridge disconnects cancel pending work and polling. Already dispatched input is
not rolled back; cancelled/uncertain actions must not be replayed blindly.
Core and Desktop must be updated together.

Protocol 63 adds `GET`/`PUT /sessions/{id}/directories` with `{rootDirs: string[]}`
for durable conversation folder consent. New paths must be absolute existing
folders; an empty list revokes saved conversation directories. This does not
change project roots, current-turn consent or command-approval lifetimes.
`session.directories.changed` invalidates directory, file and Git snapshots;
capability approvals also refresh these snapshots. Project browser roots include
`sources` (`project`, `session`, `turn`, `scratch`), retaining all sources when
paths overlap. Tools and file/search/Git APIs share this effective root set even
without a project binding. Schema 61 migrates assistant-bound project roots to
conversation consent and unbinds the assistant, deleting only unused project
records. Future assistant opens never provision or bind a default project.

For `GET /sessions/{id}/turns` and `GET /sessions/{id}/turns/{turnID}`,
clients can send `Accept: application/json; format=compact-turns`. A single-part
`tool_result` message may then omit `text` when it exactly matches nonempty
`parts[0].content`. Restore that value before validating the standard turn
schema. The default response includes `text`, as do older servers.

`GET /sessions/{id}/turn-outline` returns chronological turn IDs, retry parents,
timestamps and bounded prompt/answer excerpts (512 characters each). It does not
return message parts, tool results or file diffs. Clients fold retry attempts into
the original input's navigation position and load full turns only for reading.

The optional `topicTitle` marks the start of a topic at that turn. It is projected
from successful canonical `builtin_set_turn_topic` results; absence means inherit
the latest marker, without backfilling earlier turns. No marker means unclassified
history. Titles are bounded to 80 characters. The current topic is supplied as
model-context metadata even after compaction. Calls/results stay in canonical
history but are omitted from model-history replay and transcript tool rows.
`builtin_set_turn_topic` and `builtin_set_next_prompt` may both follow the answer
in one response; the engine saves both and ends without another model request.
The complete answer is preserved. Explicit user requests override the optional
metadata-call default; topic markers still apply only to the current turn.
Current-topic context includes `startMessageID` and `startedAt` for history lookup.
Next-prompt suggestions remain unsent drafts, including after Tab acceptance.
No database migration is needed. Long topics use multiple groups of at most ten
turns; a new marker restarts grouping and may leave a shorter preceding group.

Browser observations default to `include: "both"`. Use `"text"` to read text
without building the control tree, or `"controls"` for actions without repeating
document text. The omitted section has empty data in the API response.

Set `mainOnly: true` to read text in the first visible `main` or `role=main`
of the selected document. Without a main landmark the scope is the body.
Both scopes omit navigation, complementary landmarks and site headers and
footers. The control tree is unaffected. Keep this option when paging.

With `include: "text"` or `"both"`, set `linkFilter` to a literal, case-sensitive
substring of the resolved URL. For example, `"/status/"` adds post URLs beside
their timestamps. `"*"` selects all HTTP(S) links with rendered text. The filter
only controls appended URLs. Omit it for plain text. Each URL appears as
`label <https://example.org/path>` and counts toward the text budget. Keep
`linkFilter` when paging or expanding a query excerpt.

Use `include: "table"` for one loaded HTML table or ARIA table/grid. The
zero-based `tableIndex` defaults to 0. Read `table.count` to discover other
tables. The result includes optional `name`, `headers`, `rows`, `offset` and
`totalRows`. A query filters data rows before pagination. Keep the index and
query and pass `nextOffset` as `offset` until null. In table mode `maxElements`
limits rows (default 30, maximum 100). Reading never loads more rows by scrolling.

Optional `query` matches a literal phrase ignoring case and differences in
whitespace. Filtering happens before pagination in the loaded document or
specified frame. It finds controls by name, displayed text, placeholder,
role (including `textbox` for rich text editors) or HTML tag such as `textarea`.
Matching a record such as an order number can also locate actions in its row
or list item. By default text matches return nearby excerpts, merging overlaps. Each
`[source offset]` is the start of that excerpt in the unfiltered text. To
expand it, remove `query` and pass the number as `textOffset` in the same
`textMode`. With a query, text counts and cursors refer to the joined excerpts
and control indices refer to the filtered list. Keep the query for pagination
and option reads. Restart both cursors when changing the query.

When history readback is available, the model sees the first 200 characters
of longer control `href` values followed by `…`. The original observation
keeps the full URL. Use the control ref to click or `result_ref` to read it.

With a text query, `wholeBlock: true` returns each matching article, list item,
comment or ordinary text block once. Blank lines separate matches. There are
no source offsets in this mode. The cursor counts characters in the joined
matches. A block that exceeds a page can be continued on the next page.
Viewport mode only matches the visible portion of each block.

Browser observations add `offset` (default 0), `totalElements`, and nullable
`nextOffset`. Controls intersecting the viewport precede offscreen controls, with
DOM order preserved within each group. Follow `nextOffset` until null; restart
from offset 0 after scrolling or page changes. Each page remains bounded to 100
controls. This is an additive browser API/tool extension with no schema migration.

Native select options are separate from page text. By default, lists with up to
10 options include all choices. Longer lists include only selected choices and
`nextOptionOffset: 0`. To enumerate one list, use its control index as `offset`,
`maxElements: 1`, and `optionOffset: 0`. Each returned select then includes its
`optionOffset` and up to 50 choices in DOM order. Follow `nextOptionOffset` while
present. Use the default observation to check the entire selection.

Text pages use an independent `textOffset` (default 0) and nullable `nextTextOffset`.
`textMode` defaults to `document`. Select `viewport` to read text intersecting the
current view, including scrolled containers. Both modes read open shadow roots,
assigned slots and accessible same-origin frames in rendered order. `textChars`
counts Unicode code points in the selected scope. `maxTextChars` defaults to
6,000 and is capped at 20,000. `truncated` indicates more text after this page.
Offsets past the end return an empty page at the current length. Each call reads
the live document, so reset after content changes or a change of view in viewport mode.

Scroll with `readText: true` to return the resulting viewport text alongside
`moved` in the action's `result`. The same `mainOnly`, `linkFilter` and
`maxTextChars` options apply. To continue a truncated viewport use observe
with `include: "text"`, `textMode: "viewport"`, the same filters and
`textOffset` set to `nextTextOffset`. A normal scroll returns only motion data.

Observations containing controls and viewport screenshots provide `observationID`.
Text-only and table-only observations leave it empty. Top-level observations declare
`coordinateSpace: "viewport_css_pixels"`. Coordinate clicks must pass
the matching ID and are rejected after detected document, viewport or scroll changes.
Prefer element refs, which are checked against node identity independently.
Screenshots accept an optional `clip` with nonnegative `x`, `y` and positive
`width`, `height` in viewport CSS pixels. The origin must be in view. The host
clips at the right and bottom edges before model resizing. Map image points
using the returned `captureBounds` origin and size, including at non-default zoom.
`POST /sessions/{id}/browser/tabs/{tabID}/select` and `builtin_browser_select` accept
`selector` plus exactly one of `label` or `value` (including an empty option value),
or `labels`/`values` arrays for native multiple-select controls. Observe exposes bounded native options and ARIA
combobox/listbox/option controls; custom options are activated by their observed ref.
Type accepts `commit:true` to dispatch change and blur, and `text:"",clear:true`
to clear a field. Type/select read back the field and reject mismatches. Action
results distinguish `delivered:true` from `effect:"unverified"`; verify business
outcomes through a subsequent observation. Core and Desktop must be updated together.

Form observations additionally expose `accessibleName` (resolved from ARIA label
references, ARIA labels, native labels, then control text/title/placeholder),
`placeholder`, and live `checked`, `indeterminate`, `expanded`, and `readOnly`
states when applicable. Explicit false and empty values survive the Electron/Core
boundary. Non-secret native input, textarea and select `value` previews are bounded
to 160 characters; `valueTruncated:true` means the preview is not a complete value.
Password and file values are omitted. Name resolution follows the element's own
document/shadow root; this is DOM metadata, not a complete accessibility-tree dump.

`builtin_browser_wait` supports `enabled`/`disabled`, `checked`/`unchecked`,
`expanded`/`collapsed`, `value`, and `valueChanged` in addition to existing conditions.
These require `selector`; value waits also require `value`, including an empty
string. `value` compares the exact current value, while `valueChanged` compares
against the complete previous value supplied by the caller, never a truncated
observation. Unsupported/password/file targets reject value waits. Missing targets
do not satisfy form-state conditions, and mixed checkboxes satisfy neither checked
nor unchecked. `enabled` also requires visibility; it does not imply editability.

Text waits traverse rendered content in open Shadow DOM, assigned slots and
same-origin frames, with whitespace normalized on both sides and hidden content
excluded. Use `frameID` for cross-origin documents. `textAbsent` cannot succeed
merely because the matching text is inside an open shadow root. Timeouts and
cancellation retain the existing no-input/no-replay behavior. These are additive
browser tool/bridge changes without a database migration; update Core and Desktop
together. Local integration uses Desktop's `make desktop-dev-local` until the new
Core revision is pinned for release.

Renderer loss or unresponsiveness invalidates both running and queued browser
operations. The private bridge reports `browser_renderer_crashed`,
`browser_renderer_unresponsive`, `browser_debugger_detached`, or
`browser_page_closed` as non-retryable errors. If input was already dispatched,
the result is `browser_action_outcome_unknown`: never replay the action.
After recovery or a debugger disconnect, obtain fresh element refs and coordinate
observation IDs. Explicit page recovery starts a fresh navigation instead of
resubmitting a previous POST; other pages sharing a terminated renderer require
their own explicit recovery.

`builtin_browser_upload` selects files through native Chromium file input handling,
including hidden inputs, open Shadow DOM and explicit iframe/popup targets. Sources
are session-owned attachments (`source:attachment`, `attachmentKey`) or authorized
project files (`source:project`, `path`), never arbitrary host paths. Core snapshots
regular files privately before dispatch: at most 10 files, 20 MiB each and 100 MiB
total, retaining attachment display names when present in session metadata.
These snapshots follow session-artifact retention so later source edits do
not change the selected data. Directory upload is unsupported. Observe includes
file-input `multiple`, `hidden`, `accept`, `directory` and selected file metadata;
file contents and native input paths remain omitted. Selection may immediately
trigger a website upload. `delivered:true,effect:unverified` confirms selection only;
verify the website result separately, and never replay uncertain delivery.

`builtin_browser_downloads` supports `list`, `wait` and `cancel`, scoped to the caller's
session and optionally `tabID`/`windowID`. Capture IDs with `list` before triggering
an export, then `wait` with `knownIDs`, or wait for an exact `downloadID`. Waiting
ends on a matching terminal state (`completed`, `failed`, `cancelled`), not necessarily
success; timeout/cancellation stops the wait without cancelling the transfer.
Explicit `cancel` requires a download ID. Progress exposes received/total bytes;
only completed downloads expose a saved `path`. Managed-browser downloads save
automatically under the OS Downloads/Pudding directory, in unique subdirectories
so same-name files cannot overwrite each other. Closing a source tab/popup cancels
active transfers. Failed/cancelled partial files are removed; cleanup errors remain
visible in the record. Interrupted downloads fail without automatic resume/retry.
Desktop persists download history across restarts, retaining the latest 500 ended
records across sessions plus all active transfers. Evicting a record never deletes
completed files. After an unexpected stop, unfinished transfers are marked failed,
their known partial files are cleaned up, and no transfer is automatically replayed.
The desktop download panel shows records for the current conversation, including
closed source tabs/popups, and checks saved-file availability before revealing it.
Saved paths do not bypass normal directory authorization for file reads.
This adds authenticated private bridge routes `/browser/tabs/upload` and
`/browser/downloads`, without a database migration. Update Core and Desktop together.

Adjacent built-in file read/slice/list/search calls execute in batches of at most
four, retaining authorization/resource checks and canonical result order. Other
calls remain sequential barriers. Cancellation retains dispatched results and
prevents later batches. Four identical failed batches stop the turn with
`repeated_tool_failure:`; a model reminder follows the third. Successful calls,
changed arguments/outcomes and new user/child input reset the counter; commentary
alone does not. Foreground nonzero exits count when their output is not truncated;
background process starts and process polling do not. The counter exists only in
the current turn.

`builtin_command_run` adds optional `mutation_paths` for up to 256 exact project
files expected to change during a foreground command. Relative paths use the
initial cwd; absolute paths may name another authorized root. Directories, globs
and background use are rejected. Approval and execution validate the declarations;
`mutationPaths` in their results contains resolved file paths, not a list of changes.
The existing tracker takes before/after snapshots of these exact files, without
expanding a missing path into a directory scan. Net changes survive process failure
and reuse existing turn diff/undo/redo, with command-observed attribution. The
metadata neither grants access nor restricts writes and does not alter reusable
command approval identity. Static targets and already-tracked files remain observed.
No database migration is required.

Coding-result completeness is an additive extension. Project search responses and
`builtin_file_search` expose `complete` and `skipped` reason counts; clients must not
treat an incomplete zero-match result as proof that no match exists. Foreground
`builtin_command_run` may return `outputFiles` descriptors for stdout/stderr when
canonical output exceeds 64 KiB. Descriptors include temp-scope readback paths,
saved/total byte counts, completeness and an optional failure/limit reason. Output
files are capped at 8 MiB per stream and 64 MiB per session and removed on session
deletion; scratch cleanup preserves them. Model previews retain these descriptors.
Provider output-limit termination now emits `turn.failed` with the error prefix
`output_limit_exceeded:` rather than `turn.completed`; saved partial content and
completed tool results remain available to the existing retry continuation. No
database migration or new turn status is required.

Protocol 55 adds optional host-only `modelOutput` declarations and canonical
`mcpResult` envelopes to tool-result content parts, plus `modelOutput` on widget
notifications. Widget SDK 1.2.0 supports the declaration on `defineInterface`
(relative to its return value) and `interaction.notify` (relative to the notice).
The declaration never becomes part of a model's tool input schema.

`tool_output_text_enabled` is a default-on conversation display setting; an explicit
false value remains an opt-out. A new turn freezes
it into model configuration; changing it does not alter an in-flight turn or its
restart continuation. External MCP calls read the current setting per call.
Canonical output and declarations are stored even when disabled. Older records
without a declaration keep their previous presentation. See
[tool result text presentation](../docs/context-working-set.md#工具结果文本展开).

The assistant editor submits one explicit `PUT /assistant` without an edit group:
name and appearance are committed atomically, and an appearance change records the
previous outfit in history. Draft selections, restores and closing do not write.
Favorites remain independent and may store an unapplied draft. Profile writes still
include the retained user name and communication preference under revision checking.

`builtin_assistant_user_name` sets or clears the preferred form of address with
`{name}`. Like rename and memory tools it is exposed and executable only in the fixed
assistant conversation, not ordinary or child conversations. It preserves appearance,
history and memory and uses the existing profile revision. Communication preferences
are managed through `builtin_assistant_memory` using `communication_preference`.
No new wire fields or schema change are required for these tools.

Protocol 53 adds per-connection `endpointInsecureTLS` maps to connection details,
write requests, interactive login and OAuth-start requests. Exceptions default to
false and apply only to configurable HTTPS REST/GraphQL endpoints. New hosts
require a new explicit opt-in; session TLS changes require sign-in. Login, Core
widget calls, assistant calls and GraphQL introspection honor the same setting.
Only the connection settings API can supply it; it is not a model-callable option.

Protocol 52 adds declarative `session` plugin authentication and
`POST /plugin-connections/:id/login`. Login returns success with a connection
summary, challenge with declared input IDs, or a sanitized error code. Passwords
and OTP inputs are transient; managed session credentials are omitted from
connection detail responses. Core validates outputs and uses a revision-checked
atomic write. Update Core and Desktop together before installing plugins using
this method. Existing token exchange and OAuth methods remain unchanged.

Protocol 51 expands appearance history to six distinct previous configurations, newest
first. Existing history is preserved; no storage migration is needed. Update clients
with the new array limit before consuming snapshots with more than three entries.

Protocol 50 adds `POST /assistant/appearance-history/finish` with
`{appearanceEditGroup}` for clients that stage a group of appearance writes. Finishing
is idempotent and records the opening appearance only if the final appearance differs.
The current explicit-save editor and one-click seasonal outfits omit the group.

Protocol 49 adds `appearanceHistory` (newest first, at most three distinct previous
configurations) and `appearanceFavorites` (`id`, `appearance`) to assistant snapshots.
`PUT /assistant` accepts an optional `appearanceEditGroup` to combine autosaves into one
edit. `POST /assistant/appearance-favorites` accepts `{appearance}` and returns the snapshot;
`DELETE /assistant/appearance-favorites/:favoriteID` returns the snapshot. Favorites are
content-deduplicated, independent of history, and do not alter profile revision, history or
current appearance. Schema 57 adds both collections with cascading deletion; existing
assistants start with empty collections. Core treats all saved appearance values as opaque JSON.

Protocol 48 makes assistant appearance a client-owned JSON object with a positive integer
`version` (maximum safe integer). Core validates only that envelope and a 16 KiB JSON
size limit; it stores unknown part IDs, nested fields and future versions without
interpreting them. `POST /assistant/open` now requires the client's default `appearance`
and uses it only on first creation. Core no longer defines the default outfit or part
vocabulary. The assistant prompt includes the saved object as untrusted profile data,
without Core-side part descriptions. Desktop owns version 1 validation and rendering;
unsupported versions/parts produce a load error rather than silently resetting the profile.
Schema 56 adds `version: 1` to existing appearance objects without changing selections,
extensions, profile revision, memories or conversation binding. Update desktop and daemon
together once for this envelope; later part additions only require a Desktop update.

Protocol 47 adds `DELETE /assistant` (204): permanently delete the personal assistant's
profile, preferences, indexed memories and bound conversation, including child sessions.
The endpoint closes admission, cancels and joins active work, and reuses session resource
cleanup. Ordinary session delete/archive remain forbidden for the assistant. Independent
Studio items and other conversations/projects are preserved. The desktop requires explicit
irreversible-deletion confirmation and returns to a new conversation; only a subsequent
`POST /assistant/open` creates fresh defaults. Schema remains 55.

Protocol 46 adds the Spring Festival outfit: palette `gold`, headwear `tang`,
arms `greeting`, and face sticker `papercut`. It reuses body `classic`, eyes `curved`,
and mouth `grin`, without eyewear. Schema stays at 55; existing appearances are unchanged.
Update desktop and daemon together so the new asset values can be saved and rendered.

Protocol 45 adds eyes `wink` / `sleepy`, mouths `grin` / `mew`, headwear
`crown` / `bow`, arms `mitten` / `claw`, eyewear `glasses` / `sunglasses`,
and stickers `hearts` / `lightning`. It also adds assistant body shapes `pudding`, `hexagon`, and `cat` alongside
`classic`, `round`, and `square`. Shape and palette remain independent. Schema
advances to 55 to replace saved `christmas` red selections with `apricot`; other selections are preserved. Update desktop and daemon together
so new values can be validated and rendered. The same expansion includes the
independent devil set: body `devil`, eyes `mischief`, mouth `fangs`, headwear
`horns`, arms `wings`, eyewear `domino`, stickers `flames`, and palette `crimson`.
The Santa set adds body `plump`, eyes `jolly`, mouth `laugh`, headwear and arms
`santa`, eyewear `halfmoon`, and sticker `beard`; it defaults to the soft peach `apricot` palette, with fixed red hat and mittens.

Protocol 44 expands assistant memories with `scope` (`personal` / `project`),
`source` (`user_settings` / `conversation`), a positive `revision`, and optional
`projectID`, `sourceSessionID`, `sourceTurnID`. Schema 54 preserves existing
preferences, adds provenance and revision columns, and builds a local term index.
`builtin_assistant_memory` supports search/save/update/delete only in the fixed
assistant conversation; execution verifies that association independently of the
model's tool list. Writes record the actual source turn, and updates/deletes use
memory revisions. Conversation changes to `communication_preference` also advance
the profile revision so stale forms cannot overwrite them. No memory management
UI or new memory REST endpoints are added in this increment.

The model judges which information is useful to retain; no trigger phrase or
fixed category is required. Current identity and communication preference are
always included. Other personal memories are selected using the latest user text
and a Chinese/English term index, capped at six facts / 4000 content characters;
project memories require the matching project scope. This is lexical retrieval,
not vector similarity. The model can search further using the scoped tool.
Updates replace indexed content; deletes remove it from future memory retrieval,
without deleting the original conversation. Memory does not grant tool permission.

Protocol 43 allows an empty assistant name to select the localized display default
(小布 in Chinese, Puddy in English). New profiles store an empty name; existing
names remain unchanged until explicitly cleared. Schema remains 53. The profile
and its fixed conversation remain intact when clearing the name. Clients render
the default according to the current UI locale, without rewriting it on locale changes.

Protocol 42 separates assistant body shape from palette selection: body supports
`classic`, `round`, `square`; palette adds `blue`, `coral`, `yellow`, `violet`,
`emerald`. Both fields already exist in appearance JSON and persist independently.
Schema remains 53; existing shapes, palettes and defaults are preserved. Clients
and daemon must update together to validate and render these new values.

Protocol 41 extends assistant parts: eyes add `curved` and `dots`; mouth adds
`smile` and `surprised`; headwear adds `hat` and `beacon`; arms add `short` and
`orb`; faceSticker adds `freckles` and `stars`. These are stable IDs in the existing
appearance JSON. Schema remains 53, with no data migration or default changes.
Older renderers cannot display the new values and must update with the daemon.

Protocol 40 adds mutually exclusive `eyewear` selections: `none`, `classic` (the
original green frame, glass and reflection), and `goggles`. The body no longer
contains a mask. Schema 53 maps the old `none` choice to `classic` to preserve
its appearance and advances the profile revision, so stale forms cannot overwrite
the migrated choice. Goggles remain selected; future `none` renders a bare face.

Protocol 39 adds authenticated `POST /assistant/open` alongside `GET/PUT /assistant`. Schema 52 stores one local
assistant (`id: personal`, enforced by the database) and explicit personal
memories independently of sessions. GET returns `{assistant: null, memories: []}`
until first opened; reading never creates an identity. POST accepts `locale`
(`zh-CN`, `zh-TW`, or `en`) and an optional provider/model pair. It creates missing
defaults (小布 or Puddy) and binds one conversation atomically when a model is
available. Reopening preserves the existing identity, selections and conversation.
The snapshot includes `sessionID` once bound; this conversation is excluded from
ordinary root listings. Archive/delete returns `409 assistant_conversation_protected`.
Schema 52 upgrades the earlier schema 51 `palette` column to appearance JSON while
preserving data, and also accepts the canonical schema 51 appearance layout. PUT requires
`expectedRevision` (0 if the identity does not exist), name, userName, appearance and
communicationPreference. Names are trimmed and limited to 80 characters without
line breaks; the preference is trimmed and limited to 2000 characters. A stale
changed form returns `409 assistant_conflict`. An identical current profile and
preference returns the current snapshot without another revision, making a retry
after a lost response safe. Profile and preference commit atomically.

Appearance persists as JSON with required `body`, `eyes`, and `mouth` asset IDs
(default `classic`). Body supports `classic`, `round`, `square`, `pudding`, `hexagon`, `cat`, `devil`, `plump`. Palette supports
`original`, `lavender`, `mint`, `blue`, `coral`, `yellow`, `violet`, `emerald`, `crimson`, `apricot`, `gold`. Eyes support
`classic`, `curved`, `dots`, `wink`, `sleepy`, `mischief`, `jolly`; mouth supports `classic`, `smile`, `surprised`, `grin`, `mew`, `fangs`, `laugh`.
Decorative slots carry explicit IDs or `none`: headwear supports `antenna`, `hat`,
`beacon`, `crown`, `bow`, `horns`, `santa`, `tang`; arms support `classic`, `short`, `orb`, `mitten`, `claw`, `wings`, `santa`, `greeting`;
faceSticker supports `blush`, `freckles`, `stars`, `hearts`, `lightning`, `flames`, `beard`, `papercut`;
eyewear supports `classic`, `goggles`, `glasses`, `sunglasses`, `domino`, `halfmoon`.
Missing/unknown selections return `400 invalid_assistant`.
The optional communication preference uses memory ID `communication_preference`,
scope `personal` and source `user_settings`; an empty value deletes it. This
increment provides profile persistence and one current assistant conversation.
Cross-session scheduling remains deferred; the assistant always
uses the same conversation, with no new-chat or conversation-switching entry. The
Desktop remote gateway does not expose the assistant endpoint.

Semantic rename (`builtin_code_rename`) returns `ok: false` with
`reason: "rename_conflict"` when its saved-file snapshots or returned LSP
versions no longer match. Clients should explain that changes were preserved
and ask the user/model to inspect current code before a fresh request; do not
retry the same coordinates automatically. The first rename response discovers
targets only. Core then captures and synchronizes those files, recomputes the
edits, validates versions and contents, and keeps the original snapshots
through patch preparation and the patch writer's stale-content checks. A newly
introduced target during recomputation is a conflict, not an unchecked write.
This adds a tool-result reason within the existing opaque result body; REST/SSE
schemas, handshake version and database schema are unchanged. It does not
serialize unrelated external filesystem writers across OS rename syscalls.

Protocol 37 requires `{ expectedRevision }` for turn file undo/redo
(`POST /sessions/:id/turns/:turnID/file-changes/undo` and `/redo`). Read it from
`ConversationTurn.fileChangeRevision` alongside `fileChangeState`. A successful
response returns `{ state, revision }`. Revisions are positive safe integers,
strictly increasing for each turn; treat them as opaque comparison values.
Missing or invalid revisions return `400 turn_file_changes_invalid_revision`.
An obsolete revision, incompatible state, running turn or changed file returns
`409 turn_file_changes_conflict` without replaying the files. The version check
runs inside the replay lock before any filesystem changes and again in the
state update's compare-and-swap. An old undo cannot undo a later redo cycle.

Project file writes, Git writes and turn file replay return `409 workspace_busy`
if they cannot acquire the workspace write lock within two seconds. This
response guarantees the mutation did not start. The user can retry the action.

Clients must reconcile uncertain responses by GETting that specific turn and
updating its cached state/revision. If this read also fails, retain the attempt
and offer a read-only status retry, including across component remounts. Do not
automatically resend a write or interpret every 409 as success. After a
successful read, a new explicit action uses the newly reviewed revision. Late
GET/list/SSE/action responses must not replace a newer file-change revision.
This is state reconciliation, not a durable success receipt: a GET shows the
current cycle, not proof of which caller performed an earlier write.

The existing `turn_file_change_states.updated_at` provides the revision, updated
to `max(previous + 1, now)` even within one millisecond or after clock rollback;
schema remains 49 and existing turn snapshots require no migration. Existing
file snapshot checks, rollback and authorization remain in force. Filesystem
changes and the database state are not a crash-atomic transaction; this does not
add recovery for daemon termination between those steps or serialize external
filesystem writers. The new handshake prevents older clients from sending
unguarded replay requests.

Protocol 36 adds optional `clientRequestID` and `expectedRevision` to Git commit
and branch creation (`POST /sessions/:id/project/git/commit` and `/branches`).
Available Git status responses include an opaque `revision` covering HEAD,
branch, index status and changed worktree contents. A keyed first execution
requires that reviewed revision; a mismatch is `409 git_state_conflict` without
executing. IDs contain 1–200 ASCII letters, digits, underscores or hyphens.
The scope is repository, session and operation. Missing/invalid revisions on
keyed requests return `400 git_invalid_request`; requests without a key retain
independent execution.

Successful receipts persist in local Git metadata under `pudding/requests` and
are not tracked project files. An identical retry checks the receipt before the
revision and returns current repository status without committing, staging,
creating a branch or switching HEAD again. Changed parameters with the same ID
return `409 git_request_conflict`. Clients retain the exact ID, message/name,
stage policy and original revision after uncertain responses; a deliberately
new operation needs a new ID. A replay does not revive a subsequently deleted
branch or override a later branch selection.

Git mutation and receipt-file publication are separate filesystem operations.
If the daemon stops or recording fails after Git changed, a missing receipt is
not guessed from an equal message/branch name: the original revision guard
rejects a retry after that change. Clients must show that the repository needs
review and require a fresh explicit action. A receipt I/O failure is
`git_receipt_failed`. This contract does not serialize external Git clients or
restore receipts removed by a user, and adds no database schema migration.

Protocol 35 adds optional `clientRequestID` to `POST /projects` and
`POST /projects/:id/merge`. Keys contain 1–200 ASCII letters, digits, underscores
or hyphens; creation and merge use separate namespaces. Schema v49 stores each
normalized request fingerprint and result ID atomically with the project changes
and session migration. Repeating the same operation returns the project's current
metadata, including after daemon restart; it never reapplies the original name,
roots or session migration. Reusing a key with different parameters returns
`409 project_request_conflict`; a deleted result returns `404` and is not revived.
Receipts survive deletion. Requests without a key retain independent execution.

Merge may also carry `expectedTargetUpdatedAt` and `expectedSourceUpdatedAt` from
the originally reviewed projects. The first execution checks these against stored
millisecond timestamps and returns `409 project_merge_conflict` on a mismatch.
An acknowledged receipt is checked first, so an uncertain successful merge can
still be recovered after its source is deleted or its target changes. Clients
must keep both the request ID and original payload across retries, and allocate
a new identity for a deliberately new operation. Failed transactions consume no key.

Protocol 34 extends `POST /studio/items` creation identity to Widgets. Optional
`initialFiles` is a map of source paths to UTF-8 text, allowed only with Widget
kind and `clientRequestID`. The initial draft obeys Widget source limits (no
fixture writes), but need not yet be a buildable package. All files publish in
one directory rename. The creation receipt fingerprints metadata and the initial
source hash; replay returns current metadata and never replaces an existing draft
or later committed source. An initialization failure retains the item identity
for retry instead of deleting an uncertain result. Key reuse with different
parameters is `400`; archived/tombstoned items are not revived, and permanent
purge ends the key's lifetime. Widget keys use a
separate namespace from Page/Sheet. The existing save receipt stores the creation
fingerprint without adding a source revision; schema remains 48. Omitted keys
retain the legacy independent creation API (without `initialFiles`).

Clients creating a downloaded original's edit copy must also retain the existing
`POST /studio/items/:id/draft` `clientRequestID` across retries. That operation
returns the same current copy and draft, preserving independent edits and data.
The Desktop authoring tool requires a stable logical `clientRequestID` for new
widgets and first edit copies, namespaces it by its trusted session, and asks for
a new ID only for a deliberately new creation. Resuming a returned copy ID needs
no new creation identity. This also covers lost MCP results after HTTP succeeded;
clients must not rotate IDs merely because their HTTP work finished.

Protocol 33 adds optional `clientRequestID` to `POST /studio/items` for Page and
Sheet creation (including their legacy kind aliases). Keys contain 1–200 ASCII
letters, digits, underscores or hyphens. The same key and normalized creation
parameters return the existing item's **current** metadata without adding an
item or revision, including after daemon restart; later edits are preserved.
Reusing a key with different kind, body, name/naming policy, appearance or source
session returns `400`. Page and Sheet share the key namespace. The deterministic
item ID and initial save fingerprint commit atomically with content and history;
failed transactions do not consume the key. Archived or tombstoned content returns
`404` rather than being revived; permanent purge ends the key's lifetime. Omitted
keys retain independent creation, and Widget creation does not accept this field.
Clients must retain the exact unacknowledged payload (including generated Sheet
row/column IDs and appearance), then rotate the key after acknowledgement. No
database migration is needed; schema remains 48.

Protocol 32 introduces declared plugin connection selection (`user` by default,
`single_active`; `automatic` is reserved and currently rejected). Standard
Connections own Web Search & Fetch credentials; `/plugins/:id/connection-bindings`
reads/patches `{bindings:{active:connectionID}}`. Search and fetch share that one
selection. Legacy `/tools/web` and `web` identities remain compatibility facades.
`GET/PUT /sessions/:id/plugins/:pluginID/connection` provides a user-only chat
selection; a model tool cannot choose an account by supplying its ID. Returned
candidates omit credentials. REST/GraphQL/MCP execution and MCP discovery enforce
the selection. Schema v48 adds `session_plugin_connections` with session-owned
cascade deletion and an account/instance fingerprint; existing chats start with
no implicit account selection. See [Plugins](../docs/plugins.md#connection-selection).

Widget preview distribution adds optional `preview` (boolean) and `channel` (up to 64 characters) to source packages and registry releases. `preview: true` is the authoritative classification, matching plugins; neither the version suffix nor `channel` alone changes it. Widget installation persists `origin.preview` in the existing origin JSON, so an installed preview remains identifiable without its catalog. A subsequent stable installation clears the flag. Settings exposes independent `show_plugin_preview_versions` and `show_widget_preview_versions` booleans, both defaulting to false; settings.yaml stores them under `plugins.show_preview_versions` and `widgets.show_preview_versions`. No database schema change is required. The obsolete frontend key `show_app_preview_versions` remains invalid.

Protocol 28 adds Studio document range leases at `GET/POST /studio/items/:itemID/edit-operations` and atomic `replacement` writes carrying `operationID` and `leaseToken`. Ranges are zero-based UTF-8 bytes `[from,to)`; begin requires the current content hash. Active leases last two minutes, may renew up to fifteen minutes, and survive daemon restarts. All working-content writes reject overlap with `409 document_locked`, including restore and undo; disjoint edits remap leases. GET omits tokens and target text. Authenticated users can cancel a lease; only its owner/token can commit or renew. Each action and commit is idempotent by client request ID. Successful commit stores both revision and terminal operation in the same transaction. Schema v40 stores leases and action receipts. Project filesystem writes are outside this Studio protocol.

Protocol 27 adds persistent plugin catalog sources at `GET/POST /plugins/sources` and `DELETE /plugins/sources/:sourceID`. Plugin installs optionally assert `pluginID` and `pluginVersion`; an existing installation cannot be replaced by a different catalog. Desktop requires these routes.

Protocol 26 adds optional `clientRequestID` to `POST /sessions`. Repeating a creation request returns the same current session without resetting its model, title, project or history; the first successful creation wins. The key is encoded in the existing session primary key, so concurrent retries and daemon restarts require no schema change or in-memory deduplication. Keys contain 1–200 ASCII letters, digits, underscores or hyphens. Use a new key for a new conversation and reuse it after an uncertain response. Archived sessions are not revived by replay; permanent deletion ends the key's lifetime. The existing session-scoped `clientMessageID` separately deduplicates submission. Clients relying on this behavior require protocol 26.

Protocol 2 adds the external `-ui-dir` startup contract and removes mobile pairing/device-token authentication.
Clients reject incompatible daemon handshakes rather than attaching to an older embedded-UI runtime.
The generated client files must not be edited or committed in desktop.

For multiple deletions the conversation tool `builtin_scheduled_task` accepts
`{"action":"delete_many","tasks":[{"taskID":"…","revision":1},{"taskID":"…","revision":2}]}`.
Use 1–100 distinct IDs and definition revisions from `list` in this conversation.
`{"action":"list","compact":true}` omits prompts and run history for selection.
A missing task or stale revision leaves the entire batch unchanged. On success
`result` lists the deleted tasks in request order with the same compact fields
`id`, `name`, `schedule`, `revision`, `enabled` and `deleted`.
As with single deletion, accepted runs and history are retained.

Scheduled tasks also accept `{"kind":"cron","timezone":"Asia/Shanghai","cron":"0 * * * *"}`
in `schedule` on create and update. Use five fields (minute, hour, day of month,
month, weekday from 0 for Sunday to 6 for Saturday). Lists, ranges, steps and
three-letter English month and weekday names are supported. When both day
fields are restricted, either can match. Seconds, timezone prefixes, macros,
`delaySeconds` and the other schedule kinds' timing fields are excluded.
The daemon returns the next occurrence in `nextAt` and stores the rule on
each run. Gaps, repeated local times, offline periods and overlapping runs
follow the same rules as daily and weekly tasks.

Daily, weekly and Cron schedules accept optional `startsAt` and `endsAt`
RFC3339 timestamps with an offset. Only matching instants within the inclusive
bounds trigger automatically. Omitting either bound leaves that side open.
Saving a new rule requires a future match. Replacing a schedule replaces both
bounds. Manual runs remain available and do not move the next recurring trigger.
Ending a schedule does not cancel accepted work.

Protocol 3 adds scheduled task definitions, run history, and daemon scheduling. Desktop requires these routes; the handshake rejects older daemons rather than presenting a management page backed by missing endpoints.

Protocol 4 adds independent canvas resources, immutable source revisions, App bindings/query grants, action runs and cross-App links. `canvas.json` owns runtime limits and `canvas.ts` the client schemas. Old daemons are rejected at handshake. Installed App endpoints must explicitly set `canvas_writes: true` to enable confirmed canvas actions; the default is disabled.

Protocol 7 removes canvas query grants and their routes. Canvas queries reuse installed App connections; ambiguous accounts require an explicit source binding. Automatic reads are limited to REST GET without body and GraphQL queries. The consolidated schema v25 migration omits the old grants data.

Protocol 8 renames canvases to Studio items and Apps to plugins. Items live under `/studio/items` with a `kind` (`doc`, `table`, `widget`; this release creates widgets); session views are `/sessions/{id}/studio/mounts`. `studio.ts` owns the item and version schemas, `widget.ts` the widget package, manifest, build, bridge, query, action and link schemas, and `widget.json` the widget runtime limits. Widget manifests are `widget.json` with plugin sources (`pluginID`), and generated source imports `@pudding/widget`. Plugin routes are `/plugins`, `/plugin-skills`, `/plugin-assets`, `/plugin-connections` and `/plugin-oauth`; sessions report `loadedPluginIDs`. Installed endpoints opt into confirmed widget writes with `widget_writes: true`. Old daemons are rejected at handshake; no `/canvases` or `/apps` routes remain.

Protocol 9 requires an explicit `kind: doc | widget` when creating Studio content and adds native Markdown content, image assets and version authorship. `studio.json` owns document limits and autosave timing, while `studio.ts` adds body/hash/write schemas. Document storage is included in the combined v26→v30 schema upgrade. The Chat-mode Core `studio` plugin provides document tools for foreground, scheduled and child-session turns; see [Studio](../docs/studio.md).

Protocol 10 enables `kind: table` creation and adds structured table content, typed columns and atomic by-ID operations at `/studio/items/{id}/operations`. `studio.json` owns table limits; `studio.ts` defines body/write schemas. Schema v30 records stable row/column identities alongside native content. The Chat-mode `studio` plugin includes table create/read/update tools; see [Studio](../docs/studio.md).

Protocol 11 adds user-only selective AI undo through `undoRevision` on document/table writes and optional table `rowID`. Core derives the inverse from immutable versions, preserves disjoint later edits and rejects overlap without writing. Undo appends a version and keeps the existing request-id idempotency contract; no separate schema migration is needed for undo. See [Studio](../docs/studio.md#selective-ai-undo).

Protocol 12 adds Studio archive/restore, archived listing and 30-day cleanup for documents, tables and widgets. Deletion now permanently removes content, versions and managed files; clients use archive for ordinary removal. Schema v30 stores the archive timestamp. See [Studio archives](../docs/studio.md#archives).

Protocol 13 adds `GET /tools/command-shell`, which reports whether the Windows command tool can find PowerShell 7 (`installed`, `missing`, or `not_required` on other platforms). The lookup also reads the persisted machine and user PATH, so an installation made while the daemon runs is found without a restart. Desktop uses it to guide installation; old daemons are rejected at handshake.

Protocol 14 adds owner-approved browser remote access over certificate-free LAN Direct HTTP and relay HTTPS. LAN origins use concrete IPv4 addresses; relay origins require HTTPS. `remote*` schemas in `api.ts` define loopback control routes under `/remote`, a secret-free model list, and resource-scoped authorization invalidations. Schema v31 stores a stable desktop identity, one-use five-minute pairing codes and poll hashes, and 30-day device credential hashes. Electron remains the only network gateway; daemon startup-token authentication and session business APIs stay unchanged. See [Remote access](../docs/remote-access.md).

Protocol 14 is the first unreleased browser-remote protocol. The LAN HTTP refinement changes origin validation without changing request/response shapes or schema v31; it retains protocol 14 and does not provide HTTPS LAN compatibility.

Protocol 15 replaces requested/approved pairing with locally preauthorized QR codes. `POST /remote/pairings/request` now atomically consumes a five-minute code and returns `{token,device}` once; clients use the automatic `Browser device` label. Pairing snapshots no longer carry status/deviceName, cancellation is idempotent, and poll/approve/deny routes and DTOs are removed. Schema v32 invalidates only old short-lived pairing rows while preserving desktop identity, paired devices and canonical history. Its new fingerprint does not alter released v31. See [Remote access](../docs/remote-access.md).

Protocol 25 adds subtask archives scoped to a parent conversation. Child snapshots include `archivedAt`, `canArchive`, and `pendingUserInputs`. `POST /sessions/{id}/children/archive` archives eligible completed children; `POST /sessions/{id}/children/{childID}/archive` and `/restore` act on one owned child. A busy single child returns `409 subtask_archive_busy`; batch archive skips busy children. Responses use the same `{children}` snapshot as GET. Schema v39 stores presentation-only subtask archives separately from session retention. Archives remain readable and restorable within their parent, do not appear in the global session archive, and are deleted with the parent group. New work automatically restores the child. Dispatch admission allows at most three new children per user request; retries, system continuations and form replies share the request budget, and archiving does not refund it.

Protocol 29 adds Studio `document` items with versioned Tiptap JSON, page geometry, immutable owned image assets and an optional original DOCX. `/studio/items/{id}/document-content` supports reads and CAS/idempotent writes or revision restoration; `/document-assets/{hash}` reads owned binaries. Creation accepts a structured `body` plus base64 `blobs`, committed together. Schema v41 adds `studio_rich_blobs`, renames Studio item kinds to `note` and `document` (`CHECK(kind IN ('note','table','widget','document'))`), and migrates existing rows without rewriting Markdown content or changing hashes. Document body v2 adds `headerFooter` with default/first/even paragraph documents, live `pageNumber`/`totalPages` fields, edge distances and variant flags. Body v1 remains readable and restorable byte-for-byte; it is not rewritten on open. Automatic page boundaries are derived UI state, never stored. DOCX conversion remains local in Desktop.


Protocol 30 adds the independent DOCX create/read/edit tools. Rich writes accept an atomic `operations` batch or a user-only `undoRevision`, mutually exclusive with full body writes and restoration. Operations use stable body block IDs and require `expectedHash`; immutable revisions carry server-authenticated session/turn authorship. AI creation and write retries return the original committed revision without resetting the current head. Selective undo applies an inverse only where the AI result is still present, retaining later unrelated edits and rejecting overlaps. The editor's default attributes/mark ordering/text-run normalization are equivalent for undo comparisons only; stored content is not normalized on read. No schema migration or Markdown API change is required.

Protocol 31 renames standalone table identities to sheets. API item/mount/revision kinds are `sheet`; contracts export `Sheet*` and `sheet*`, and limits use `maxSheet*`. The generic `/content` read and `/operations` write URLs retain their existing authorization and semantics. Schema v42 migrates `kind=table` to `sheet` and renames `studio_table_ids` to `studio_sheet_ids` without rewriting content, version hashes, request identities or messages. Legacy table tool names/payloads and API creation kind are accepted at explicit compatibility boundaries; see [Sheets](../docs/sheets.md).

The note streaming extension is additive: range `begin`/commit accept optional `ranges`/`replacements` for a single atomic multi-range revision, and operation snapshots include precise ranges with targets redacted. Existing scalar requests and saved operations remain compatible, with no schema migration. A transient `turn.tool.argsText` snapshot replaces accumulated arguments on subscription/reconnect for in-progress note editing calls; following `argsDelta` fields append normally. The hub bounds these snapshots to 32 calls / 256 KiB per call / two minutes and removes them on tool execution or turn termination. Incomplete arguments never enter canonical document content.

The Page block extension is additive to protocol 31. Content reads add optional `structure` (`page-blocks-v1` schema), while preserving Markdown body/hash/revision fields. Page writes add optional `blockHints`; edit begin adds optional `blocks` containing stable `blockID`, `version` and `placement` (`replace`, `before`, `after`). Block-based begins validate target versions rather than the whole-body hash; legacy source ranges retain hash validation. Lease/commit/SSE shapes are unchanged. Schema 45 adds explicit content formats to current snapshots and revisions and converts current Pages without rewriting history; see [Page storage](../docs/studio.md#page-block-storage-schema-45).

Page naming is an additive protocol extension: Studio items may include `nameMode` (`auto`/`manual`) and `nameFallback`. Creation may supply these fields; rename accepts optional `nameMode: auto` to resume content-derived naming. Old rename requests pin the supplied name. See `docs/studio.md` for schema 46 migration and history semantics.


External widget participants are an additive widget-run extension. Participant definitions may carry `externalID` and a host-provided `name` instead of `sessionID`; the two routing identities are mutually exclusive. Desktop assigns these identities to authenticated local MCP connections and explicitly selects participants through the widget UI. `POST /widget-runs/:runID/authorize-external` accepts `{externalID, notificationID?}` under the existing daemon credential and runtime header, and checks the same run lifecycle and active-request constraints as internal-session authorization. This route is for the trusted desktop host; the external MCP token never authorizes daemon routes. External notifications remain in run receipts and do not create internal model turns. Public guest snapshots remove both routing IDs and use `kind: "external"`.

Protocol 54 adds `GET /sessions/:id/assistant-tasks` (`{tasks}`) and optional
`assistantSessionID` / `assistantTaskActive` source markers on session snapshots.
The three fixed-assistant-only tools `builtin_assistant_task_dispatch`,
`builtin_assistant_task_list` and `builtin_assistant_task_send` coordinate ordinary
root work conversations; they neither create subsession relations nor transfer
personal profiles, memories or permission grants. New work conversations use the
assistant's configured provider/model; existing targets keep their own settings.
The assistant and eligible local main conversations can queue, follow up on or
steer work without a dispatch prompt. Execution remains subject to the target
conversation's approval policy.
Different work conversations can run assignments in parallel. Each conversation
processes its own queued inputs in order. A task's status/result is derived
from its own dispatched input/turn, including retries or explicit steering,
not from the target conversation's latest unrelated reply. The sidebar shows the
assistant avatar while any assignment in that conversation is queued/running (including waiting
for approval/input). The conversation header has no permanent assignment badge.
Schema 58 stores assignment and dispatch identities. Result receipts are canonical
assistant messages; settled results wake the assistant once, including after
restart. Independent work conversations survive deletion of the assistant; their
coordination links and source markers are removed with its bound conversation.


Protocol 56 makes plugin-connection credentials write-only in settings responses.
Detail snapshots add `secretFieldsSet`; token/password/secret field values are no
longer returned. PUT accepts `clearSecretFields` for explicit optional-secret
removal; blank edits preserve existing secrets. `/tools/web` returns `apiKeySet`
without the key. `credential_storage_unavailable` is a 503 error. Desktop
must provide the private OS-encryption bridge before Core accesses encrypted
connections; see [encrypted connection credentials](../docs/plugins.md#encrypted-connection-credentials-protocol-56).


Protocol 57 makes model-provider API keys write-only too. Provider create, patch,
get, list and model-sync responses expose only `apiKeySet`; `apiKey` remains a
write input. Empty/omitted updates retain the stored key. Saved model discovery
uses `/providers/:name/models`, where Core resolves the encrypted key; probing
unsaved settings requires explicitly supplied credentials. The shared native
store now uses `credential_storage_unavailable` (503) for plugins and providers.
`profiles.yaml` v2 migrates plaintext keys into immutable, profile-owned records
in `credentials/providers/`, independently from plugin records. No model identity,
selection or metadata changes. [Storage and recovery](../docs/technology-decisions.md#9-安全).

Protocol 58 / Plugin API 1.2 adds the optional `pluginEndpoint.adapter: "email"`
REST adapter. Its host-owned IMAP/SMTP settings and write-only credentials use
existing connection APIs. `/profile` returns mailboxID/configRevision; subsequent
native requests require both. This is an explicit capability requirement for
the Email package and Email Board, not a change to ordinary HTTP endpoints.

Protocol 59 / Plugin API 1.3 adds QQ, NetEase 163/126, Yahoo and Fastmail server presets to the Email adapter. Native IMAP sends the standard ID extension when advertised by the server. Older hosts retain their compatible Email package versions.

Protocol 60 adds the optional `html` field to native Email message reads, alongside `text`. Each representation is bounded to 64 KiB and omitted from metadata reads. HTML remains untrusted; compatible widget renderers sanitize it before display. Older Email widgets continue to use `text`.

Protocol 61 adds native Email read receipts (`POST /messages/{id}/read`). Only this exact native action can prepare with `confirmationRequired:false`; it adds `\Seen` and preserves other flags. It still uses action idempotency, binding/revision checks and execution records. Other actions default to requiring confirmation, including older responses that omit the field. GET and model reads stay read-only.

## Shared icon definitions (protocol 62)

`icon.ts` / `icon.go` define `IconSpec`: `svg`, optional `color`, optional
`background`; each theme color may provide `light`, `dark`, or both. Missing
variants reuse the supplied variant. Colors are bounded literal hex, named,
RGB, HSL, OKLCH and other literal color-function values, not URLs, CSS variables or declarations.
Plugin source may omit `svg` to use its existing default asset lookup; widget
objects require an embedded self-contained SVG. Widget author manifests resolve
`./assets/<name>.svg` to a data URL during packaging.

Widget `icon` accepts the legacy embedded SVG string or an `IconSpec` object.
Catalogs, item responses, mounts and library entries retain the same shape.
The existing SQLite `icon` TEXT column stores strings as before and objects as
canonical JSON, with no schema migration. Choosing a named icon replaces the
whole object. New widget packages with object icons require protocol 62;
legacy strings and published packages remain readable unchanged.

Without `color`, SVG artwork keeps all original colors, gradients and details.
`color` explicitly selects monochrome rendering through an image mask. Both
plugins and widgets render external artwork in an image context, never as inline
SVG DOM; failed loads show the existing fallback. Size and corner shape belong
to the Desktop presentation, not the icon definition.

Browser observations include optional `ref` per element, usable as the `selector` argument. Refs bind to the current document and node identity; stale refs must be refreshed with observe. `unavailableFrames` identifies embedded documents not included in DOM observation. Core browser automation requires the Electron bridge; standalone Chrome launch/attachment has been removed.

Foreground `builtin_command_run` now supports `yield_ms` (default 10000 ms),
independent of the execution `timeout_ms` (default 600000 ms). Pending results
contain `processID`, `running=true` and `yielded=true`, with no fabricated exit
status; `builtin_command_session` polls the original execution and returns its
completion diagnostics and output descriptors. Foreground processes remain owned
by the turn and are stopped before its final diff is collected. Explicit
background processes retain their existing lifetime.

`builtin_file_slice` reads UTF-8 files by line. The default is 200 lines from
line 1, with a maximum of 500 lines and 64 KiB per text field. `truncated`
indicates a limit on the requested slice. `hasMore` reports whether lines
remain in output order. Continue with `origin=start` and `start=nextStart`,
preserving `order` and using `end=nextEnd` for reverse reads. When even one
line cannot fit, follow the search hint instead of retrying the same range.

With `include_hash=true`, the slice also returns the SHA-256 `contentHash`
of the original file bytes, including all line endings and unshown lines.
Successful `builtin_file_write` returns the hash of the new contents.
Replacing an existing project file with `file_write` requires `expected_hash`;
without it, only creation is allowed. Missing versions report
`file_version_required`; changed or deleted files report `file_conflict` without
writing. Skill and temp writes remain compatible and accept the optional check.

`builtin_file_patch` accepts a single `path` edit, a `files` batch or a `diff` string.
For edits without line numbers use a context patch such as
`{"diff":"*** Begin Patch\n*** Update File: demo.py\n@@ def second():\n-    return 1\n+    return 2\n*** End Patch"}`.
Use `@@` for a unique whole-line match. An optional complete header (trimmed at
both ends) restricts matching to its indented body. Stack headers for nested
blocks. Prefix unchanged, removed and added lines with a space, `-` and `+`
respectively. Pure insertions require context, a header (insert after it)
or `*** End of File` (append). Use one header per file, `*** Add File: path`
with `+` lines to create, and `*** Delete File: path` for a destructive deletion.
Context edits require relocation.

Standard unified diffs and single text edits accept top-level `relocate`.
Structured hunks retain their own option. Both default to unique exact relocation.
Structured `start_line` is optional for non-empty
`old_lines`: omitted coordinates require a unique exact source block. A supplied
coordinate that already matches selects that occurrence; stale coordinates move
only to a unique exact match. `relocate=false` requires exact coordinates, and
structured insertions without source lines require an explicit line. Missing or
ambiguous matches and overlapping resolved hunks reject the batch. Explicit
coordinates remain one-based; zero, negative and null values are invalid.
`files[].relocations` includes content-located hunks, omitting `requestedStartLine`
when no coordinate was supplied; failed recovery likewise omits `startLine` when
absent from the request. All forms use
the same permission checks, approval snapshot, atomic writer and turn-file replay.
In standard unified diffs, exact matches include line endings and no-final-newline
markers. A unified deletion must match the entire source. Malformed text reports
`invalid_arguments` with `errorKind=invalid_diff` and the offending diff line;
no file is written. Text input is capped at 2 MiB, 16 files and 64 hunks per file.
Binary/rename/mode changes, executable creation and empty-file creation/deletion
are unsupported in this format.

Project `builtin_file_patch` operations with `action=replace` require an
`expected_hash` matching the source `file_slice.contentHash`. Missing versions
return `file_version_required`; changed or deleted source files return
`file_conflict` before approval, with no partial batch writes. Widget replacement
continues to use `expectedDraftHash`; code rename binds its existing read snapshot.

`builtin_file_list` adds `recursive`, `include_globs`, `exclude_globs` and
`include_ignored`. Recursive results contain file entries and `returnedCount`,
`complete`, `skipped`, and `truncated`. `builtin_file_search.output_mode=files`
returns unique `files`/`fileCount` without snippets; default `content` retains
`matches`/`matchCount`. Directory discovery shares bounded local `.gitignore`
handling; explicit file searches are unaffected. Ignored paths can be requested
with `include_ignored=true`, without widening authorization or scope visibility.
Search and recursive listing accept `cursor` and return `nextCursor` for result
or traversal limits, including empty pages. Cursors bind the root/query/filters;
authorization is rechecked on every page. Pagination observes live files, so
restart after edits and retain skipped-file evidence from earlier pages.

Recognized foreground build/test commands collect bounded diagnostics from both
streams before log preview truncation, including yielded commands. The optional
`diagnosticsTruncated` is independent of stdout/stderr truncation; diagnostic
counts describe captured entries, not a guarantee of all errors. Model previews
retain up to three diagnostic locations/messages with `shown_diagnostics`; full
results and saved output remain available through existing readback paths.
Static package-manager directory flags also select the diagnostic base directory.
Unresolved locations preserve `rawPath`/`unresolved` without source access or a
clickable `path`. Go JSON and Node TAP add bounded `testFailures`,
`testFailureCount` and `testFailuresTruncated`; counts are observed test/package
failures rather than suite totals. Model previews include at most three failures
with `shown_test_failures`. Reporter extraction never overrides process status.

Test commands also expose `testExecutionStatus` (`ran`, `no_tests`, `all_skipped`,
`collected`, `unknown`). Successful process exits use verification status `passed`
only with execution evidence; unknown reporter output uses `completed`, while
confirmed no-execution outcomes use their matching status. Process failures,
cancellation and timeout keep precedence. These additive tool-result fields are
shared by foreground completion, yielded command polling and model previews.

Git tools expose `builtin_git_stage`, `builtin_git_unstage` and `builtin_git_commit`.
Use `builtin_command_run` for Git status, diffs and history under the normal
command approval policy. In Handoff Mode, recognized read-only queries and
process listing or polling preserve the planner's opportunity to request a revision.

`builtin_command_session` polling returns immediately when its offset has unread
output. Otherwise `wait_ms` waits for newly readable stdout/stderr, completion,
cancellation or the deadline; new output may still have `running=true`. Continue
with `nextOffset` until the intended readiness evidence or final status arrives.
Initial foreground `yield_ms` still waits for completion or its own deadline.
For the latest log bytes, use `tail_bytes` (1024–262144) with `action=poll`,
omitting `offset`, `max_bytes` and `wait_ms`. This reads immediately and returns
`tailOffset` alongside the usual cursors. Tail reads omit duplicate full
`stdout`/`stderr` captures while preserving completion status and output files.
Large model previews retain these
cursors and show stream head/tail excerpts, including for yielded commands.
For `command_session` pages starting after byte zero, previews select the returned
`output` page rather than replaying the complete foreground captures. Empty end
pages likewise do not replay previous output. Canonical completion captures stay
available to direct command callers.
Canonical output chunks remain available through result readback.

Verification extraction also recognizes a literal `cd directory && check`
prefix, applying package-manager directory flags relative to that directory.
Other compound/ambiguous shell forms remain unclassified; execution, approvals
and authorized source-read boundaries are unchanged.

File reads and semantic code tools now share the strict JSON argument validator
used by writes and patches. Unknown keys return `allowedFields` and a correction
hint; `field` uses the full JSON path for nested input. Optional-field defaults
are unchanged, while null, wrong types and case aliases are rejected explicitly.
