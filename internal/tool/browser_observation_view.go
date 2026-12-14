package tool

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/modeloutput"
)

// Strip display icons before measuring or formatting the model view. Only
// touch tab snapshots, never similarly named fields in page or action data.
func modelBrowserTabMetadata(content string) string {
	if !strings.Contains(content, `"faviconURL"`) {
		return content
	}
	root, err := modeloutput.Decode(content)
	if err != nil {
		return content
	}
	result, _ := root.(map[string]any)
	changed := false
	stripIcon := func(value any) {
		tab, _ := value.(map[string]any)
		if _, ok := tab["faviconURL"]; ok {
			delete(tab, "faviconURL")
			changed = true
		}
	}
	stripIcon(result["tab"])
	for _, key := range []string{"action", "observation"} {
		child, _ := result[key].(map[string]any)
		stripIcon(child["tab"])
	}
	tabs, _ := result["tabs"].([]any)
	for _, tab := range tabs {
		stripIcon(tab)
	}
	if !changed {
		return content
	}
	return jsonString(result)
}

// Show viewport text unescaped, keeping the scroll outcome and a cursor that
// observe can continue without moving the page a second time.
func modelBrowserScroll(content string, ref ResultReference, canRead bool) (string, bool) {
	var envelope map[string]any
	if json.Unmarshal([]byte(content), &envelope) != nil {
		return "", false
	}
	action, _ := envelope["action"].(map[string]any)
	result, _ := action["result"].(map[string]any)
	text, ok := result["text"].(string)
	if !ok {
		return "", false
	}
	delete(result, "text")
	const label = "\nViewport text:\n"
	full := jsonString(envelope) + label + text
	if !canRead || utf8.RuneCountInString(full) <= modelResultMaxChars {
		return full, true
	}
	envelope["result_ref"] = ref
	envelope["preview_only"] = true
	result["truncated"] = true
	result["nextTextOffset"] = modelResultMaxChars // reserve the cursor width
	budget := modelResultMaxChars - utf8.RuneCountInString(jsonString(envelope)+label)
	if budget <= 0 {
		return "", false
	}
	result["nextTextOffset"] = budget
	return jsonString(envelope) + label + string([]rune(text)[:budget]), true
}

