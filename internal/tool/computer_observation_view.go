package tool

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/teatak/pudding-core/internal/computer"
)

// Compact only the model view. Keep original order so offsets line up with
// /result/apps in the saved inventory, including instances and exact paths.
func modelComputerApps(content string, ref ResultReference) (string, bool) {
	var inventory struct {
		Result computer.AppList `json:"result"`
	}
	if json.Unmarshal([]byte(content), &inventory) != nil || inventory.Result.Apps == nil {
		return "", false
	}
	apps := inventory.Result.Apps
	rows := make([]json.RawMessage, 0, len(apps))
	view := map[string]any{
		"ok": true, "preview_only": true, "result_ref": ref, "total_apps": len(apps), "apps": rows,
		"format": "[name, appID, ...flags]. Use list_apps with query for exact instances, or builtin_history_get_message with result_ref, field=/result/apps and unit=items for the full snapshot.",
	}
	view["shown_apps"] = len(apps)
	remaining := ModelPreviewBytes - len(jsonString(view))
	for _, app := range apps {
		fields := []string{app.Name, app.AppID}
		if app.Running {
			fields = append(fields, "running")
		}
		if app.Active {
			fields = append(fields, "active")
		}
		if !app.Controllable {
			fields = append(fields, "controllable=false")
		}
		row := resultJSON(fields)
		remaining -= len(row) + 1
		if remaining < 0 {
			break
		}
		rows = append(rows, row)
	}
	view["apps"], view["shown_apps"] = rows, len(rows)
	return jsonString(view), true
}

type computerControlRow struct {
	line     string
	parent   int // original slot, or -1 at a root
	children []int
	cost     int
	match    bool
	shown    bool
}

// Repeated focus labels in a long batch can crowd out both the failure and
// the AX tree. Preserve every step's evidence and the final focus for typing.
func compactComputerActions(envelope map[string]json.RawMessage, ref ResultReference) {
	var batch map[string]json.RawMessage
	var actions []map[string]json.RawMessage
	if len(envelope["result"]) <= ModelPreviewBytes/2 || json.Unmarshal(envelope["result"], &batch) != nil ||
		len(batch["actions"]) <= ModelPreviewBytes/2 || json.Unmarshal(batch["actions"], &actions) != nil {
		return
	}
	for i, action := range actions {
		for key := range action {
			switch key {
			case "type", "delivery", "effectVerified", "pointerProgress":
				continue
			case "focusAfter":
				if i == len(actions)-1 {
					continue
				}
			}
			delete(action, key)
		}
	}
	batch["actions"] = resultJSON(actions)
	envelope["result"] = resultJSON(batch)
	envelope["preview_only"] = resultJSON(true)
	envelope["result_ref"] = resultJSON(ref)
}

