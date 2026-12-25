package tool

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/modeloutput"
)

func TestBrowserModelViewCompactsTabMetadataBeforeBudgeting(t *testing.T) {
	icon := "data:image/png;base64," + strings.Repeat("A", modelResultMaxChars)
	tab := `{"id":"target","url":"https://example.org","title":"https://example.org","canGoBack":true,
		"sessionID":"session","targetID":"webContents:1","createdAt":"start","updatedAt":"latest","mode":"webview","faviconURL":"` + icon + `"}`
	for _, tc := range []struct{ name, raw, keep string }{
		{BrowserOpen, `{"tab":` + tab + `}`, `"url":"https://example.org"`},
		{BrowserStatus, `{"tabs":[` + tab + `,{"id":"next","faviconURL":"https://example.org/icon"}]}`, `"id":"next"`},
		{BrowserClose, `{"tabs":[` + tab + `],"closed":1}`, `"closed":1`},
		{BrowserObserve, `{"observation":{"tab":` + tab + `,"text":"old page"}}`, `"text":"old page"`},
		{BrowserScreenshot, `{"tab":` + tab + `,"windowID":"","width":480,"height":320,"attachmentKey":"original"}`, `"attachmentKey":"original"`},
		{BrowserClick, `{"action":{"tab":` + tab + `,"result":{"faviconURL":"page value","n":9007199254740993}}}`, `"result":{"faviconURL":"page value","n":9007199254740993}`},
	} {
		for _, canRead := range []bool{true, false} {
			for path, view := range map[string]string{
				"native": ModelResultContent(tc.name, true, tc.raw, "turn", "call", canRead),
				"mcp":    MCPResultPreview(Result{Name: tc.name, Ok: true, Content: tc.raw}, ResultReference{"turn", "call"}, canRead),
			} {
				if strings.Contains(view, "data:image") || strings.Contains(view, "https://example.org/icon") || strings.Contains(view, "preview_only") ||
					strings.Contains(view, `"sessionID"`) || strings.Contains(view, `"targetID"`) || strings.Contains(view, `"windowID":""`) ||
					strings.Count(view, "https://example.org") != 1 || !strings.Contains(view, `"canGoBack":true`) ||
					!strings.Contains(view, `"id":"target"`) || !strings.Contains(view, tc.keep) {
					t.Fatalf("%s %s canRead=%v unexpected view: %.200s", path, tc.name, canRead, view)
				}
				for _, key := range []string{`"createdAt"`, `"updatedAt"`, `"mode"`} {
					if strings.Contains(view, key) != (tc.name == BrowserStatus) {
						t.Fatalf("%s %s should only show %s in status: %s", path, tc.name, key, view)
					}
				}
			}
		}
	}
	raw := `{"tab":` + tab + `}`
	if ModelResultContent(HistoryGetMessage, true, raw, "turn", "call", true) != raw || ModelResultContent(WebFetch, true, raw, "", "", false) != raw {
		t.Fatal("readback or unrelated tool data changed")
	}
	for _, name := range []string{HistoryGetMessage, WebFetch} {
		if MCPResultPreview(Result{Name: name, Ok: true, Content: raw}, ResultReference{"turn", "call"}, true) != raw {
			t.Fatalf("%s: MCP readback or unrelated tool data changed", name)
		}
	}
}

func TestBrowserActionModelViewKeepsDistinctOutcomes(t *testing.T) {
	view := func(name, result string) string {
		raw := `{"ok":true,"action":{"tab":{"id":"tab","url":"https://host/"},"result":` + result + `}}`
		return ModelResultContent(name, true, raw, "turn", "call", true)
	}
	wait := view(BrowserWait, `{"matched":true,"url":"https://host/"}`)
	if strings.Count(wait, "https://host/") != 1 || !strings.Contains(wait, `"matched":true`) {
		t.Fatalf("expected one URL and the wait outcome: %s", wait)
	}
	frame := view(BrowserWait, `{"frameID":"child","windowID":"popup","url":"https://child/"}`)
	for _, want := range []string{"https://host/", "https://child/", `"frameID":"child"`, `"windowID":"popup"`} {
		if !strings.Contains(frame, want) {
			t.Fatalf("wait lost %s: %s", want, frame)
		}
	}
	const point = `{"ok":true,"x":0,"y":42,"cursorX":0,"cursorY":42,"windowID":"","frameID":"","delivered":true,"effect":"unverified"}`
	for _, name := range []string{BrowserClick, BrowserHover} {
		got := view(name, point)
		if strings.Count(got, `"ok":true`) != 1 || strings.Contains(got, "cursor") || strings.Contains(got, "windowID") || strings.Contains(got, "frameID") ||
			!strings.Contains(got, `"x":0`) || !strings.Contains(got, `"y":42`) || !strings.Contains(got, `"delivered":true`) || !strings.Contains(got, `"effect":"unverified"`) {
			t.Fatalf("%s should keep one point and the delivery outcome: %s", name, got)
		}
	}
	scroll := view(BrowserScroll, `{"moved":false,"x":0,"y":42,"cursorX":0,"cursorY":42}`)
	if !strings.Contains(scroll, `"cursorY":42`) || !strings.Contains(scroll, `"y":42`) || !strings.Contains(scroll, `"moved":false`) {
		t.Fatalf("scroll position and pointer location are independent: %s", scroll)
	}
}

func TestBrowserModelObservationDeduplicatesPageAndSelectors(t *testing.T) {
	const raw = `{"ok":true,"observation":{
		"tab":{"id":"tab","url":"https://host/","title":"Inbox"},"url":"https://host/","title":"Inbox","windows":[],
		"frames":[{"frameID":"root","main":true,"url":"https://host/","name":"","parentFrameID":""},
			{"frameID":"child","main":false,"parentFrameID":"root","name":"editor","url":"https://embed/"}],
		"scrollContainers":[{"ref":"scroller","selector":"scroller"},{"ref":"panel","selector":"#panel"}],
		"elements":[{"index":0,"ref":"field","selector":"field","tag":"input","value":""}],
		"controlTree":[{"depth":0,"elementIndex":0}],"text":"Body","nextOffset":null}}`
	view := MCPResultPreview(Result{Name: BrowserObserve, Ok: true, Content: raw}, ResultReference{"turn", "call"}, true)
	for _, once := range []string{"https://host/", "Inbox", `"scroller"`, `"field"`} {
		if strings.Count(view, once) != 1 {
			t.Fatalf("expected one copy of %s: %s", once, view)
		}
	}
	for _, want := range []string{`"id":"tab"`, `"frameID":"root"`, `"frameID":"child"`, `"parentFrameID":"root"`, "https://embed/", `"name":"editor"`,
		`"ref":"scroller"`, `"selector":"#panel"`, `"ref":"field"`, `"value":""`, `"nextOffset":null`, "Body"} {
		if !strings.Contains(view, want) {
			t.Fatalf("lost %s: %s", want, view)
		}
	}
	if strings.Contains(view, `"windows"`) || strings.Contains(view, `"parentFrameID":""`) || strings.Contains(view, `"name":""`) {
		t.Fatalf("empty frame metadata: %s", view)
	}
}

