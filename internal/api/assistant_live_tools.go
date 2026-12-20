package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/audio/live"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// Slow tools and permission prompts must not block sending PCM, interruption,
// or hang-up. Only the websocket loop mutates dialogue and writes responses.
type liveToolResult struct {
	call     live.FunctionCall
	data     map[string]any
	frame    []byte
	captures []store.Attachment
}

func (a *assistantCall) prepareTools(ctx context.Context, client *live.Client) error {
	defs, err := a.server.engine.AssistantLiveTools(ctx, a.sessionID)
	if err != nil {
		return err
	}
	a.dialogue.direct = make(map[string]bool, len(defs))
	for _, def := range defs {
		if err := client.AddTool(def.Name, def.Description, def.InputSchema); err != nil {
			return err
		}
		a.dialogue.direct[def.Name] = true
	}
	return nil
}

func directKey(call live.FunctionCall) string {
	if call.Name == tool.CameraCapture || call.Name == tool.DesktopScreenshot {
		return call.Name
	}
	return call.Name + string(call.Args)
}

func (a *assistantCall) startDirect(ctx context.Context, call live.FunctionCall, text string) {
	d := &a.dialogue
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan liveToolResult, 1)
	d.activeID, d.cancelTool, d.done = call.ID, cancel, done
	d.handled = true
	if d.called == nil {
		d.called = map[string]bool{}
	}
	d.called[directKey(call)] = true
	go func() {
		done <- a.runLiveTool(ctx, call, text)
	}()
}

func (a *assistantCall) finishDirect(result liveToolResult) live.FunctionResult {
	d := &a.dialogue
	d.stopTool()
	a.state.NewCaptures = append(a.state.NewCaptures, result.captures...)
	reply := d.reply(result.call, result.data, result.data == nil)
	// Attach the requested frame to this call only, never to the replay cache.
	reply.Image = result.frame
	return reply
}

func (d *liveDialogue) stopTool() {
	if d.cancelTool != nil {
		d.cancelTool()
		d.activeID, d.cancelTool, d.done = "", nil, nil
	}
}

func (a *assistantCall) runLiveTool(ctx context.Context, call live.FunctionCall, text string) liveToolResult {
	s, sid := a.server, a.sessionID
	out := liveToolResult{call: call}
	r, inspect, err := s.engine.CallAssistantLiveTool(ctx, sid, a.state.ID, call.Name, text, call.Args)
	if err != nil || !r.Ok {
		// Never send a provider error body, paths or plugin credentials to Live.
		var failure struct{ Reason string }
		if errors.Is(err, store.ErrTurnRunning) {
			failure.Reason = "conversation_busy"
		} else if call.Name == tool.MediaRead && errors.Is(err, store.ErrNotFound) {
			failure.Reason = "image_not_found"
		} else if err == nil {
			_ = json.Unmarshal([]byte(r.Content), &failure)
		}
		if failure.Reason == "" {
			failure.Reason = "operation_unavailable"
		}
		message := "Report only the returned error. If the cause is unknown, say so. Do not invent a device fault, retry or hand off automatically."
		switch failure.Reason {
		case "conversation_busy":
			message = "The chat assistant is busy with another task. This operation did not run. Do not retry or hand off automatically."
		case "image_not_found", "attachment_not_found":
			message = "No matching image was found. Ask which image to use. Do not claim the camera failed or capture again."
		}
		out.data = map[string]any{"error": liveExcerpt(failure.Reason, 80), "message": message}
		return out
	}
	// Local preview and model inspection are independent. Re-reading an
	// existing attachment must not create a new photo in this call.
	if call.Name == tool.CameraCapture || call.Name == tool.DesktopScreenshot {
		out.captures = r.Attachments
	} else if call.Name != tool.MediaRead {
		out.data = liveToolContent(call.Name, r.Content)
		return out
	}
	out.data = map[string]any{"inChat": true, "imageSent": false}
	if !inspect {
		out.data["message"] = "Capture succeeded. The image is available in the live call and chat. Confirm briefly. Do not capture again."
		return out
	}
	if len(r.Attachments) != 1 {
		out.data["error"] = "expected_one_image"
		out.data["message"] = "A single image was required for inspection. No pixels were sent. Do not describe the image or recapture."
		return out
	}
	frame, err := liveFrame(s.home, sid, r.Attachments[0])
	if err != nil {
		out.data["error"] = "image_unavailable"
		out.data["message"] = "The image is in chat but could not be prepared for inspection. Do not describe it or claim the capture failed."
		return out
	}
	out.data["imageSent"] = true
	out.frame = frame
	return out
}