// Keep the observation and capture metadata, including independent channel errors.
func modelComputerObservation(content string, ref ResultReference, canRead bool) (string, bool) {
	var envelope, observation map[string]json.RawMessage
	var elements []computer.Element
	var query string
	if json.Unmarshal([]byte(content), &envelope) != nil {
		return "", false
	}
	if canRead {
		compactComputerActions(envelope, ref)
		if envelope["observation"] == nil && envelope["preview_only"] != nil {
			return jsonString(envelope), true
		}
	}
	if json.Unmarshal(envelope["observation"], &observation) != nil ||
		json.Unmarshal(observation["elements"], &elements) != nil ||
		(envelope["query"] != nil && json.Unmarshal(envelope["query"], &query) != nil) {
		return "", false
	}
	query = strings.ToLower(query)
	delete(observation, "elements")
	envelope["observation"] = resultJSON(observation)
	if canRead {
		envelope["result_ref"] = resultJSON(ref)
	}

	// The native helper can place an editor before its parent. Resolve the links
	// against the original slots before walking the forest in display order.
	rows := make([]computerControlRow, len(elements))
	var roots, focused, matches []int
	var focusLabels []string
	for i, element := range elements {
		row := &rows[i]
		if p := element.ParentIndex; p != nil && *p >= 0 && *p < len(elements) && *p != i {
			row.parent = *p
			rows[*p].children = append(rows[*p].children, i)
		} else {
			row.parent = -1
			roots = append(roots, i)
		}
		index := i
		if element.Index != nil {
			index = *element.Index
		}
		row.match = query != "" && computerControlMatches(element, query)
		if row.match {
			matches = append(matches, i)
		}
		row.line = computerControlLine("#"+strconv.Itoa(index), element, row.match)
		if element.Focused != nil && *element.Focused {
			focused = append(focused, i)
			summary, _, _ := strings.Cut(row.line, "\t")
			focusLabels = append(focusLabels, summary+" elementID="+strconv.Quote(element.ElementID))
		}
	}
	focus := "not reported"
	if len(focusLabels) > 0 {
		focus = strings.Join(focusLabels, ", ")
	}
	scope := strconv.Itoa(len(elements))
	if query != "" {
		scope = fmt.Sprintf("%d matches in %d observed, with context", len(matches), len(elements))
	}
	header := fmt.Sprintf("%s\nFocused: %s\nControls (%s), frame=[x,y,width,height]:", jsonString(envelope), focus, scope)

	// Count UTF-8 bytes, including branch glyphs. The widest ancestor
	// prefix is "│  ". A last sibling uses fewer bytes, never more.
	visited := 0
	var measure func(int, int)
	measure = func(i, depth int) {
		visited++
		rows[i].cost = 1 + len(rows[i].line)
		if depth > 0 {
			rows[i].cost += len("├─ ") + (depth-1)*len("│  ")
		}
		rows[i].shown = query == ""
		for _, child := range rows[i].children {
			measure(child, depth+1)
		}
	}
	for _, root := range roots {
		measure(root, 0)
	}
	if visited != len(elements) {
		return "", false
	}
	if query != "" {
		selectComputerMatches(rows, elements, matches)
	}
	footer := ""
	if canRead {
		var ok bool
		footer, ok = fitComputerControls(rows, elements, focused, matches, ModelPreviewBytes-len(header))
		if !ok {
			return "", false
		}
	}
	var out strings.Builder
	out.WriteString(header)
	var write func(int, string, string)
	write = func(i int, branch, indent string) {
		out.WriteByte('\n')
		out.WriteString(branch)
		out.WriteString(rows[i].line)
		children := slices.DeleteFunc(rows[i].children, func(child int) bool { return !rows[child].shown })
		for offset, child := range children {
			if offset == len(children)-1 {
				write(child, indent+"└─ ", indent+"   ")
			} else {
				write(child, indent+"├─ ", indent+"│  ")
			}
		}
	}
	for _, root := range roots {
		if rows[root].shown {
			write(root, "", "")
		}
	}
	out.WriteString(footer)
	return out.String(), true
}

func computerControlMatches(e computer.Element, query string) bool {
	for _, field := range []*string{e.Role, e.Subrole, e.Label, e.Description} {
		if field != nil && strings.Contains(strings.ToLower(*field), query) {
			return true
		}
	}
	return !e.Secure && e.Value != nil && strings.Contains(strings.ToLower(*e.Value), query)
}

// Include the enclosing path and the nearest row's other cells and actions.
// A name in one cell is often distinguished by an ID in another.
func selectComputerMatches(rows []computerControlRow, elements []computer.Element, matches []int) {
	var includeRow func(int)
	includeRow = func(i int) {
		rows[i].shown = true
		for _, child := range rows[i].children {
			includeRow(child)
		}
	}
	for _, hit := range matches {
		expanded := false
		for i := hit; i >= 0 && !rows[i].shown; i = rows[i].parent {
			rows[i].shown = true
			if !expanded && computerRowOrListItem(elements, i, rows[i].parent) {
				includeRow(i)
				expanded = true
			}
		}
	}
}

func computerRowOrListItem(elements []computer.Element, i, parent int) bool {
	role := elements[i].Role
	if role == nil {
		return false
	}
	// Some renderers expose each list item as an immediate group of AXList.
	return *role == "AXRow" || *role == "AXListItem" ||
		(*role == "AXGroup" && parent >= 0 && elements[parent].Role != nil && *elements[parent].Role == "AXList")
}