func TestBrowserObservationModelTree(t *testing.T) {
	const raw = `{"ok":true,"observation":{"tab":{"id":"tab","faviconURL":"data:image/png;base64,AAAA"},"frameID":"frame","windowID":"popup","observationID":"view","nextOffset":24,"text":"Employee records","controlTree":[
		{"depth":0,"role":"table","name":"Employees"},
		{"depth":1,"role":"row","name":"E-2047 Lin"},{"depth":2,"elementIndex":22},
		{"depth":1,"role":"row","name":"E-2173 Lin"},{"depth":2,"elementIndex":23}],
		"elements":[{"index":22,"tag":"button","text":"Edit","ref":"pudding-ref:first"},
		{"index":23,"tag":"button","text":"Edit","accessibleName":"Edit","ref":"pudding-ref:second","focused":true,"disabled":true,"bounds":{"x":7}}]}}`
	full := ModelResultContent(BrowserObserve, true, raw, "turn", "call", true)
	if strings.Contains(full, "faviconURL") {
		t.Fatal("tab icon leaked into control tree")
	}
	want := "  row \"E-2173 Lin\"\n    #23 button \"Edit\"\t"
	for _, s := range []string{want, `"ref":"pudding-ref:second"`, `"disabled":true`, `"focused":true`, `"observationID":"view"`, `"frameID":"frame"`, `"windowID":"popup"`, `"nextOffset":24`, "Page text:\nEmployee records"} {
		if !strings.Contains(full, s) {
			t.Fatalf("missing %q in %s", s, full)
		}
	}
	if strings.Count(full, "pudding-ref:second") != 1 || strings.Contains(full, `"elements":`) {
		t.Fatalf("duplicated controls: %s", full)
	}
	large := strings.Replace(raw, "Employee records", strings.Repeat("内容", modelResultMaxChars), 1)
	bounded := ModelResultContent(BrowserObserve, true, large, "turn", "call", true)
	if !strings.Contains(bounded, want) || !strings.Contains(bounded, `"result_ref"`) || !strings.Contains(bounded, `"preview_only":true`) || utf8.RuneCountInString(bounded) > modelResultMaxChars {
		t.Fatal("large page text displaced the actionable tree or lost its readback")
	}
	unlimited := ModelResultContent(BrowserObserve, true, large, "", "", false)
	if !strings.Contains(unlimited, strings.Repeat("内容", modelResultMaxChars)) || !strings.Contains(unlimited, `"bounds":{"x":7}`) {
		t.Fatal("discarded content without a history reader")
	}
	const legacy = `{"ok":true,"observation":{"text":"old page","elements":[{"index":0,"tag":"button","ref":"old-ref"}]}}`
	if got := ModelResultContent(BrowserObserve, true, legacy, "turn", "call", true); got != legacy {
		t.Fatal("historical flat observations must stay readable")
	}
}

func TestBrowserObservationModelFilters(t *testing.T) {
	text := `{"ok":true,"observation":{"include":"text","query":"order","text":"[42] Order 12","textOffset":0,"nextTextOffset":13,"totalElements":0,"nextOffset":null,"observationID":"","elements":[]}}`
	view := ModelResultContent(BrowserObserve, true, text, "turn", "call", true)
	if !strings.Contains(view, "Excerpts [source offset]:\n[42] Order 12") || !strings.Contains(view, `"nextTextOffset":13`) || strings.Contains(view, "totalElements") || strings.Contains(view, "observationID") || strings.Contains(view, "nextOffset") {
		t.Fatalf("unexpected text result: %s", view)
	}
	controls := `{"ok":true,"observation":{"include":"controls","query":"order","text":"","textOffset":0,"nextTextOffset":null,"totalElements":2,"nextOffset":1,"elements":[{"index":0,"tag":"button","ref":"btn","selector":"#order"}],"controlTree":[{"depth":0,"elementIndex":0}]}}`
	view = ModelResultContent(BrowserObserve, true, controls, "turn", "call", true)
	if !strings.Contains(view, `"nextOffset":1`) || !strings.Contains(view, `"ref":"btn"`) || !strings.Contains(view, `"selector":"#order"`) || strings.Contains(view, "nextTextOffset") || strings.Contains(view, "Excerpts") || strings.Contains(view, "Page text") {
		t.Fatalf("unexpected controls result: %s", view)
	}
	view = ModelResultContent(BrowserObserve, true, strings.Replace(controls, "#order", "btn", 1), "turn", "call", true)
	if strings.Count(view, `"btn"`) != 1 || !strings.Contains(view, `"ref":"btn"`) {
		t.Fatalf("expected one usable ref: %s", view)
	}
}

func TestBrowserTextLeavesFrameDiscoveryToControls(t *testing.T) {
	const raw = `{"ok":true,"observation":{"include":"text","tab":{"id":"tab","title":"Parent"},"windowID":"popup","frameID":"child","frames":[{"frameID":"child","url":"https://embed.example/"}],"unavailableFrames":["https://other.example/"],"title":"Child","url":"https://page.example/","text":"Body","textOffset":0,"nextTextOffset":null,"textMode":"document","elements":[]}}`
	view := ModelResultContent(BrowserObserve, true, raw, "turn", "call", true)
	for _, field := range []string{`"id":"tab"`, `"frameID":"child"`, `"windowID":"popup"`, "Child", "https://page.example/", "Body", "result_ref"} {
		if !strings.Contains(view, field) {
			t.Fatalf("lost %s in text view: %s", field, view)
		}
	}
	if strings.Contains(view, "Parent") || strings.Contains(view, `"frames"`) || strings.Contains(view, "unavailableFrames") {
		t.Fatalf("text view repeated tab or frame metadata: %s", view)
	}
	controls := strings.Replace(raw, `"include":"text"`, `"include":"controls"`, 1)
	view = MCPResultPreview(Result{Name: BrowserObserve, Ok: true, Content: controls}, ResultReference{"turn", "call"}, true)
	if !strings.Contains(view, "https://embed.example/") || !strings.Contains(view, "https://other.example/") ||
		!strings.Contains(view, "Parent") || !strings.Contains(view, "Child") {
		t.Fatalf("frame discovery lost: %s", view)
	}
}

