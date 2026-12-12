package tool

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/computer"
)

type computerControlRow struct {
	line     string
	parent   int // original slot, or -1 at a root
	children []int
	cost     int
	match    bool
	shown    bool
}

// Keep the observation and capture metadata, including independent channel errors.
// Only the elements array is replaced in this model-facing view.
func modelComputerObservation(content string, ref ResultReference, canRead bool) (string, bool) {
	var envelope, observation map[string]json.RawMessage
	var elements []computer.Element
	var query string
	if json.Unmarshal([]byte(content), &envelope) != nil ||
		json.Unmarshal(envelope["observation"], &observation) != nil ||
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

	// Measure before drawing the branches. Every level costs three runes, but
	// the last visible sibling may change after filtering or fitting the budget.
	visited := 0
	var measure func(int, int)
	measure = func(i, depth int) {
		visited++
		rows[i].cost = 1 + 3*depth + utf8.RuneCountInString(rows[i].line)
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
		footer, ok = fitComputerControls(rows, elements, focused, matches, modelResultMaxChars-utf8.RuneCountInString(header))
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
			saved := utf8.RuneCountInString(details) - len("{}")
			rows[i].line = summary + "\t{}"
			rows[i].cost -= saved
			total -= saved
		}
	}
	if total <= budget {
		return "", true
	}
	const omission = "\n%d controls omitted. Read the original observation with result_ref."
	budget -= utf8.RuneCountInString(fmt.Sprintf(omission, count))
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