func fitComputerControls(rows []computerControlRow, elements []computer.Element, focused, matches []int, budget int) (string, bool) {
	total := 0
	count := 0
	for _, row := range rows {
		if row.shown {
			total += row.cost
			count++
		}
	}
	if total <= budget {
		return "", true
	}
	// Preserve the branch and index for layout-only groups. Their geometry and
	// ID are still available in the original observation via result_ref.
	for i, row := range rows {
		if row.shown && !row.match && plainComputerGroup(elements[i]) {
			summary, details, _ := strings.Cut(row.line, "\t")
			saved := len(details) - len("{}")
			rows[i].line = summary + "\t{}"
			rows[i].cost -= saved
			total -= saved
		}
	}
	if total <= budget {
		return "", true
	}
	const omission = "\n%d controls omitted. Narrow query for live targets or use builtin_history_get_message with result_ref, field=/observation/elements, unit=items for the saved controls."
	budget -= len(fmt.Sprintf(omission, count))
	if budget < 0 {
		return "", false
	}
	// Only include a control when its entire observed ancestry also fits.
	kept := make([]bool, len(rows))
	keep := func(i int) {
		needed := 0
		var path []int
		for ; i >= 0 && !kept[i]; i = rows[i].parent {
			needed += rows[i].cost
			if needed > budget {
				return
			}
			path = append(path, i)
		}
		for _, node := range path {
			kept[node] = true
		}
		budget -= needed
		count -= len(path)
	}
	if len(matches) > 0 {
		for _, i := range matches {
			keep(i)
		}
	} else {
		for _, i := range focused {
			keep(i)
		}
		for i, e := range elements {
			if e.Role == nil || e.Secure || (e.Enabled != nil && !*e.Enabled) {
				continue
			}
			switch *e.Role {
			case "AXTextField", "AXTextArea", "AXComboBox":
				if slices.Contains(e.Actions, computer.ActionSetValue) || slices.Contains(e.Actions, computer.ActionPaste) || slices.Contains(e.Actions, computer.ActionInsertText) {
					keep(i)
				}
			}
		}
	}
	// Reserve the remaining space for selected and actionable controls
	// before filling it with static layout. Keep the original drawing order.
	for i, e := range elements {
		if rows[i].shown && ((e.Selected != nil && *e.Selected) ||
			(len(e.Actions) > 0 && !e.Secure && (e.Enabled == nil || *e.Enabled))) {
			keep(i)
		}
	}
	for i, row := range rows {
		if row.shown {
			keep(i)
		}
	}
	for i := range rows {
		rows[i].shown = kept[i]
	}
	return fmt.Sprintf(omission, count), true
}

func plainComputerGroup(e computer.Element) bool {
	if e.Role == nil || *e.Role != "AXGroup" || len(e.Actions) > 0 || e.Secure || e.ValueTruncated ||
		(e.Enabled != nil && !*e.Enabled) || (e.Focused != nil && *e.Focused) || (e.Selected != nil && *e.Selected) {
		return false
	}
	for _, field := range []*string{e.Label, e.Description, e.Subrole, e.Value} {
		if field != nil && *field != "" {
			return false
		}
	}
	return true
}

func computerControlLine(index string, e computer.Element, match bool) string {
	role := "control"
	if e.Role != nil && *e.Role != "" {
		role = *e.Role
	}
	summary := index + " " + role
	if e.Label != nil && *e.Label != "" {
		summary += " " + strconv.Quote(*e.Label)
	}
	// Keep the human-readable name first and the exact action arguments on
	// the same physical line, including when a control contains multiline text.
	details := map[string]any{"elementID": e.ElementID}
	if match {
		details["match"] = true
	}
	if len(e.Actions) > 0 {
		details["actions"] = e.Actions
	}
	if e.Subrole != nil && *e.Subrole != "" {
		details["subrole"] = *e.Subrole
	}
	if e.Description != nil && *e.Description != "" && (e.Label == nil || *e.Description != *e.Label) {
		details["description"] = *e.Description
	}
	if e.Secure {
		details["secure"] = true
	} else if e.Value != nil {
		details["value"] = *e.Value
	}
	if e.ValueTruncated {
		details["valueTruncated"] = true
	}
	if e.Enabled != nil && !*e.Enabled {
		details["enabled"] = false
	}
	if e.Selected != nil && *e.Selected {
		details["selected"] = true
	}
	if f := e.Frame; f != nil {
		details["frame"] = [4]float64{f.X, f.Y, f.Width, f.Height}
	}
	return summary + "\t" + jsonString(details)
}