func TestMCPBrowserTextPages(t *testing.T) {
	ref := ResultReference{"turn", "call"}
	// Shorter than the native character limit, but too large for one MCP response.
	text := []rune(strings.Repeat("read 骑🚲\n", 1100))
	const start = 9876
	observation := map[string]any{"include": "text", "elements": []any{}, "tab": map[string]any{"id": "tab"},
		"query": "read", "wholeBlock": true, "textMode": "document", "nextTextOffset": nil,
		"textOffset": start, "text": string(text), "textChars": start + len(text)}
	raw := func() string { return jsonString(map[string]any{"ok": true, "observation": observation}) }
	if !strings.HasSuffix(ModelResultContent(BrowserObserve, true, raw(), "turn", "call", true), string(text)) ||
		!strings.HasSuffix(MCPResultPreview(Result{Name: BrowserObserve, Ok: true, Content: raw()}, ref, false), string(text)) {
		t.Fatal("MCP byte limit applied to a native or unbounded read")
	}
	for _, url := range []string{"https://example.org/", "https://example.org/?" + strings.Repeat("a", 10000)} {
		observation["url"] = url
		offset := start
		for offset < start+len(text) {
			observation["textOffset"] = offset
			observation["text"] = string(text[offset-start:])
			page := MCPResultPreview(Result{Name: BrowserObserve, Ok: true, Content: raw()}, ref, true)
			header, body, ok := strings.Cut(page, "\nMatching blocks:\n")
			if !ok || body == "" || len(page) > mcpBrowserTextBytes || !strings.Contains(header, `"id":"tab"`) ||
				!strings.Contains(header, `"result_ref"`) || !strings.HasPrefix(observation["text"].(string), body) {
				t.Fatalf("invalid page at %d (%d bytes): %.260s", offset, len(page), page)
			}
			offset += utf8.RuneCountInString(body)
			if offset == start+len(text) {
				if !strings.Contains(header, `"nextTextOffset":null`) {
					t.Fatalf("missing final cursor: %s", header)
				}
			} else if !strings.Contains(header, fmt.Sprintf(`"nextTextOffset":%d`, offset)) || !strings.Contains(header, `"truncated":true`) {
				t.Fatalf("cursor must follow the last visible character: %s", header)
			}
		}
	}
}

func TestBrowserObservationModelTableCursor(t *testing.T) {
	rows := make([][]string, 30)
	for i := range rows {
		rows[i] = []string{fmt.Sprint(i + 40), strings.Repeat("账单🚲", 200)}
	}
	raw := jsonString(map[string]any{"ok": true, "observation": map[string]any{
		"include": "table", "query": "账单", "elements": []any{}, "text": "", "textOffset": 0, "nextTextOffset": nil, "nextOffset": nil,
		"table": map[string]any{"index": 1, "count": 2, "headers": []string{"ID", "内容"}, "offset": 40, "totalRows": 70, "rows": rows},
	}})
	view := ModelResultContent(BrowserObserve, true, raw, "turn", "call", true)
	var got struct {
		Observation struct {
			Table struct {
				Rows    [][]string
				Headers []string
			}
			NextOffset int
		}
	}
	if err := json.Unmarshal([]byte(view), &got); err != nil {
		t.Fatal(err)
	}
	table := got.Observation.Table
	n := len(table.Rows)
	if n == 0 || n >= len(rows) || got.Observation.NextOffset != 40+n || len(table.Headers) != 2 || table.Headers[1] != "内容" || table.Rows[n-1][1] != rows[n-1][1] {
		t.Fatalf("table preview split a row or lost its cursor: rows=%d next=%d", n, got.Observation.NextOffset)
	}
	if utf8.RuneCountInString(view) > modelResultMaxChars || !strings.Contains(view, `"result_ref"`) || strings.Contains(view, "nextTextOffset") {
		t.Fatal("incorrect table preview or readback")
	}
	full := ModelResultContent(BrowserObserve, true, raw, "", "", false)
	if !strings.Contains(full, jsonString(rows)) || !strings.Contains(full, `"nextOffset":null`) {
		t.Fatal("truncated rows without a history reader")
	}
}

func TestBrowserObservationModelControlLinks(t *testing.T) {
	const base = "https://example.test/"
	prefix := base + strings.Repeat("p", 199-len(base)) + "界"
	long := prefix + "?tracking=" + strings.Repeat("x", 1200)
	var elements, tree []any
	for i := 0; i < 60; i++ {
		href := fmt.Sprintf("%s%d", base, i)
		if i%5 == 0 {
			href = long
		} else if i == 1 {
			href = prefix
		}
		elements = append(elements, map[string]any{"index": i, "tag": "a", "ref": fmt.Sprintf("ref-%d", i), "href": href})
		tree = append(tree, map[string]any{"depth": 0, "elementIndex": i})
	}
	raw := jsonString(map[string]any{"ok": true, "observation": map[string]any{
		"include": "controls", "elements": elements, "controlTree": tree, "nextOffset": nil, "text": "",
	}})
	for _, view := range []string{
		ModelResultContent(BrowserObserve, true, raw, "turn", "call", true),
		MCPResultPreview(Result{Name: BrowserObserve, Ok: true, Content: raw}, ResultReference{"turn", "call"}, true),
	} {
		if got := strings.Count(view, `"ref":"ref-`); got != 60 || !strings.Contains(view, `"nextOffset":null`) {
			t.Fatalf("tracking links displaced controls: got %d of 60 in %d bytes", got, len(view))
		}
		if strings.Count(view, `"href":"`+prefix+`…"`) != 12 || !strings.Contains(view, `"href":"`+prefix+`"`) ||
			!strings.Contains(view, `"href":"https://example.test/2"`) || !strings.Contains(view, `"result_ref"`) {
			t.Fatal("expected marked link prefixes, intact short links and a history reference")
		}
	}
}

func TestBrowserObservationModelControlCursor(t *testing.T) {
	// The desktop groups descendants under their ancestors. A scrolled-out
	// descendant can therefore precede another visible control in tree order.
	href := "https://example.test/" + strings.Repeat("z", 410)
	for _, grouped := range []bool{false, true} {
		const total = 75
		for start := 0; start < total; {
			end := min(total, start+30)
			var elements, tree []any
			depth := 0
			if grouped {
				tree = append(tree, map[string]any{"depth": 0, "role": "list", "name": "Posts"})
				depth = 1
			}
			for i := start; i < end; i++ {
				elements = append(elements, map[string]any{
					"index": i, "tag": "a", "text": fmt.Sprintf("Post %d", i),
					"ref": fmt.Sprintf("ref-%d", i), "href": href,
				})
				tree = append(tree, map[string]any{"depth": depth, "elementIndex": i})
			}
			if grouped && end-start > 2 {
				tree[2], tree[len(tree)-1] = tree[len(tree)-1], tree[2]
			}
			var next any
			if end < total {
				next = end
			}
			raw := jsonString(map[string]any{"ok": true, "observation": map[string]any{
				"elements": elements, "controlTree": tree, "nextOffset": next, "totalElements": total,
				"text": strings.Repeat("文", 6000), "textOffset": 0, "nextTextOffset": nil, "truncated": false,
			}})
			view := ModelResultContent(BrowserObserve, true, raw, "turn", "call", true)
			var header struct {
				Observation struct{ NextOffset *int }
			}
			line, _, _ := strings.Cut(view, "\n")
			if err := json.Unmarshal([]byte(line), &header); err != nil {
				t.Fatal(err)
			}
			resume := total
			if header.Observation.NextOffset != nil {
				resume = *header.Observation.NextOffset
			}
			if resume <= start || resume > end || utf8.RuneCountInString(view) > modelResultMaxChars {
				t.Fatalf("bad control page [%d,%d), next=%d", start, end, resume)
			}
			for i := start; i < end; i++ {
				if strings.Contains(view, fmt.Sprintf(`"ref":"ref-%d"`, i)) != (i < resume) {
					t.Fatalf("grouped=%t: ref %d not consistent with visible page [%d,%d)", grouped, i, start, resume)
				}
			}
			if grouped && !strings.Contains(view, `list "Posts"`) {
				t.Fatal("missing group for previewed controls")
			}
			if strings.Count(view, "z…") != resume-start {
				t.Fatal("compact control pages must also shorten long links")
			}
			full := ModelResultContent(BrowserObserve, true, raw, "", "", false)
			if !strings.Contains(full, `"nextOffset":`+jsonString(next)) ||
				strings.Count(full, `"ref":"ref-`) != end-start || strings.Count(full, href) != end-start {
				t.Fatal("original observation page changed without a history reader")
			}
			start = resume
		}
	}
}

