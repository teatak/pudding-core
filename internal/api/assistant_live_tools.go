package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"maps"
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
	call  live.FunctionCall
	data  map[string]any
	frame []byte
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
		data, frame := a.server.runLiveTool(ctx, a.sessionID, call, text)
		done <- liveToolResult{call, data, frame}
	}()
}

func (d *liveDialogue) finishDirect(result liveToolResult) live.FunctionResult {
	d.stopTool()
	reply := d.reply(result.call, result.data, result.data == nil)
	// Bind the frame to this exact tool response. A realtime video
	// stream can lag by a turn. Do not keep image bytes in replay state.
	if len(result.frame) > 0 {
		reply.Parts = []map[string]any{{"inlineData": map[string]any{"mimeType": "image/jpeg", "data": result.frame, "displayName": "frame.jpg"}}}
		reply.Response = maps.Clone(reply.Response)
		reply.Response["image"] = map[string]string{"$ref": "frame.jpg"}
	}
	return reply
}

func (d *liveDialogue) stopTool() {
	if d.cancelTool != nil {
		d.cancelTool()
		d.activeID, d.cancelTool, d.done = "", nil, nil
	}
}

func (s *Server) runLiveTool(ctx context.Context, sid string, call live.FunctionCall, text string) (map[string]any, []byte) {
	r, inspect, err := s.engine.CallAssistantLiveTool(ctx, sid, call.Name, text, call.Args)
	if err != nil || !r.Ok {
		// Never send a provider error body, paths or plugin credentials to Live.
		var failure struct{ Reason string }
		if errors.Is(err, store.ErrTurnRunning) {
			failure.Reason = "conversation_busy"
		} else if err == nil {
			_ = json.Unmarshal([]byte(r.Content), &failure)
		}
		if failure.Reason == "" {
			failure.Reason = "operation_unavailable"
		}
		return map[string]any{"error": liveExcerpt(failure.Reason, 80), "message": "Explain that the request could not be completed. Check chat for details. Do not retry or hand off automatically."}, nil
	}
	if call.Name == tool.CameraCapture || call.Name == tool.DesktopScreenshot || call.Name == tool.MediaRead {
		result := map[string]any{"inChat": true, "imageSent": false}
		if !inspect {
			return result, nil
		}
		if len(r.Attachments) != 1 {
			result["error"] = "expected_one_image"
			return result, nil
		}
		item := r.Attachments[0]
		frame, err := liveFrame(s.home, sid, item)
		if err != nil {
			result["error"] = "image_unavailable"
			return result, nil
		}
		result["imageSent"] = true
		return result, frame
	}
	return liveToolContent(call.Name, r.Content), nil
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
		for _, k := range strings.Fields(keys) {
			if v, ok := row[k]; ok {
				// Core has already bounded these reads. Trimming the page again
				// would skip text before nextOffset.
				if text, ok := v.(string); ok && !(name == tool.PageRead && k == "body" || name == tool.WebFetch && k == "content") {
					v = liveExcerpt(text, 480)
				}
				out[k] = v
			}
		}
		return out
	}
	visible := func(row map[string]any) bool {
		return (row["role"] == "user" || row["role"] == "assistant") && (row["kind"] == nil || row["kind"] == "text")
	}
	list := func(key, keys string) map[string]any {
		rows, _ := data[key].([]any)
		out := []map[string]any{}
		for _, entry := range rows {
			row, ok := entry.(map[string]any)
			if !ok || key == "messages" && !visible(row) {
				continue
			}
			if len(out) == 8 {
				return map[string]any{key: out, "truncated": true}
			}
			item := fields(row, keys)
			// Failed task summaries contain the provider's raw error body.
			if key == "tasks" && (row["status"] != string(store.TurnCompleted) || row["collectResult"] != true) {
				delete(item, "summary")
			}
			out = append(out, item)
		}
		return map[string]any{key: out, "truncated": data["truncated"] == true}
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
		return map[string]any{"excerpt": liveExcerpt(content, 1600)}
	}
	return nil
}