func liveFrame(home, sid string, item store.Attachment) ([]byte, error) {
	if home == "" || !tool.MediaReadSupportsImage(item.MIME) {
		return nil, errInvalidAttachment
	}
	frame, err := attachment.NewService(home).ScreenshotForProvider(sid, item.AttachmentKey, item.MIME)
	if err != nil {
		return nil, err
	}
	if frame.MIME == "image/jpeg" {
		return frame.Data, nil
	}
	img, _, err := image.Decode(bytes.NewReader(frame.Data))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Return small, visible fields. In particular history_get_message includes
// raw tool parts, project lists contain paths and schedules carry full prompts.
func liveToolContent(name, content string) map[string]any {
	var data map[string]any
	if json.Unmarshal([]byte(content), &data) != nil || data == nil {
		return nil
	}
	fields := func(row map[string]any, keys string) map[string]any {
		out := map[string]any{}
		truncated := row["truncated"] == true
		for _, k := range strings.Fields(keys) {
			// Failed task summaries contain the provider's raw error body.
			if name == tool.AssistantTaskList && k == "summary" && (row["status"] != string(store.TurnCompleted) || row["collectResult"] != true) {
				continue
			}
			if v, ok := row[k]; ok {
				// Core has already bounded these reads. Trimming the page again
				// would skip text before nextOffset.
				if text, ok := v.(string); ok && !(name == tool.PageRead && k == "body" || name == tool.WebFetch && k == "content") {
					clipped := liveExcerpt(text, 480)
					truncated = truncated || clipped != strings.TrimSpace(text)
					v = clipped
				}
				out[k] = v
			}
		}
		if truncated {
			out["truncated"] = true
		}
		return out
	}
	visible := func(row map[string]any) bool {
		return (row["role"] == "user" || row["role"] == "assistant") && (row["kind"] == nil || row["kind"] == "text")
	}
	list := func(key, keys string) map[string]any {
		rows, _ := data[key].([]any)
		out := []map[string]any{}
		truncated := data["truncated"] == true || data["hasMore"] == true
		for _, entry := range rows {
			row, ok := entry.(map[string]any)
			if !ok || key == "messages" && !visible(row) {
				continue
			}
			if len(out) == 8 {
				return map[string]any{key: out, "truncated": true}
			}
			item := fields(row, keys)
			truncated = truncated || item["truncated"] == true
			out = append(out, item)
		}
		return map[string]any{key: out, "truncated": truncated}
	}
	switch name {
	case tool.TimeGetCurrent:
		iso, _ := data["iso"].(string)
		current, err := time.Parse(time.RFC3339, iso)
		if err != nil {
			return nil
		}
		return map[string]any{"localDateTime": current.Format("2006-01-02 Monday 15:04:05"), "utcOffset": current.Format("-07:00"), "timezone": data["timezone"]}
	case tool.WeatherGet:
		return data
	case tool.AssistantMemory:
		return list("memories", "content")
	case tool.AssistantTaskList:
		return list("tasks", "taskID title status summary pendingApprovals pendingUserInputs")
	case tool.ScheduledTask:
		return list("result", "name enabled nextAt state")
	case tool.AssistantProject:
		if _, ok := data["projects"]; ok {
			return list("projects", "id name")
		}
		return list("sessions", "id title running")
	case tool.SessionList:
		return list("sessions", "id title running")
	case tool.SessionRead, tool.HistorySearch:
		return list("messages", "id role text")
	case tool.HistoryGetMessage:
		if !visible(data) {
			return nil
		}
		return fields(data, "role text")
	case tool.WebSearch:
		return list("results", "title url snippet summary")
	case tool.WebFetch:
		return fields(data, "title url content truncated")
	case tool.ArtifactList:
		return list("items", "id kind name")
	case tool.PageRead:
		return fields(data, "body nextOffset")
	case tool.SheetRead:
		excerpt := liveExcerpt(content, 1600)
		return map[string]any{"excerpt": excerpt, "truncated": data["nextOffset"] != nil || excerpt != strings.TrimSpace(content)}
	}
	return nil
}
