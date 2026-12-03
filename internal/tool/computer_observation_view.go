package tool

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/computer"
)

// Keep the observation and capture metadata, including independent channel errors.
// Only the elements array is replaced in this model-facing view.
func modelComputerObservation(content string, ref ResultReference, canRead bool) (string, bool) {
	var envelope, observation map[string]json.RawMessage
	var elements []computer.Element
	if json.Unmarshal([]byte(content), &envelope) != nil ||
		json.Unmarshal(envelope["observation"], &observation) != nil ||
		json.Unmarshal(observation["elements"], &elements) != nil {
		return "", false
	}
	delete(observation, "elements")
	envelope["observation"] = resultJSON(observation)
	if canRead {
		envelope["result_ref"] = resultJSON(ref)
	}

	// The native helper can place an editor before its parent. Resolve the links
	// against the original slots before walking the forest in display order.
	children := make([][]int, len(elements))
	var roots, focused []int
	var focusLabels []string
	rows := make([]string, len(elements))
	for i, element := range elements {
		if p := element.ParentIndex; p != nil && *p >= 0 && *p < len(elements) && *p != i {
			children[*p] = append(children[*p], i)
		} else {
			roots = append(roots, i)
		}
		index := i
		if element.Index != nil {
			index = *element.Index
		}
		label := "#" + strconv.Itoa(index)
		rows[i] = computerControlLine(label, element)
		if element.Focused != nil && *element.Focused {
			focused = append(focused, i)
			summary, _, _ := strings.Cut(rows[i], "\t")
			focusLabels = append(focusLabels, summary+" elementID="+strconv.Quote(element.ElementID))
		}
	}
	focus := "not reported"
	if len(focusLabels) > 0 {
		focus = strings.Join(focusLabels, ", ")
	}
	header := fmt.Sprintf("%s\nFocused: %s\nControls (%d), frame=[x,y,width,height]:", jsonString(envelope), focus, len(elements))
	order := make([]int, 0, len(elements))
	var visit func(int, string, string)
	visit = func(i int, branch, indent string) {
		order = append(order, i)
		rows[i] = branch + rows[i]
		for offset, child := range children[i] {
			if offset == len(children[i])-1 {
				visit(child, indent+"└─ ", indent+"   ")
			} else {
				visit(child, indent+"├─ ", indent+"│  ")
			}
		}
	}
	for _, root := range roots {
		visit(root, "", "")
	}
	if len(order) != len(elements) {
		return "", false
	}

	cost := make([]int, len(rows))
	total := utf8.RuneCountInString(header)
	for i, row := range rows {
		cost[i] = 1 + utf8.RuneCountInString(row)
		total += cost[i]
	}
	var shown []bool
	footer := ""
	if canRead && total > modelResultMaxChars {
		const omission = "\n%d controls omitted. Read the original observation with result_ref."
		budget := modelResultMaxChars - utf8.RuneCountInString(header+fmt.Sprintf(omission, len(rows)))
		if budget < 0 {
			return "", false
		}
		shown = make([]bool, len(rows))
		count := 0
		// Retain the focus path first, then use the helper's original priority.
		// Only include a control when its entire observed ancestry also fits.
		keep := func(i int) {
			needed := 0
			var path []int
			for !shown[i] {
				needed += cost[i]
				if needed > budget {
					return
				}
				path = append(path, i)
				p := elements[i].ParentIndex
				if p == nil || *p < 0 || *p >= len(rows) || *p == i {
					break
				}
				i = *p
			}
			for _, node := range path {
				shown[node] = true
			}
			budget -= needed
			count += len(path)
		}
		for _, i := range focused {
			keep(i)
		}
		for i := range elements {
			keep(i)
		}
		footer = fmt.Sprintf(omission, len(rows)-count)
	}
	var out strings.Builder
	out.WriteString(header)
	for _, i := range order {
		if shown == nil || shown[i] {
			out.WriteByte('\n')
			out.WriteString(rows[i])
		}
	}
	out.WriteString(footer)
	return out.String(), true
}

func computerControlLine(index string, e computer.Element) string {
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