// Render the current page of controls together with their DOM context. The
// canonical observation keeps the original elements, including CSS selectors.
func modelBrowserObservation(content string, ref ResultReference, canRead bool) (string, bool) {
	var envelope, observation map[string]json.RawMessage
	var tree []browser.ControlTreeNode
	var elements []map[string]any
	var text string
	if json.Unmarshal([]byte(content), &envelope) != nil ||
		json.Unmarshal(envelope["observation"], &observation) != nil ||
		json.Unmarshal(observation["elements"], &elements) != nil ||
		json.Unmarshal(observation["text"], &text) != nil {
		return "", false
	}
	if observation["table"] != nil {
		return modelBrowserTable(envelope, observation, ref, canRead)
	}
	var textOffset int
	paged := observation["nextTextOffset"] != nil && json.Unmarshal(observation["textOffset"], &textOffset) == nil
	// Articles may have no controls. Give them the same contiguous text preview
	// and cursor as structured pages, but leave historical flat results alone.
	if len(elements) > 0 || !paged {
		if json.Unmarshal(observation["controlTree"], &tree) != nil || len(tree) == 0 {
			return "", false
		}
	}
	byIndex := make(map[int]map[string]any, len(elements))
	indices := make([]int, 0, len(elements))
	for _, e := range elements {
		i, ok := e["index"].(float64)
		if !ok {
			return "", false
		}
		indices = append(indices, int(i))
		byIndex[int(i)] = e
	}
	lines := make([]string, 0, len(tree))
	short := make([]string, 0, len(tree))
	// Keep the existing preview threshold and history formatting for ordinary
	// observations. Filtered reads need only one copy of a ref used as a selector.
	filtered := observation["include"] != nil || observation["query"] != nil
	var firstLabel string
	previousDepth := -1
	for _, node := range tree {
		if node.Depth < 0 || node.Depth > previousDepth+1 {
			return "", false
		}
		previousDepth = node.Depth
		line := strings.Repeat("  ", node.Depth)
		role, name := node.Role, node.Name
		var attributes map[string]any
		if node.ElementIndex != nil {
			i := *node.ElementIndex
			attributes = byIndex[i]
			if attributes == nil {
				return "", false
			}
			delete(byIndex, i)
			line += "#" + strconv.Itoa(i) + " "
			if role == "" {
				role = browserString(attributes, "role", "tag")
			}
			if name == "" {
				name = browserString(attributes, "accessibleName", "ariaLabel", "text")
			}
		}
		line += strings.Join(strings.Fields(role), " ")
		if name != "" {
			line += " " + strconv.Quote(name)
		}
		if attributes == nil {
			lines = append(lines, line)
			short = append(short, line)
			continue
		}
		if *node.ElementIndex == indices[0] {
			firstLabel = strings.TrimSpace(line)
		}
		delete(attributes, "index")
		for _, key := range []string{"tag", "role"} {
			if attributes[key] == role {
				delete(attributes, key)
			}
		}
		for _, key := range []string{"accessibleName", "ariaLabel", "text"} {
			if attributes[key] == name {
				delete(attributes, key)
			}
		}
		if ref := browserString(attributes, "ref"); filtered && ref != "" && attributes["selector"] == ref {
			delete(attributes, "selector")
		}
		lines = append(lines, line+"\t"+jsonString(attributes))
		// On large pages prioritize usable refs and form state over geometry,
		// positional selectors and full option/file lists (all in result_ref).
		if browserString(attributes, "ref") != "" {
			delete(attributes, "selector")
		}
		delete(attributes, "bounds")
		delete(attributes, "files")
		if options, ok := attributes["options"].([]any); ok && attributes["optionOffset"] == nil {
			// The scalar value only describes the first selection. Retain the
			// other selected values and their labels even in a compact view.
			// Explicit option pages must also keep the unselected choices.
			selected := options[:0]
			for _, option := range options {
				if item, ok := option.(map[string]any); ok && item["selected"] == true {
					selected = append(selected, option)
				}
			}
			attributes["options"] = selected
		}
		short = append(short, line+"\t"+jsonString(attributes))
	}
	if len(byIndex) != 0 {
		return "", false
	}
	for _, key := range []string{"elements", "controlTree", "text"} {
		delete(observation, key)
	}
	if canRead {
		envelope["result_ref"] = resultJSON(ref)
	}
	controls := ""
	if len(tree) > 0 {
		controls = "\nControls:\n"
	}
	pageText := "\nPage text:\n"
	if string(observation["wholeBlock"]) == "true" {
		pageText = "\nMatching blocks:\n"
	} else if observation["query"] != nil {
		pageText = "\nExcerpts [source offset]:\n"
	}
	switch string(observation["include"]) {
	case `"controls"`:
		pageText = ""
		for _, key := range []string{"textMode", "textOffset", "nextTextOffset", "textChars", "truncated"} {
			delete(observation, key)
		}
	case `"text"`:
		for _, key := range []string{"totalElements", "nextOffset", "scrollContainers", "observationID", "coordinateSpace"} {
			delete(observation, key)
		}
	}
	makeHeader := func() string {
		envelope["observation"] = resultJSON(observation)
		return jsonString(envelope) + controls
	}
	header := makeHeader()
	full := header + strings.Join(lines, "\n") + pageText + text
	if !canRead || utf8.RuneCountInString(full) <= modelResultMaxChars {
		return full, true
	}
	envelope["preview_only"] = resultJSON(true)
	header = makeHeader()
	const notice = "\nPreview: read the original observation with result_ref for full details."
	body := []rune(text)
	available := modelResultMaxChars - utf8.RuneCountInString(pageText+notice)
	if len(indices) > 0 {
		last := indices[len(indices)-1]
		available -= max(0, len(strconv.Itoa(last))-len(observation["nextOffset"]))
	}
	if paged {
		// The original page may end in null but the preview needs a numeric cursor.
		available -= max(0, len(strconv.Itoa(textOffset+len(body)))-len(observation["nextTextOffset"]))
	}
	headerSize := utf8.RuneCountInString(header)
	if headerSize >= available || (len(indices) > 0 && headerSize > available/2) {
		// Large frame lists and URLs can exhaust the entire preview. Keep
		// the current target and cursors, with the full lists in result_ref.
		for _, key := range []string{"frames", "windows", "unavailableFrames", "scrollContainers", "url", "title"} {
			delete(observation, key)
		}
		var tab struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(observation["tab"], &tab) == nil {
			observation["tab"] = resultJSON(tab)
		}
		header = makeHeader()
	}
	budget := available - utf8.RuneCountInString(header)
	if budget <= 0 {
		return "", false
	}
	treeBudget := max(budget/2, budget-len(body))
	preview, next := browserControlPreview(tree, indices, short, treeBudget)
	if next != nil && *next == indices[0] {
		// A single oversized URL or option list must not stall pagination.
		// Keep its ref and selection count, with details in result_ref.
		entry := map[string]any{"ref": elements[0]["ref"]}
		for _, key := range []string{"optionCount", "optionOffset", "nextOptionOffset"} {
			if value, ok := elements[0][key]; ok {
				entry[key] = value
			}
		}
		if options, ok := elements[0]["options"].([]any); ok && elements[0]["optionOffset"] == nil {
			entry["selectedCount"] = len(options)
		}
		preview = firstLabel + "\t" + jsonString(entry)
		next = nil
		if len(indices) > 1 {
			next = &indices[1]
		}
	}
	budget -= utf8.RuneCountInString(preview)
	if budget < 0 {
		return "", false
	}
	if next != nil {
		observation["nextOffset"] = resultJSON(*next)
	}
	if paged && len(body) > budget {
		// Resume at the first character the model did not see. Keep the stored
		// observation's full page and its original cursor intact for readback.
		observation["nextTextOffset"] = resultJSON(textOffset + budget)
		observation["truncated"] = resultJSON(true)
	}
	return makeHeader() + preview + pageText + string(body[:min(len(body), budget)]) + notice, true
}