func TestBrowserObservationPreviewRetainsSelectedOptions(t *testing.T) {
	const form = `{"observation":{"elements":[{"index":0,"tag":"select","ref":"cities","multiple":true,"optionCount":90,"value":"c4","options":[
		{"value":"c4","label":"First","selected":true},{"value":"c5","label":"Unused","selected":false},
		{"value":"c67","label":"Second","selected":true},{"value":"c88","label":"Third","selected":true}]}],
		"controlTree":[{"depth":0,"elementIndex":0}],"text":"article","nextOffset":null}}`
	raw := strings.Replace(form, "article", strings.Repeat("x", modelResultMaxChars), 1)
	view := ModelResultContent(BrowserObserve, true, raw, "turn", "call", true)
	for _, want := range []string{`"multiple":true`, `"value":"c67"`, `"label":"Third"`, `"nextOffset":null`, `"result_ref"`} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %s in compressed selection", want)
		}
	}
	if strings.Contains(view, "Unused") || utf8.RuneCountInString(view) > modelResultMaxChars {
		t.Fatal("selection preview should omit unselected options and fit the model budget")
	}
	requested := strings.Replace(raw, `"optionCount":90`, `"optionCount":90,"optionOffset":0,"nextOptionOffset":50`, 1)
	page := ModelResultContent(BrowserObserve, true, requested, "turn", "call", true)
	for _, want := range []string{`"label":"Unused"`, `"optionOffset":0`, `"nextOptionOffset":50`} {
		if !strings.Contains(page, want) || utf8.RuneCountInString(page) > modelResultMaxChars {
			t.Fatalf("requested choices lost or over budget: %s", want)
		}
	}
	huge := strings.Replace(raw, "Second", strings.Repeat("市", modelResultMaxChars), 1)
	compact := ModelResultContent(BrowserObserve, true, huge, "turn", "call", true)
	if !strings.Contains(compact, `"ref":"cities"`) || !strings.Contains(compact, `"selectedCount":3`) ||
		!strings.Contains(compact, `"nextOffset":null`) || utf8.RuneCountInString(compact) > modelResultMaxChars {
		t.Fatal("an oversized first control must keep its reference, selection count and a usable cursor")
	}
	oversized := strings.Replace(requested, "Unused", strings.Repeat("市", modelResultMaxChars), 1)
	page = ModelResultContent(BrowserObserve, true, oversized, "turn", "call", true)
	if strings.Contains(page, "selectedCount") || !strings.Contains(page, `"nextOptionOffset":50`) || !strings.Contains(page, `"result_ref"`) {
		t.Fatal("oversized option pages must keep their cursor and readback without counting page entries as selections")
	}
}

func TestBrowserInlineModelTextCursor(t *testing.T) {
	text := strings.Repeat("骑🚲\n", 6000)
	for _, tc := range []struct {
		name, action, mode, label, outcome string
		offset                             int
	}{
		{BrowserScroll, "scroll", "viewport", "\nViewport text:\n", `"moved":true`, 0},
		{BrowserScroll, "scroll", "viewport", "\nViewport text:\n", `"moved":true`, 947},
		{BrowserOpen, "", "document", "\nPage text:\n", `"id":"opened"`, 0},
		{BrowserWait, "wait", "document", "\nPage text:\n", `"matched":true`, 0},
	} {
		fields := map[string]any{"textMode": tc.mode, "text": text, "textOffset": tc.offset, "nextTextOffset": nil}
		envelope := fields
		if tc.name == BrowserOpen {
			fields["tab"] = map[string]any{"id": "opened"}
		} else {
			if tc.name == BrowserScroll {
				fields["moved"] = true
			} else {
				fields["matched"] = true
			}
			envelope = map[string]any{"action": map[string]any{"action": tc.action, "result": fields}}
		}
		envelope["ok"] = true
		raw := jsonString(envelope)
		native := ModelResultContent(tc.name, true, raw, "turn", "call", true)
		mcp := MCPResultPreview(Result{Name: tc.name, Ok: true, Content: raw, SummaryKind: SummaryReadChars}, ResultReference{"turn", "call"}, true)
		if utf8.RuneCountInString(native) > modelResultMaxChars || len(mcp) > mcpBrowserTextBytes {
			t.Fatalf("%s exceeded preview limit", tc.name)
		}
		for _, view := range []string{native, mcp} {
			header, body, ok := strings.Cut(view, tc.label)
			if !ok || !strings.Contains(header, tc.outcome) || body == "" || !strings.HasPrefix(text, body) ||
				!strings.Contains(header, fmt.Sprintf(`"nextTextOffset":%d`, tc.offset+utf8.RuneCountInString(body))) || !strings.Contains(header, `"result_ref"`) {
				t.Fatalf("%s lost the outcome or cursor: %.300s", tc.name, view)
			}
		}
	}
}

