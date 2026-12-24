package tool

import (
	"fmt"
	"strings"
)

// Context patches only describe operations. Resolving paths and reading the
// original files stays in the normal approval/transaction pipeline.
type contextPatchLocation struct {
	anchors         []string
	trailingContext int
	eof             bool
}

func contextPatchError(line int, detail string) *toolArgumentError {
	return &toolArgumentError{
		kind: "invalid_diff", field: "diff",
		detail: fmt.Sprintf("Context patch line %d: %s", line, detail),
		hint:   "Use a complete patch like " + filePatchContextExample + " or an exact whole-line edit like " + filePatchEditExample,
	}
}

func parseContextPatch(lines []string, relocate bool) ([]patchFileArg, *toolArgumentError) {
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	if lines[len(lines)-1] != "*** End Patch" {
		return nil, contextPatchError(len(lines), "expected *** End Patch")
	}
	lines = lines[:len(lines)-1]
	var files []patchFileArg
	for at := 1; at < len(lines); {
		if len(files) == patchMaxFiles {
			return nil, contextPatchError(at+1, "at most 16 files are supported")
		}
		op, path, ok := strings.Cut(lines[at], ": ")
		if !ok || strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\r\t") {
			return nil, contextPatchError(at+1, "expected a file operation and a path")
		}
		file := patchFileArg{Path: path}
		at++
		switch op {
		case "*** Add File":
			file.Action = "create"
			var content strings.Builder
			for at < len(lines) && strings.HasPrefix(lines[at], "+") {
				content.WriteString(lines[at][1:])
				content.WriteByte('\n')
				at++
			}
			text := content.String()
			file.Content = &text
		case "*** Delete File":
			file.Action = "delete"
		case "*** Update File":
			if !relocate {
				return nil, contextPatchError(at, "relocate=false requires a numbered diff")
			}
			file.Action = "edit"
			for at < len(lines) && !strings.HasPrefix(lines[at], "*** ") {
				if len(file.Hunks) == patchMaxHunksPerFile {
					return nil, contextPatchError(at+1, "at most 64 hunks per file are supported")
				}
				hunk, next, err := parseContextHunk(lines, at)
				if err != nil {
					return nil, err
				}
				file.Hunks = append(file.Hunks, hunk)
				at = next
			}
			if len(file.Hunks) == 0 {
				return nil, contextPatchError(at+1, "expected an edit after *** Update File")
			}
		default:
			return nil, contextPatchError(at, "expected *** Update File, *** Add File or *** Delete File")
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		return nil, contextPatchError(2, "expected at least one file operation")
	}
	return files, nil
}

func parseContextHunk(lines []string, at int) (patchHunkArg, int, *toolArgumentError) {
	loc := &contextPatchLocation{}
	var old, next []string
	h := patchHunkArg{OldLines: &old, NewLines: &next, location: loc}
	if lines[at] == "@@" {
		at++
	} else {
		for at < len(lines) && strings.HasPrefix(lines[at], "@@ ") {
			anchor := strings.TrimSpace(lines[at][3:])
			if anchor == "" || unifiedHunkHeader.MatchString(lines[at]) {
				return h, at, contextPatchError(at+1, "use @@ alone or @@ followed by a complete source header, without line numbers")
			}
			loc.anchors = append(loc.anchors, anchor)
			at++
		}
	}
	changed := false
	for at < len(lines) {
		line := lines[at]
		if strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "*** ") {
			break
		}
		if line == "" || !strings.ContainsRune(" +-", rune(line[0])) {
			return h, at, contextPatchError(at+1, "prefix each line with a space, - or +")
		}
		if line[0] != '+' {
			old = append(old, line[1:])
		}
		if line[0] != '-' {
			next = append(next, line[1:])
		}
		if line[0] == ' ' {
			loc.trailingContext++
		} else {
			changed = true
			loc.trailingContext = 0
		}
		at++
	}
	if !changed {
		return h, at, contextPatchError(at+1, "expected at least one added or removed line")
	}
	if at < len(lines) && lines[at] == "*** End of File" {
		loc.eof = true
		at++
		if at < len(lines) && !strings.HasPrefix(lines[at], "*** ") {
			return h, at, contextPatchError(at+1, "expected another file or *** End Patch")
		}
	}
	if len(old) == 0 && len(loc.anchors) == 0 && !loc.eof {
		return h, at, contextPatchError(at, "an insertion needs a context line, a header or *** End of File")
	}
	return h, at, nil
}

// Resolve against the original snapshot. An anchor narrows the search to its
// indented body, so a stale edit cannot drift into a neighbouring function.
func locateContextHunk(lines []patchTextLine, path string, index int, h patchHunkArg) (int, error) {
	lo, hi := 0, len(lines)
	for _, anchor := range h.location.anchors {
		found := -1
		for i := lo; i < hi; i++ {
			if strings.TrimSpace(lines[i].text) == anchor {
				if found >= 0 {
					return 0, newPatchError("hunk_lines_mismatch", fmt.Sprintf("hunk %d in %s: ambiguous @@ header. Add an enclosing header or more source context.", index+1, path))
				}
				found = i
			}
		}
		if found < 0 {
			return 0, newPatchError("hunk_lines_mismatch", fmt.Sprintf("hunk %d in %s: @@ header not found. Copy the complete header line.", index+1, path))
		}
		lo = found + 1
		header := lines[found].text
		indent := len(header) - len(strings.TrimLeft(header, " \t"))
		for i := lo; i < hi; i++ {
			text := lines[i].text
			body := strings.TrimLeft(text, " \t")
			if body != "" && len(text)-len(body) <= indent {
				hi = i
				break
			}
		}
	}
	// Unchanged trailing lines (e.g. a closing brace) can extend past the
	// indentation boundary. The edited lines must still be inside it.
	hi = min(len(lines), hi+h.location.trailingContext)
	old := *h.OldLines
	if h.location.eof {
		if hi != len(lines) || len(old) > hi-lo {
			return 0, newPatchError("hunk_lines_mismatch", fmt.Sprintf("hunk %d in %s does not reach the end of the file", index+1, path))
		}
		lo = hi - len(old)
	}
	if len(old) == 0 {
		return lo, nil
	}
	starts, count := patchExactCandidateLines(lines[lo:hi], old)
	if count != 1 {
		detail := fmt.Sprintf("hunk %d in %s: expected one exact source block, found %d. Check the header and surrounding lines.", index+1, path, count)
		if lo == 0 && hi == len(lines) {
			return 0, newPatchHunkError("hunk_lines_mismatch", detail, path, index, h, lines, -1)
		}
		return 0, newPatchError("hunk_lines_mismatch", detail)
	}
	return lo + starts[0] - 1, nil
}