// Page the model view at a whole-row boundary. The stored result still has
// the original page, including any rows deferred by the preview budget.
func modelBrowserTable(envelope, observation map[string]json.RawMessage, ref ResultReference, canRead bool) (string, bool) {
	for _, key := range []string{"text", "textChars", "textOffset", "textMode", "nextTextOffset", "truncated", "elements", "totalElements", "scrollContainers", "observationID", "coordinateSpace"} {
		delete(observation, key)
	}
	if canRead {
		envelope["result_ref"] = resultJSON(ref)
	}
	render := func() string {
		envelope["observation"] = resultJSON(observation)
		return jsonString(envelope)
	}
	full := render()
	if !canRead || utf8.RuneCountInString(full) <= modelResultMaxChars {
		return full, true
	}
	var table browser.ObservedTable
	if json.Unmarshal(observation["table"], &table) != nil {
		return "", false
	}
	rows := table.Rows
	table.Rows = rows[:0]
	envelope["preview_only"] = resultJSON(true)
	observation["table"] = resultJSON(table)
	observation["nextOffset"] = resultJSON(table.TotalRows)
	budget := modelResultMaxChars - utf8.RuneCountInString(render())
	for i, row := range rows {
		budget -= utf8.RuneCountInString(jsonString(row)) + 1
		if budget < 0 {
			break
		}
		table.Rows = rows[:i+1]
	}
	if len(table.Rows) == 0 {
		// One oversize row needs the standard preview with a readback ref.
		return "", false
	}
	observation["table"] = resultJSON(table)
	observation["nextOffset"] = resultJSON(table.Offset + len(table.Rows))
	return render(), true
}

// The desktop pages by absolute element index, while the tree groups related
// controls and can display them out of index order. Charge each group heading
// to its earliest control, then include exactly the prefix that fits.
func browserControlPreview(tree []browser.ControlTreeNode, indices []int, lines []string, budget int) (string, *int) {
	joined := strings.Join(lines, "\n")
	if utf8.RuneCountInString(joined) <= budget {
		return joined, nil
	}
	owner := make([]int, len(tree))
	var ancestors []int
	for i, node := range tree {
		ancestors = ancestors[:node.Depth]
		owner[i] = -1
		if node.ElementIndex != nil {
			owner[i] = *node.ElementIndex
			for _, parent := range ancestors {
				if tree[parent].ElementIndex == nil && (owner[parent] < 0 || owner[parent] > owner[i]) {
					owner[parent] = owner[i]
				}
			}
		}
		ancestors = append(ancestors, i)
	}
	cost := make(map[int]int, len(indices))
	for i, line := range lines {
		cost[owner[i]] += utf8.RuneCountInString(line) + 1
	}
	budget++ // No leading newline on the first line.
	for _, index := range indices {
		if cost[index] <= budget {
			budget -= cost[index]
			continue
		}
		kept := lines[:0]
		for j, line := range lines {
			if owner[j] >= 0 && owner[j] < index {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n"), &index
	}
	return joined, nil
}

func browserString(fields map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := fields[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