func TestBrowserObservationModelTextCursor(t *testing.T) {
	const start = 9876
	text := strings.Repeat("中🚲\n", 6000) + "footer"
	for _, fixture := range []string{"article", "button", "large-frames"} {
		observation := map[string]any{
			"textMode": "document", "textOffset": start, "text": text,
			"textChars": start + utf8.RuneCountInString(text), "nextTextOffset": nil,
			"truncated": false, "elements": []any{},
			"tab": map[string]any{"id": "target"}, "frameID": "child",
		}
		switch fixture {
		case "button":
			observation["elements"] = []any{map[string]any{"index": 3, "tag": "button", "ref": "keep"}}
			observation["controlTree"] = []any{map[string]any{"depth": 0, "elementIndex": 3}}
			observation["nextOffset"] = 4
		case "large-frames":
			observation["frames"] = []any{map[string]any{"url": "https://example.org/?q=" + strings.Repeat("x", modelResultMaxChars)}}
		}
		raw := jsonString(map[string]any{"ok": true, "observation": observation})
		view := ModelResultContent(BrowserObserve, true, raw, "turn", "call", true)
		header, _, _ := strings.Cut(view, "\n")
		_, body, ok := strings.Cut(view, "\nPage text:\n")
		shown, _, notice := strings.Cut(body, "\nPreview:")
		if !ok || !notice || shown == "" || !strings.HasPrefix(text, shown) || utf8.RuneCountInString(view) > modelResultMaxChars {
			t.Fatalf("expected a bounded, contiguous preview for %s", fixture)
		}
		var result struct {
			Observation struct {
				TextOffset, NextTextOffset, NextOffset int
				Truncated                              bool
			}
		}
		if err := json.Unmarshal([]byte(header), &result); err != nil {
			t.Fatal(err)
		}
		got := result.Observation
		if got.TextOffset != start || got.NextTextOffset != start+utf8.RuneCountInString(shown) || !got.Truncated {
			t.Fatalf("preview skips part of the page: %+v", got)
		}
		if !strings.Contains(header, `"id":"target"`) || !strings.Contains(header, `"frameID":"child"`) || !strings.Contains(header, `"result_ref"`) {
			t.Fatalf("lost target or readback for %s", fixture)
		}
		if fixture == "button" && (got.NextOffset != 4 || !strings.Contains(view, `"ref":"keep"`)) {
			t.Fatal("text preview changed the control page")
		}
		full := ModelResultContent(BrowserObserve, true, raw, "", "", false)
		if !strings.HasSuffix(full, text) || !strings.Contains(full, `"nextTextOffset":null`) {
			t.Fatal("unbounded read lost the original final page")
		}
	}
}

func TestComputerObservationModelTree(t *testing.T) {
	const raw = `{"ok":true,"screenshotError":{"code":"no_image"},"observation":{"appID":"example","windowID":42,"truncated":true,"elements":[
		{"elementID":"win","role":"AXWindow"},
		{"index":1,"parentIndex":3,"elementID":"edit-a","role":"AXTextArea","focused":true,"value":"a\nb","actions":["set_value","paste"],"frame":{"x":7,"y":8,"width":9,"height":10}},
		{"index":2,"parentIndex":1,"elementID":"hint","role":"AXStaticText","label":"text\n#90 fake"},
		{"index":3,"parentIndex":0,"elementID":"sheet","role":"AXSheet","label":"弹窗"},
		{"index":4,"parentIndex":0,"elementID":"secret","role":"AXTextField","secure":true,"value":"PRIVATE","enabled":false},
		{"elementID":"legacy","role":"AXButton","selected":true}
	]}}`
	tree := ModelResultContent(ComputerObserve, true, raw, "turn", "call", true)
	lines := strings.Split(tree, "\n")
	if len(lines) != 9 || lines[1] != `Focused: #1 AXTextArea elementID="edit-a"` {
		t.Fatalf("unexpected focus or multiline control: %s", tree)
	}
	wantRows := []string{"#0 AXWindow", `├─ #3 AXSheet "弹窗"`, "│  └─ #1 AXTextArea", `│     └─ #2 AXStaticText "text\n#90 fake"`, "└─ #4 AXTextField", "#5 AXButton"}
	for i, prefix := range wantRows {
		if !strings.HasPrefix(lines[i+3], prefix+"\t") {
			t.Fatalf("row %d = %s, want %s", i, lines[i+3], prefix)
		}
	}
	for _, field := range []string{`"windowID":42`, `"screenshotError":{"code":"no_image"}`, `"truncated":true`, `"result_ref":{"turn_id":"turn","call_id":"call"}`} {
		if !strings.Contains(lines[0], field) {
			t.Errorf("missing metadata %s", field)
		}
	}
	for _, field := range []string{`"elementID":"edit-a"`, `"actions":["set_value","paste"]`, `"value":"a\nb"`, `"frame":[7,8,9,10]`} {
		if !strings.Contains(lines[5], field) {
			t.Errorf("editor missing %s", field)
		}
	}
	if strings.Contains(tree, "PRIVATE") || strings.Contains(tree, `"elements":`) ||
		!strings.Contains(lines[7], `"secure":true`) || !strings.Contains(lines[7], `"enabled":false`) || !strings.Contains(lines[8], `"selected":true`) {
		t.Fatal("secure value, state flags or raw element array mishandled")
	}
	if enabled := ModelResultContent(ComputerObserve, true, raw, "turn", "call", true, OutputPresentation{Enabled: true}); enabled != tree {
		t.Fatal("observe view changed with unrelated declared-field presentation preference")
	}
	for _, other := range []string{`{"ok":true,"screenshot":{"attachmentKey":"image"},"observationError":{"code":"no_ax"}}`, `{"ok":false,"code":"computer_unavailable"}`} {
		if got := ModelResultContent(ComputerObserve, !strings.Contains(other, `"ok":false`), other, "turn", "call", true); got != other {
			t.Fatalf("result without an AX snapshot changed: %s", got)
		}
	}
}

func TestComputerActPreviewKeepsInterruptedStepAndTreeAfterLongBatch(t *testing.T) {
	// A full batch can exhaust the tree budget in focus metadata alone.
	click := `{"type":"click","delivery":"background","effectVerified":false,"completed":true,"pointerProgress":{"eventsPosted":2,"eventsPlanned":2},"focusAfter":{"appActive":false,"windowTitle":"` + strings.Repeat("Folder ", 40) + `"}}`
	prefix := strings.Repeat(click+",", 30) + click
	for _, snapshot := range []string{"", `,"observation":{"windowID":42,"elements":[{"elementID":"done","role":"AXButton"}]}`} {
		raw := `{"ok":false,"outcome":"unknown","retryable":false,"result":{"actions":[` + prefix +
			`],"completedCount":31,"failedIndex":31,"failure":{"outcome":"unknown","pointerProgress":{"eventsPosted":1,"eventsPlanned":2,"appActiveBefore":false,"appActiveAfter":true}}}` + snapshot + `}`
		view := ModelResultContent(ComputerAct, false, raw, "turn", "act", true)
		header, _, _ := strings.Cut(view, "\n")
		for _, field := range []string{`"completedCount":31`, `"failedIndex":31`, `"failure":`, `"eventsPosted":1`, `"appActiveAfter":true`, `"outcome":"unknown"`, `"retryable":false`, `"result_ref":`} {
			if !strings.Contains(header, field) {
				t.Errorf("action preview lost %s", field)
			}
		}
		if len(view) > ModelPreviewBytes || strings.Count(header, `"eventsPosted":2`) != 31 ||
			(snapshot != "" && !strings.Contains(view, "#0 AXButton")) {
			t.Errorf("action preview lost completed events or tree, bytes=%d", len(view))
		}
		if full := ModelResultContent(ComputerAct, false, raw, "turn", "act", false); strings.Count(full, "Folder ") != 31*40 {
			t.Error("compacted action evidence without history readback")
		}
	}
}

