package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/store"
)

func (r *BuiltinRunner) browserOpen(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args struct {
		browser.TextReadOptions
		URL    string `json:"url"`
		TabID  string `json:"tabID"`
		NewTab bool   `json:"newTab"`
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if err := args.Validate(); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if args.NewTab && strings.TrimSpace(args.TabID) != "" {
		return toolJSONError(out, "invalid_arguments", "tabID and newTab cannot be used together")
	}
	if r.browserLifecycle != nil {
		var finish func()
		ctx, finish = r.browserLifecycle.BeginBrowserOpen(ctx, call.SessionID)
		defer finish()
	}
	var tab browser.TabSnapshot
	var err error
	// The sole tab may be a page the user is editing. Reuse requires its ID.
	if strings.TrimSpace(args.TabID) == "" {
		tab, err = r.browser.OpenNewTab(ctx, call.SessionID, args.URL)
	} else {
		tab, err = r.browser.Open(ctx, call.SessionID, args.TabID, args.URL)
	}
	if err != nil {
		return browserToolError(out, err)
	}
	if r.browserLifecycle != nil {
		err = r.browserLifecycle.BrowserTabOpened(ctx, call.SessionID, tab)
	} else {
		err = r.syncBrowserState(ctx, call.SessionID, tab)
	}
	if err != nil {
		return browserToolError(out, err)
	}
	payload := map[string]any{"ok": true, "tab": tab}
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 2
	if args.ReadText {
		page, err := r.browserReadDocument(ctx, call, tab.ID, args.TextReadOptions, "", "")
		if err != nil {
			return browserToolError(out, fmt.Errorf("opened tab %s but could not read it: %w", tab.ID, err))
		}
		if err := r.syncBrowserState(ctx, call.SessionID, page.Tab); err != nil {
			return browserToolError(out, err)
		}
		payload["tab"] = page.Tab
		addBrowserDocumentText(payload, page)
		out.SummaryKind = SummaryReadChars
		out.SummaryCount = utf8.RuneCountInString(page.Text)
	}
	out.Ok = true
	out.Content = jsonString(payload)
	return out
}

func (r *BuiltinRunner) browserReadDocument(ctx context.Context, call Call, tabID string, read browser.TextReadOptions, windowID, frameID string) (browser.ObserveResult, error) {
	opts := browser.ObserveOptions{
		Include: "text", TextMode: "document", WindowID: windowID, FrameID: frameID,
		MainOnly: read.MainOnly, LinkFilter: read.LinkFilter, MaxTextChars: read.MaxTextChars,
	}
	// Navigation can commit before the first render. Only a newly opened, empty
	// document gets a short grace period. A matched wait reads immediately.
	deadline := time.Now().Add(2 * time.Second)
	for {
		page, err := r.browser.Observe(ctx, call.SessionID, tabID, opts)
		if err != nil || call.Name != BrowserOpen || page.Text != "" || time.Now().After(deadline) {
			return page, err
		}
		select {
		case <-ctx.Done():
			return browser.ObserveResult{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func addBrowserDocumentText(fields map[string]any, page browser.ObserveResult) {
	fields["text"] = page.Text
	fields["textChars"] = page.TextChars
	fields["textMode"] = "document"
	fields["textOffset"] = page.TextOffset
	fields["nextTextOffset"] = page.NextTextOffset
	fields["truncated"] = page.Truncated
	fields["readyState"] = page.ReadyState
	if page.WindowID != "" {
		fields["windowID"] = page.WindowID
	}
	if page.FrameID != "" {
		fields["frameID"] = page.FrameID
	}
}

func (r *BuiltinRunner) browserObserve(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args struct {
		browser.ObserveOptions
		TabID string `json:"tabID"`
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if err := args.Validate(); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.Observe(ctx, call.SessionID, tabID, args.ObserveOptions)
	if err != nil {
		return browserToolError(out, err)
	}
	if err := r.syncBrowserState(ctx, call.SessionID, result.Tab); err != nil {
		return browserToolError(out, err)
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "observation": result})
	out.SummaryKind = SummaryReturnedItems
	out.SummaryCount = len(result.Elements)
	if result.Table != nil {
		out.SummaryCount = len(result.Table.Rows)
	} else if len(result.Elements) == 0 && (result.Text != "" || result.Include == "text") {
		out.SummaryKind = SummaryReadChars
		out.SummaryCount = utf8.RuneCountInString(result.Text)
	}
	return out
}

func (r *BuiltinRunner) browserScreenshot(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args struct {
		browser.ScreenshotOptions
		TabID    string `json:"tabID"`
		FullPage bool   `json:"fullPage"` // Decode only to reject unsupported legacy requests.
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if args.FullPage {
		return toolJSONError(out, "invalid_arguments", "Full-page screenshots are not supported. Capture the viewport and scroll for more content.")
	}
	if err := args.Validate(); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}

	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.Screenshot(ctx, call.SessionID, tabID, args.ScreenshotOptions)
	if err != nil {
		return browserToolError(out, err)
	}
	if err := r.syncBrowserState(ctx, call.SessionID, result.Tab); err != nil {
		return browserToolError(out, err)
	}
	data, err := base64.StdEncoding.DecodeString(result.DataBase64)
	if err != nil {
		return toolJSONError(out, "invalid_screenshot", err.Error())
	}
	attachments := attachment.NewService(r.homeDir)
	stored, err := attachments.StoreReader(call.SessionID, "browser-screenshot.png", result.MIME, bytes.NewReader(data))
	if err != nil {
		return toolJSONError(out, "attachment_store_failed", err.Error())
	}
	stored.Origin = attachment.OriginTool
	modelImage, err := attachments.ScreenshotForProvider(call.SessionID, stored.AttachmentKey, stored.MIME)
	if err != nil {
		return toolJSONError(out, "invalid_screenshot", err.Error())
	}
	out.Ok = true
	out.Attachments = []store.Attachment{stored}
	out.ContextAttachments = []store.Attachment{stored}
	out.Content = jsonString(map[string]any{
		"ok":                true,
		"tab":               result.Tab,
		"mime":              result.MIME,
		"size":              result.Size,
		"width":             result.Width,
		"height":            result.Height,
		"modelWidth":        modelImage.Width,
		"modelHeight":       modelImage.Height,
		"viewportWidth":     result.ViewportWidth,
		"viewportHeight":    result.ViewportHeight,
		"deviceScaleFactor": result.DeviceScaleFactor,
		"captureBounds":     result.CaptureBounds,
		"fullPage":          false,
		"coordinateSpace":   "viewport_css_pixels",
		"windowID":          result.WindowID,
		"observationID":     result.ObservationID,
		"coordinateHint":    "Click x/y and observation bounds use CSS pixels relative to the current viewport. Map this image to click coordinates: x = captureBounds.x + imageX * captureBounds.width / modelWidth; y = captureBounds.y + imageY * captureBounds.height / modelHeight. If the image is displayed resized, substitute its displayed width/height for modelWidth/modelHeight. Only click points inside the viewport; scroll and observe again for offscreen targets. Pass observationID with coordinate clicks. Capture again after scrolling, navigation or layout changes.",
		"capturedAt":        result.CapturedAt,
		"attachmentKey":     stored.AttachmentKey,
		"url":               stored.URL,
		"exportTool":        AttachmentExport,
		"exportHint":        attachmentExportToolHint,
	})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 20
	return out
}

// Reproject old capture metadata alongside the resized model image. Keeping an
// old modelWidth/modelHeight would otherwise send clicks to the wrong location.
func modelBrowserScreenshotResult(content string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &fields) != nil {
		return content
	}
	var width, height, modelWidth, modelHeight int
	if json.Unmarshal(fields["width"], &width) != nil || json.Unmarshal(fields["height"], &height) != nil || width <= 0 || height <= 0 {
		return content
	}
	w, h := attachment.ScreenshotDimensions(width, height)
	_ = json.Unmarshal(fields["modelWidth"], &modelWidth)
	_ = json.Unmarshal(fields["modelHeight"], &modelHeight)
	if modelWidth == w && modelHeight == h {
		return content
	}
	fields["modelWidth"] = resultJSON(w)
	fields["modelHeight"] = resultJSON(h)
	return jsonString(fields)
}

func (r *BuiltinRunner) browserClick(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.ClickInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	args.TabID = tabID
	result, err := r.browser.Click(ctx, call.SessionID, args.TabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	if err := r.syncBrowserState(ctx, call.SessionID, result.Tab); err != nil {
		return browserToolError(out, err)
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "action": result})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 2
	return out
}

func (r *BuiltinRunner) browserType(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.TypeInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	args.TabID = tabID
	result, err := r.browser.Type(ctx, call.SessionID, args.TabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	if err := r.syncBrowserState(ctx, call.SessionID, result.Tab); err != nil {
		return browserToolError(out, err)
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "action": result})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 2
	return out
}

func (r *BuiltinRunner) browserSelect(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.SelectInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	args.TabID = tabID
	result, err := r.browser.Select(ctx, call.SessionID, args.TabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	if err := r.syncBrowserState(ctx, call.SessionID, result.Tab); err != nil {
		return browserToolError(out, err)
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "action": result})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 2
	return out
}

func (r *BuiltinRunner) browserScroll(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.ScrollInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if err := args.Validate(); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	args.TabID = tabID
	result, err := r.browser.Scroll(ctx, call.SessionID, args.TabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	return r.browserActionResult(ctx, call, out, result)
}

func (r *BuiltinRunner) browserStatus(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	tabs, err := r.browserTabs(ctx, call.SessionID)
	if err != nil {
		return browserToolError(out, err)
	}
	status := map[string]any{
		"ok":           true,
		"has_tab":      len(tabs) > 0,
		"tab_count":    len(tabs),
		"tabs":         tabs,
		"process_mode": r.browser.ProcessMode(ctx, call.SessionID),
	}
	out.Ok = true
	out.Content = jsonString(status)
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = len(status)
	return out
}

func (r *BuiltinRunner) browserDialog(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.DialogInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.Dialog(ctx, call.SessionID, tabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	return r.browserActionResult(ctx, call, out, result)
}

func (r *BuiltinRunner) browserHover(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.HoverInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.Hover(ctx, call.SessionID, tabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	return r.browserActionResult(ctx, call, out, result)
}
func (r *BuiltinRunner) browserDrag(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.DragInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.Drag(ctx, call.SessionID, tabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	return r.browserActionResult(ctx, call, out, result)
}

func (r *BuiltinRunner) browserPressKey(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args browser.KeyInput
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.PressKey(ctx, call.SessionID, tabID, args)
	if err != nil {
		return browserToolError(out, err)
	}
	return r.browserActionResult(ctx, call, out, result)
}

func (r *BuiltinRunner) browserWait(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args struct {
		browser.WaitInput
		browser.TextReadOptions
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if err := args.Validate(); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if args.ReadText && (args.Condition == "newTab" || args.Condition == "newWindow") {
		return toolJSONError(out, "invalid_arguments", "For newTab/newWindow omit readText and observe the chosen target.")
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	result, err := r.browser.Wait(ctx, call.SessionID, tabID, args.WaitInput)
	if err != nil {
		return browserToolError(out, err)
	}
	if args.ReadText {
		// A CSS wait follows a frame across navigation and returns its new ID.
		frameID, _ := result.Result["frameID"].(string)
		if frameID == "" {
			frameID = args.FrameID
		}
		page, err := r.browserReadDocument(ctx, call, tabID, args.TextReadOptions, args.WindowID, frameID)
		if err != nil {
			return browserToolError(out, fmt.Errorf("wait matched in tab %s but could not read it: %w", tabID, err))
		}
		result.Tab = page.Tab
		addBrowserDocumentText(result.Result, page)
	}
	return r.browserActionResult(ctx, call, out, result)
}

func (r *BuiltinRunner) browserActionResult(ctx context.Context, call Call, out Result, result browser.ActionResult) Result {
	if err := r.syncBrowserState(ctx, call.SessionID, result.Tab); err != nil {
		return browserToolError(out, err)
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "action": result})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 2
	if text, ok := result.Result["text"].(string); ok && (call.Name == BrowserScroll || call.Name == BrowserWait) {
		out.SummaryKind = SummaryReadChars
		out.SummaryCount = utf8.RuneCountInString(text)
	}
	return out
}

func (r *BuiltinRunner) browserNavigate(ctx context.Context, call Call, action string) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args struct {
		TabID string `json:"tabID"`
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
	if err != nil {
		return browserToolError(out, err)
	}
	var tab browser.TabSnapshot
	switch action {
	case "back":
		tab, err = r.browser.Back(ctx, call.SessionID, tabID)
	case "forward":
		tab, err = r.browser.Forward(ctx, call.SessionID, tabID)
	case "reload":
		tab, err = r.browser.Reload(ctx, call.SessionID, tabID)
	default:
		return toolJSONError(out, "invalid_browser_action", action)
	}
	if err != nil {
		return browserToolError(out, err)
	}
	if err := r.syncBrowserState(ctx, call.SessionID, tab); err != nil {
		return browserToolError(out, err)
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "action": action, "tab": tab})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 3
	return out
}

func (r *BuiltinRunner) browserClose(ctx context.Context, call Call) Result {
	out := browserBaseResult(call)
	if res, ok := r.browserReady(call, out); !ok {
		return res
	}
	var args struct {
		WindowID string `json:"windowID"`
		TabID    string `json:"tabID"`
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if args.WindowID != "" {
		tabID, err := r.browserResolveTabID(ctx, call.SessionID, args.TabID)
		if err != nil {
			return browserToolError(out, err)
		}
		if err := r.browser.CloseWindow(ctx, call.SessionID, tabID, args.WindowID); err != nil {
			return browserToolError(out, err)
		}
		out.Ok = true
		out.Content = jsonString(map[string]any{"ok": true, "windowID": args.WindowID, "closed": true})
		return out
	}
	tabs, err := r.browserTabs(ctx, call.SessionID)
	if err != nil {
		return browserToolError(out, err)
	}
	requestedTabID := strings.TrimSpace(args.TabID)
	if requestedTabID != "" {
		closed := 0
		for _, tab := range tabs {
			if tab.ID == requestedTabID {
				closed = 1
				break
			}
		}
		if err := r.browser.ReleaseTab(ctx, call.SessionID, requestedTabID); err != nil && !errors.Is(err, browser.ErrTabNotFound) {
			return browserToolError(out, err)
		}
		if err := r.forgetClosedBrowserTab(ctx, call.SessionID, requestedTabID); err != nil {
			return browserToolError(out, err)
		}
		remaining, err := r.browserTabs(ctx, call.SessionID)
		if err != nil {
			return browserToolError(out, err)
		}
		out.Ok = true
		out.Content = jsonString(map[string]any{"ok": true, "closed": closed, "has_tab": len(remaining) > 0, "tabs": remaining})
		out.SummaryKind = SummaryReturnedFields
		out.SummaryCount = 4
		return out
	}
	closed := 0
	for _, tab := range tabs {
		if strings.TrimSpace(tab.ID) == "" {
			continue
		}
		closed++
	}
	if err := r.browser.CloseSessionBrowser(ctx, call.SessionID); err != nil {
		for _, tabID := range browser.ClosedTabIDs(err) {
			if stateErr := r.forgetClosedBrowserTab(ctx, call.SessionID, tabID); stateErr != nil {
				return browserToolError(out, errors.Join(err, stateErr))
			}
		}
		return browserToolError(out, err)
	}
	if r.browserLifecycle != nil {
		if err := r.browserLifecycle.BrowserSessionClosed(ctx, call.SessionID, tabs); err != nil {
			return browserToolError(out, err)
		}
	} else if r.browserState != nil {
		if err := r.browserState.ClearBrowserState(ctx, call.SessionID); err != nil {
			return browserToolError(out, err)
		}
	}
	out.Ok = true
	out.Content = jsonString(map[string]any{"ok": true, "closed": closed, "has_tab": false})
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = 3
	return out
}

func (r *BuiltinRunner) forgetClosedBrowserTab(ctx context.Context, sessionID, tabID string) error {
	if r.browserLifecycle != nil {
		return r.browserLifecycle.BrowserTabClosed(ctx, sessionID, tabID)
	}
	if r.browserState != nil {
		return r.browserState.DeleteBrowserState(ctx, sessionID, tabID)
	}
	return nil
}

func browserBaseResult(call Call) Result {
	return Result{CallID: call.CallID, Name: call.Name}
}

func (r *BuiltinRunner) browserReady(call Call, out Result) (Result, bool) {
	if strings.TrimSpace(call.SessionID) == "" {
		return toolJSONError(out, "session_required", "session id is required"), false
	}
	if r.browser == nil {
		return toolJSONError(out, "browser_unavailable", "managed browser service is unavailable"), false
	}
	return out, true
}

func (r *BuiltinRunner) browserResolveTabID(ctx context.Context, sessionID, tabID string) (string, error) {
	tabID = strings.TrimSpace(tabID)
	if tabID == "" {
		tabs, err := r.browserTabs(ctx, sessionID)
		if err != nil {
			return "", err
		}
		if len(tabs) != 1 {
			return "", browser.ErrTabRequired
		}
		tabID = tabs[0].ID
	}
	// Recover only the requested page. Listing or closing saved tabs must not
	// start their renderers, and explicit IDs must work before the UI opens them.
	_, err := r.browser.GetTab(ctx, sessionID, tabID)
	if !errors.Is(err, browser.ErrTabNotFound) || r.browserState == nil {
		return tabID, err
	}
	state, err := r.browserState.GetBrowserTabState(ctx, sessionID, tabID)
	if errors.Is(err, store.ErrNotFound) {
		return "", browser.ErrTabNotFound
	}
	if err != nil {
		return "", err
	}
	tab, err := r.browser.Recover(ctx, sessionID, browser.RecoverHint{
		TabID: state.TabID, URL: state.URL, Title: state.Title,
		FaviconURL: state.FaviconURL, Mode: state.Mode, CreatedAt: state.CreatedAt,
	})
	if err != nil {
		return "", err
	}
	return tab.ID, r.syncBrowserState(ctx, sessionID, tab)
}

func (r *BuiltinRunner) browserTabs(ctx context.Context, sessionID string) (tabs []browser.TabSnapshot, err error) {
	defer func() {
		if err == nil && r.browserLifecycle != nil {
			tabs = r.browserLifecycle.FilterBrowserTabs(sessionID, tabs)
		}
	}()
	tabs, err = r.browser.ListTabs(ctx, sessionID)
	if err != nil || r.browserState == nil {
		return tabs, err
	}
	support, ok := r.browser.(browser.MetadataRecoverySupport)
	if !ok || !support.SupportsMetadataRecovery() {
		return tabs, nil
	}
	states, err := r.browserState.ListBrowserStates(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	live := make(map[string]struct{}, len(tabs))
	for _, tab := range tabs {
		live[tab.ID] = struct{}{}
	}
	for _, state := range states {
		if _, ok := live[state.TabID]; ok {
			continue
		}
		tab := browser.TabSnapshot{
			ID: state.TabID, SessionID: sessionID, URL: state.URL,
			Title: state.Title, FaviconURL: state.FaviconURL,
			Mode: r.browser.ProcessMode(ctx, sessionID), CreatedAt: state.CreatedAt, UpdatedAt: state.UpdatedAt,
		}
		live[tab.ID] = struct{}{}
		tabs = append(tabs, tab)
	}
	return tabs, nil
}

func (r *BuiltinRunner) syncBrowserState(ctx context.Context, sessionID string, tab browser.TabSnapshot) error {
	if r.browserLifecycle != nil {
		return r.browserLifecycle.BrowserTabUpdated(ctx, sessionID, tab)
	}
	if r.browserState == nil {
		return nil
	}
	in := store.BrowserStateInput{
		SessionID:  sessionID,
		TabID:      tab.ID,
		URL:        tab.URL,
		Title:      tab.Title,
		FaviconURL: tab.FaviconURL,
	}
	if err := store.NormalizeBrowserStateInput(&in); err != nil {
		if strings.TrimSpace(tab.ID) == "" {
			return nil
		}
		return r.browserState.DeleteBrowserState(ctx, sessionID, tab.ID)
	}
	_, err := r.browserState.PutBrowserState(ctx, in)
	return err
}

func browserToolError(out Result, err error) Result {
	reason := "browser_error"
	detail := err.Error()
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		reason = "browser_operation_cancelled"
		detail = "Browser request cancelled or timed out."
	} else if code := browser.ErrorCode(err); code != "" {
		reason = code
	} else if errors.Is(err, browser.ErrUnavailable) {
		reason = "browser_unavailable"
	} else if errors.Is(err, browser.ErrTabRequired) {
		reason = "browser_tab_required"
	} else if errors.Is(err, browser.ErrTabNotFound) {
		reason = "browser_tab_not_found"
	}
	payload := map[string]any{"ok": false, "reason": reason, "detail": detail}
	switch reason {
	case "browser_close_cancelled":
		payload["nextStep"] = "The user chose to stay. Do not retry closing. Check browser status for remaining tabs."
	case "element_stale", "element_ambiguous", "browser_frame_expired":
		payload["nextStep"] = "Observe the current page or frame again and use its unique element ref."
	case "observation_stale":
		payload["nextStep"] = "Get a fresh observation or screenshot. Use its observationID and current CSS coordinates."
	case "browser_wait_timeout", "browser_action_outcome_unknown", "browser_operation_cancelled":
		if out.Name == BrowserDownloads {
			payload["nextStep"] = "List downloads and inspect their status before considering another transfer."
		} else {
			payload["nextStep"] = "Input may already have taken effect; observe before retrying."
		}
	case "browser_dialog_open", "browser_dialog_expired":
		payload["nextStep"] = "Inspect the current dialog with builtin_browser_dialog before responding. Check the outcome before repeating the triggering action."
	}
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = len(payload)
	return toolJSON(out, false, payload)
}
