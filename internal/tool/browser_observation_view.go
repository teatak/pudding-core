package tool

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/browser"
)

// Render the current page of controls together with their DOM context. The
// canonical observation keeps the original elements, including CSS selectors.
func modelBrowserObservation(content string, ref ResultReference, canRead bool) (string, bool) {
	var envelope, observation map[string]json.RawMessage
	var tree []browser.ControlTreeNode
	var elements []map[string]any
	var text string
	if json.Unmarshal([]byte(content), &envelope) != nil ||
		json.Unmarshal(envelope["observation"], &observation) != nil ||
		json.Unmarshal(observation["controlTree"], &tree) != nil || len(tree) == 0 ||
		json.Unmarshal(observation["elements"], &elements) != nil ||
		json.Unmarshal(observation["text"], &text) != nil {
		return "", false
	}
	byIndex := make(map[int]map[string]any, len(elements))
	for _, e := range elements {
		if i, ok := e["index"].(float64); ok {
			byIndex[int(i)] = e
		}
	}
	lines := make([]string, 0, len(tree))
	short := make([]string, 0, len(tree))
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
		lines = append(lines, line+"\t"+jsonString(attributes))
		// On large pages prioritize usable refs and form state over geometry,
		// positional selectors and full option/file lists (all in result_ref).
		if browserString(attributes, "ref") != "" {
			delete(attributes, "selector")
		}
		for _, key := range []string{"bounds", "options", "files"} {
			delete(attributes, key)
		}
		short = append(short, line+"\t"+jsonString(attributes))
	}
	if len(byIndex) != 0 {
		return "", false
	}
	for _, key := range []string{"elements", "controlTree", "text"} {
		delete(observation, key)
	}
	envelope["observation"] = resultJSON(observation)
	if canRead {
		envelope["result_ref"] = resultJSON(ref)
	}
	const controls = "\nControls:\n"
	const pageText = "\nPage text:\n"
	header := jsonString(envelope) + controls
	full := header + strings.Join(lines, "\n") + pageText + text
	if !canRead || utf8.RuneCountInString(full) <= modelResultMaxChars {
		return full, true
	}
	envelope["preview_only"] = resultJSON(true)
	header = jsonString(envelope) + controls
	const notice = "\nPreview: read the original observation with result_ref for full details."
	budget := modelResultMaxChars - utf8.RuneCountInString(header+pageText+notice)
	if budget < 0 {
		return "", false
	}
	body := []rune(text)
	treeBudget := max(budget/2, budget-len(body))
	var out strings.Builder
	out.WriteString(header)
	for i, line := range short {
		cost := utf8.RuneCountInString(line)
		if i > 0 {
			cost++
		}
		if cost > treeBudget {
			break
		}
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(line)
		budget -= cost
		treeBudget -= cost
	}
	out.WriteString(pageText)
	out.WriteString(string(body[:min(len(body), budget)]))
	out.WriteString(notice)
	return out.String(), true
}

func browserString(fields map[string]any, keys ...string) string {
	for _, key := range keys {
		if s, ok := fields[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