func TestComputerObservationModelTreeBoundsWholeBranches(t *testing.T) {
	controls := []map[string]any{{"role": "AXWindow", "elementID": "window"}}
	for i := 1; i < 200; i++ {
		controls = append(controls, map[string]any{"parentIndex": 0, "role": "AXButton", "elementID": fmt.Sprintf("button-%d", i), "label": strings.Repeat("测", 100)})
	}
	controls = append(controls, map[string]any{"parentIndex": 0, "role": "AXGroup", "elementID": "editor-group"},
		map[string]any{"parentIndex": 200, "role": "AXTextArea", "elementID": "focused-editor", "focused": true, "actions": []string{"set_value"}},
		map[string]any{"parentIndex": 203, "role": "AXTextField", "elementID": "search", "actions": []string{"set_value"}},
		map[string]any{"parentIndex": 0, "role": "AXGroup", "elementID": "form", "label": "Form"},
		map[string]any{"parentIndex": 203, "role": "AXComboBox", "elementID": "choice", "actions": []string{"set_value"}})
	raw := jsonString(map[string]any{"ok": true, "observation": map[string]any{"elements": controls}})
	for _, canRead := range []bool{true, false} {
		out := ModelResultContent(ComputerObserve, true, raw, "t", "c", canRead)
		for _, want := range []string{"Focused: #201", "├─ #200 AXGroup", "│  └─ #201 AXTextArea", `"elementID":"focused-editor"`,
			`└─ #203 AXGroup "Form"`, `"elementID":"form"`, "   ├─ #202 AXTextField", `"elementID":"search"`, "   └─ #204 AXComboBox", `"elementID":"choice"`} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing focus or editable path %q", want)
			}
		}
		// A compact structural row still counts, even without an action ID.
		count := strings.Count(out, "\t{")
		ids := strings.Count(out, `"elementID":`)
		if canRead {
			if !strings.Contains(out, "#200 AXGroup\t{}") || ids != count-1 {
				t.Fatal("only the empty layout group may lose its metadata")
			}
			if count >= len(controls) || utf8.RuneCountInString(out) > modelResultMaxChars || !strings.Contains(out, fmt.Sprintf("\n%d controls omitted.", len(controls)-count)) || !strings.Contains(out, `"result_ref"`) {
				t.Fatal("large observation lost its budget, omission count or readback")
			}
		} else if count != len(controls) || ids != count || strings.Contains(out, "omitted") || strings.Contains(out, "result_ref") {
			t.Fatal("controls omitted without a history reader")
		}
	}
}

func TestComputerPreviewKeepsLateActionsAndMatches(t *testing.T) {
	controls := []map[string]any{{"role": "AXWindow", "elementID": "window"}}
	for i := 0; i < 100; i++ {
		controls = append(controls, map[string]any{"role": "AXStaticText", "elementID": fmt.Sprintf("text-%d", i), "parentIndex": 0, "label": strings.Repeat("信息", 12)})
	}
	controls = append(controls, map[string]any{"role": "AXGroup", "elementID": "group", "parentIndex": 0},
		map[string]any{"role": "AXButton", "elementID": "target", "parentIndex": 101, "description": "设备", "actions": []string{"press"}})
	for _, query := range []string{"", "设备"} {
		raw := jsonString(map[string]any{"ok": true, "query": query, "observation": map[string]any{"elements": controls}, "screenshotError": map[string]string{"code": "permission_denied"}})
		tree := ModelResultContent(ComputerObserve, true, raw, "t", "c", true)
		if len(tree) > ModelPreviewBytes || !strings.Contains(tree, "#101 AXGroup") || !strings.Contains(tree, `"elementID":"target"`) || !strings.Contains(tree, `"actions":["press"]`) || !strings.Contains(tree, "permission_denied") {
			t.Fatalf("missing target, path or channel error in %d bytes", len(tree))
		}
		if query == "" && (!strings.Contains(tree, "controls omitted") || !strings.Contains(tree, "/observation/elements")) {
			t.Fatal("missing readback guidance")
		}
		if query != "" && (!strings.Contains(tree, `"match":true`) || strings.Contains(tree, "AXStaticText")) {
			t.Fatal("query failed to focus the control")
		}
	}
}

func TestComputerObservationQueryKeepsMatchingRow(t *testing.T) {
	const snapshot = `{"truncated":true,"elements":[
		{"elementID":"table","role":"AXTable"},
		{"elementID":"row-a","parentIndex":0,"role":"AXRow","label":"Sam"},
		{"elementID":"code-a","parentIndex":1,"role":"AXCell","value":"E-101"},
		{"elementID":"edit-a","parentIndex":1,"role":"AXButton","label":"Edit","actions":["press"]},
		{"elementID":"code-b","parentIndex":5,"role":"AXCell","value":"E-102"},
		{"elementID":"row-b","parentIndex":0,"role":"AXRow","label":"Sam"},
		{"elementID":"edit-b","parentIndex":5,"role":"AXButton","label":"Edit","actions":["press"]},
		{"elementID":"private","parentIndex":0,"role":"AXTextField","secure":true,"value":"E-103"}
	]}`
	view := func(query string, canRead bool) string {
		return ModelResultContent(ComputerObserve, true, `{"ok":true,"query":"`+query+`","observation":`+snapshot+`}`, "turn", "call", canRead)
	}
	for _, canRead := range []bool{true, false} {
		out := view("e-102", canRead)
		for _, want := range []string{`"truncated":true`, "#0 AXTable", `└─ #5 AXRow "Sam"`, "   ├─ #4 AXCell", `"value":"E-102"`, `   └─ #6 AXButton "Edit"`, `"elementID":"edit-b"`, `"actions":["press"]`} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q in matching row: %s", want, out)
			}
		}
		if strings.Count(out, `"match":true`) != 1 || strings.Count(out, "\t{") != 4 || strings.Contains(out, "edit-a") {
			t.Fatalf("query mixed up repeated rows: %s", out)
		}
		if hidden := view("E-103", canRead); !strings.Contains(hidden, "0 matches") || strings.Contains(hidden, "\t{") {
			t.Fatalf("secure value matched: %s", hidden)
		}
	}
	for _, query := range []string{"AXBUTTON", "ediT"} {
		out := view(query, true)
		if strings.Count(out, `"match":true`) != 2 || !strings.Contains(out, "E-101") || !strings.Contains(out, "E-102") {
			t.Fatalf("missing disambiguating cells for %q: %s", query, out)
		}
	}
}

func TestComputerObservationQueryKeepsOnlyMatchingListItem(t *testing.T) {
	const raw = `{"ok":true,"query":"Support","observation":{"elements":[
		{"elementID":"people","role":"AXList"},
		{"elementID":"first","role":"AXGroup","parentIndex":0},
		{"elementID":"name-a","role":"AXStaticText","parentIndex":1,"label":"Sam"},
		{"elementID":"team-a","role":"AXStaticText","parentIndex":1,"description":"Customer support"},
		{"elementID":"second","role":"AXGroup","parentIndex":0},
		{"elementID":"name-b","role":"AXStaticText","parentIndex":4,"label":"Sam"}
	]}}`
	out := ModelResultContent(ComputerObserve, true, raw, "turn", "call", true)
	if !strings.Contains(out, "└─ #1 AXGroup") || !strings.Contains(out, `"elementID":"name-a"`) ||
		!strings.Contains(out, `"elementID":"team-a"`) || strings.Contains(out, "name-b") || strings.Contains(out, "second") {
		t.Fatalf("wrong list item context: %s", out)
	}
}

func TestDeclaredToolTextIsOptInAndFailureStatusSurvives(t *testing.T) {
	raw := `{"ok":false,"exitCode":7,"stdout":"line one\nline two\n","stderr":"error\n"}`
	spec := builtinModelOutput(CommandRun)
	if got := ModelResultContent(CommandRun, false, raw, "t", "c", true, OutputPresentation{Spec: spec}); got != raw {
		t.Fatal("default-off changed result")
	}
	out := ModelResultContent(CommandRun, false, raw, "t", "c", true, OutputPresentation{Enabled: true, Spec: spec})
	for _, want := range []string{`"exitCode":7`, `"ok":false`, "line one\nline two\n", `"/stdout"`, `"/stderr"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q: %s", want, out)
		}
	}
	if got := ModelResultContent(CommandRun, false, raw, "t", "c", true, OutputPresentation{Enabled: true}); got != raw {
		t.Fatal("inferred a spec on legacy history")
	}
	invalid := &modeloutput.Spec{Version: 1, TextFields: []modeloutput.TextField{{Path: "/missing"}}}
	out = ModelResultContent(CommandRun, false, raw, "t", "c", true, OutputPresentation{Enabled: true, Spec: invalid})
	if !strings.HasPrefix(out, raw) || !strings.Contains(out, "Presentation unavailable") {
		t.Fatal("invalid declaration lost action output")
	}
}

func TestCommandProcessOutputTextKeepsStreamsOffsetsAndReadback(t *testing.T) {
	for _, name := range []string{CommandRun, CommandSession} {
		t.Run(name, func(t *testing.T) {
			payload := map[string]any{
				"ok": true, "processID": "process-1", "status": "exited", "exitCode": 7,
				"nextOffset": 42, "hasMore": false,
				"output": []BackgroundProcessOutputChunk{
					{Offset: 0, Stream: "stdout", Content: "line one\n第二行\n"},
					{Offset: 23, Stream: "stderr", Content: "test failed\nreason\n"},
				},
			}
			raw := jsonString(payload)
			spec := builtinModelOutput(name)
			out := ModelResultContent(name, true, raw, "turn", "call", true, OutputPresentation{Enabled: true, Spec: spec})
			for _, want := range []string{`"processID":"process-1"`, `"exitCode":7`, `"offset":23`, `"stream":"stderr"`, `"nextOffset":42`, `"hasMore":false`, `"/output/0/content"`, `"/output/1/content"`, "line one\n第二行\n", "test failed\nreason\n"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing process output or metadata %q: %s", want, out)
				}
			}
			if got := ModelResultContent(name, true, raw, "turn", "call", true, OutputPresentation{Enabled: false, Spec: spec}); got != raw {
				t.Fatal("disabled text expansion changed canonical JSON")
			}
			payload["output"] = []BackgroundProcessOutputChunk{{Stream: "stdout", Content: strings.Repeat("long log line\n", modelResultMaxChars)}}
			out = ModelResultContent(name, true, jsonString(payload), "turn", "call", true, OutputPresentation{Enabled: true, Spec: spec})
			if utf8.RuneCountInString(out) > modelResultMaxChars || !strings.Contains(out, `"result_ref"`) || !strings.Contains(out, `"exitCode":7`) || !strings.Contains(out, `"processID":"process-1"`) || !strings.Contains(out, `"nextOffset":42`) {
				t.Fatal("large process output lost budget, status, cursor or readback")
			}
			for _, empty := range []string{`{"ok":true,"output":[]}`, `{"ok":true,"processes":[]}`, `{"ok":false,"reason":"process_not_found"}`} {
				if got := ModelResultContent(name, true, empty, "turn", "call", true, OutputPresentation{Enabled: true, Spec: spec}); got != empty {
					t.Fatalf("optional log fields broke a non-log response: %s", got)
				}
			}
		})
	}
}

func TestSearchPresentationPreservesCanonicalPathsAndNumberedSource(t *testing.T) {
	raw := `{"matches":[{"path":"a.go","line":8,"lineStart":7,"lineEnd":9,"text":"target","excerpt":"before\ntarget\nafter"}]}`
	out := ModelResultContent(FileSearch, true, raw, "t", "c", true, OutputPresentation{Enabled: true, Spec: builtinModelOutput(FileSearch)})
	if !strings.Contains(out, "7: before\n8: target\n9: after") || !strings.Contains(out, `"/matches/0/excerpt"`) || strings.Count(out, "target") != 1 {
		t.Fatalf("bad numbered projection: %s", out)
	}
}

func TestTextProjectionBudgetPreservesWholeBoardsAndReadback(t *testing.T) {
	board := strings.Repeat("1 . . . . .\n", 3000)
	raw, _ := json.Marshal(map[string]any{"board": board, "stateVersion": 14, "ok": true})
	spec := &modeloutput.Spec{Version: 1, TextFields: []modeloutput.TextField{{Path: "/board", Overflow: "whole"}}}
	view := ModelResultContent("widget_invoke", true, string(raw), "turn", "call", true, OutputPresentation{Enabled: true, Spec: spec})
	if utf8.RuneCountInString(view) > modelResultMaxChars || strings.Contains(view, "1 . .") || !strings.Contains(view, `"result_ref"`) || !strings.Contains(view, `"stateVersion":14`) {
		t.Fatalf("bad bounded board: %s", view)
	}
	unbounded := ModelResultContent("widget_invoke", true, string(raw), "turn", "call", false, OutputPresentation{Enabled: true, Spec: spec})
	if !strings.Contains(unbounded, board) {
		t.Fatal("truncated a result without readback")
	}
}

func TestMCPPresentationRetainsOriginalEnvelopeAndExtraText(t *testing.T) {
	raw := json.RawMessage(`{"content":[{"type":"text","text":"{\"x\":1}"},{"type":"text","text":"Additional evidence\n"}],"structuredContent":{"x":1}}`)
	r := pluginMCPToolResult(Call{Name: "mcp_example", CallID: "c"}, raw)
	if string(r.MCPResult) != string(raw) {
		t.Fatal("MCP envelope not preserved")
	}
	view := ModelResultContent(r.Name, r.Ok, r.Content, "t", "c", true, OutputPresentation{Enabled: true, MCPResult: r.MCPResult})
	if strings.Count(view, `"x":1`) != 1 || !strings.Contains(view, "Additional evidence\n") {
		t.Fatalf("lost or duplicated MCP text: %s", view)
	}
	self := json.RawMessage(`{"content":[{"type":"text","text":"expanded"}],"structuredContent":{"text":"a\nb"},"_meta":{"pudding":{"canonical":{"text":"a\nb"},"modelOutput":{"version":1,"textFields":[{"path":"/text"}]}}}}`)
	r = pluginMCPToolResult(Call{Name: "widget_invoke"}, self)
	if r.Content != `{"text":"a\nb"}` || r.ModelOutput == nil || string(r.MCPResult) != string(self) {
		t.Fatal("self MCP canonical/spec lost")
	}
}

func TestPresentationFailureAndMetadataStayWithinBudget(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"ok": false, "exitCode": 7, "stateVersion": 42, "body": strings.Repeat("x", modelResultMaxChars-60)})
	invalid := &modeloutput.Spec{Version: 1, TextFields: []modeloutput.TextField{{Path: "/missing"}}}
	out := ModelResultContent("example", false, string(raw), "t", "c", true, OutputPresentation{Enabled: true, Spec: invalid})
	for _, want := range []string{`"exitCode":7`, `"ok":false`, `"stateVersion":42`, "Presentation unavailable", "result_ref"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if utf8.RuneCountInString(out) > modelResultMaxChars {
		t.Fatal("diagnostic exceeded budget")
	}
	root, _ := json.Marshal(strings.Repeat("long line\n", 3000))
	spec := &modeloutput.Spec{Version: 1, TextFields: []modeloutput.TextField{{Path: ""}}}
	out = ModelResultContent("example", true, string(root), "t", "c", true, OutputPresentation{Enabled: true, Spec: spec})
	if utf8.RuneCountInString(out) > modelResultMaxChars || !strings.Contains(out, `"value":{"$text_ref"`) || !strings.Contains(out, `| "" ---`) {
		t.Fatal("root text lost its reference or exceeded budget")
	}
}

func TestCommandPreviewPreservesTailAcrossOutputChunks(t *testing.T) {
	var output backgroundProcessOutputBuffer
	for i := 0; i < 239; i++ {
		output.Append("stdout", []byte("INFO "+strings.Repeat("字\\\"", 80)+"\n"))
	}
	output.Append("stderr", []byte("--- FAIL: TestTail (0.00s)\nlast failure detail\n"))
	chunks, next, _, _ := output.Read(0, backgroundProcessPollMax)
	payload := map[string]any{"ok": true, "processID": "process-1", "running": false, "exitCode": 1, "output": chunks, "nextOffset": next, "tailOffset": next, "hasMore": false}
	canonical := jsonString(payload)
	for _, name := range []string{CommandRun, CommandSession} {
		for _, expanded := range []bool{false, true} {
			view := ModelResultContent(name, true, canonical, "turn", "call", true, OutputPresentation{Enabled: expanded, Spec: builtinModelOutput(name)})
			for _, want := range []string{"TestTail", "last failure detail", `"exitCode":1`, `"tailOffset":`, `"nextOffset":`, `"result_ref":`, "stderr"} {
				if !strings.Contains(view, want) {
					t.Fatalf("%s expanded=%v missing %s: %s", name, expanded, want, view)
				}
			}
			if utf8.RuneCountInString(view) > modelResultMaxChars {
				t.Fatal("preview exceeded budget")
			}
			if !expanded && !json.Valid([]byte(view)) {
				t.Fatal("JSON preview is invalid")
			}
		}
	}
	if jsonString(payload) != canonical {
		t.Fatal("preview mutated original output")
	}
	full := ModelResultContent(CommandSession, true, canonical, "turn", "call", false, OutputPresentation{Enabled: true, Spec: builtinModelOutput(CommandSession)})
	if strings.Contains(full, "text omitted") || !strings.Contains(full, "/output/239/content") {
		t.Fatal("result without readback was shortened")
	}
}

func TestCompletedPollPreviewKeepsStreamsAndFailureMetadata(t *testing.T) {
	payload := map[string]any{"ok": true, "processID": "process-1", "running": false, "exitCode": 1, "stdout": strings.Repeat("ordinary log\n", 3000) + "--- FAIL: TestValue (0.00s)\n", "stderr": "linker detail\n", "tailOffset": 123456, "nextOffset": 65536, "hasMore": true, "testFailures": []map[string]any{{"name": "TestValue", "message": "actual mismatch", "excerpt": strings.Repeat("assertion detail\n", 2000)}}}
	for _, expanded := range []bool{false, true} {
		view := ModelResultContent(CommandSession, true, jsonString(payload), "turn", "poll", true, OutputPresentation{Enabled: expanded, Spec: builtinModelOutput(CommandSession)})
		for _, want := range []string{"--- FAIL: TestValue", "linker detail", "actual mismatch", `"tailOffset":123456`, `"hasMore":true`} {
			if !strings.Contains(view, want) {
				t.Fatalf("missing %s: %s", want, view)
			}
		}
		if utf8.RuneCountInString(view) > modelResultMaxChars {
			t.Fatal("completed preview exceeded budget")
		}
	}
}

func TestCompletedPollPreviewKeepsRequestedPage(t *testing.T) {
	log := "first capture line\n" + strings.Repeat("x", 20000-len("first capture line\n")) + "requested middle line\n" + strings.Repeat("y", 22000) + "last capture line\n"
	process := &backgroundProcess{id: "paged", foreground: &foregroundCommand{}, finalResult: &Result{Content: jsonString(map[string]any{"stdout": log, "stderr": "", "exitCode": 7})}}
	process.output.Append("stdout", []byte(log))
	for _, offset := range []int64{0, 20000, int64(len(log))} {
		payload := process.pollPayload(offset, 2048, 0)
		canonical := jsonString(payload)
		for _, expanded := range []bool{false, true} {
			view := ModelResultContent(CommandSession, true, canonical, "turn", "poll", true, OutputPresentation{Enabled: expanded, Spec: builtinModelOutput(CommandSession)})
			for _, key := range []string{"nextOffset", "tailOffset", "hasMore", "exitCode"} {
				if !strings.Contains(view, `"`+key+`":`+jsonString(payload[key])) {
					t.Fatalf("offset=%d: lost %s", offset, key)
				}
			}
			if offset == 0 {
				if !strings.Contains(view, "first capture line") || !strings.Contains(view, "last capture line") {
					t.Fatal("initial poll lost completion summary")
				}
			} else {
				if strings.Contains(view, "first capture line") || strings.Contains(view, "last capture line") {
					t.Fatalf("offset=%d: replayed full capture instead of requested page", offset)
				}
				if offset == 20000 && !strings.Contains(view, "requested middle line") {
					t.Fatal("missing requested middle page")
				}
			}
			if utf8.RuneCountInString(view) > modelResultMaxChars {
				t.Fatal("page preview exceeded budget")
			}
			// The direct command adapter still needs the final captured streams.
			commandView := ModelResultContent(CommandRun, true, canonical, "turn", "run", true, OutputPresentation{Enabled: expanded, Spec: builtinModelOutput(CommandRun)})
			if !strings.Contains(commandView, "first capture line") || !strings.Contains(commandView, "last capture line") {
				t.Fatal("direct command result lost completion summary")
			}
		}
		if payload["stdout"] != log || jsonString(payload) != canonical {
			t.Fatal("model preview changed the canonical completion result")
		}
	}
}
