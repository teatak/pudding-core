package tool

import "strings"

const (
	patchRecoveryMaxCandidates = 5
	patchRecoveryContextLines  = 5
	patchRecoveryLineBytes     = 1024
)

// Candidate matching is shared by recovery diagnostics and default exact
// relocation. Only a unique exact non-empty block can be relocated.
type patchHunkRecovery struct {
	Path                    string                     `json:"path"`
	Hunk                    int                        `json:"hunk"` // One-based, within this file.
	StartLine               int                        `json:"startLine,omitempty"`
	FileLineCount           int                        `json:"fileLineCount"`
	ExactMatchCount         int                        `json:"exactMatchCount"`
	Candidates              []patchRecoveryCandidate   `json:"candidates"`
	CandidatesTruncated     bool                       `json:"candidatesTruncated,omitempty"`
	NearCandidates          []patchRecoveryCandidate   `json:"nearCandidates,omitempty"`
	NearCandidatesTruncated bool                       `json:"nearCandidatesTruncated,omitempty"`
	Mismatch                *patchHunkMismatch         `json:"mismatch,omitempty"`
	Context                 []patchRecoveryContextLine `json:"context"`
}

type patchRecoveryCandidate struct {
	StartLine int                        `json:"startLine"`
	Context   []patchRecoveryContextLine `json:"context"`
}

type patchHunkMismatch struct {
	Line              int    `json:"line"`
	Expected          string `json:"expected"`
	Actual            string `json:"actual"`
	ExpectedTruncated bool   `json:"expectedTruncated,omitempty"`
	ActualTruncated   bool   `json:"actualTruncated,omitempty"`
}

type patchRecoveryContextLine struct {
	Line      int    `json:"line"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

func newPatchHunkError(reason, detail, path string, index int, hunk patchHunkArg, lines []patchTextLine, mismatchOffset int) *patchError {
	oldLines := *hunk.OldLines
	candidates, count := patchExactCandidateLines(lines, oldLines, hunk.oldEndings)
	recovery := &patchHunkRecovery{
		Path:                path,
		Hunk:                index + 1,
		StartLine:           hunk.requestedStartLine(),
		FileLineCount:       len(lines),
		Candidates:          make([]patchRecoveryCandidate, 0, len(candidates)),
		ExactMatchCount:     count,
		CandidatesTruncated: count > len(candidates),
	}
	for _, start := range candidates {
		recovery.Candidates = append(recovery.Candidates, patchRecoveryCandidate{StartLine: start, Context: patchRecoveryContext(lines, start-1)})
	}
	if count == 0 {
		if nearStarts, nearCount := patchNearCandidateLines(lines, oldLines); nearCount > 0 {
			recovery.NearCandidates = make([]patchRecoveryCandidate, 0, len(nearStarts))
			for _, start := range nearStarts {
				recovery.NearCandidates = append(recovery.NearCandidates, patchRecoveryCandidate{StartLine: start, Context: patchRecoveryContext(lines, start-1)})
			}
			recovery.NearCandidatesTruncated = nearCount > len(nearStarts)
		}
	}
	center := hunk.requestedStartLine() - 1
	if mismatchOffset >= 0 {
		center += mismatchOffset
		mismatch := &patchHunkMismatch{Line: center + 1}
		mismatch.Expected, mismatch.ExpectedTruncated = truncateUTF8Bytes(oldLines[mismatchOffset], patchRecoveryLineBytes)
		mismatch.Actual, mismatch.ActualTruncated = truncateUTF8Bytes(lines[center].text, patchRecoveryLineBytes)
		recovery.Mismatch = mismatch
	}
	recovery.Context = patchRecoveryContext(lines, center)
	return &patchError{reason: reason, detail: detail, recovery: recovery}
}

func patchRecoveryContext(lines []patchTextLine, center int) []patchRecoveryContextLine {
	context := make([]patchRecoveryContextLine, 0, patchRecoveryContextLines)
	center = max(0, min(center, len(lines)-1))
	end := min(len(lines), max(0, center-2)+patchRecoveryContextLines)
	for i := max(0, end-patchRecoveryContextLines); i < end; i++ {
		text, truncated := truncateUTF8Bytes(lines[i].text, patchRecoveryLineBytes)
		context = append(context, patchRecoveryContextLine{Line: i + 1, Text: text, Truncated: truncated})
	}
	return context
}

func (r *patchHunkRecovery) hint() string {
	if r.ExactMatchCount == 1 && !r.CandidatesTruncated && len(r.Candidates) == 1 {
		complete := true
		for _, line := range r.Candidates[0].Context {
			complete = complete && !line.Truncated
		}
		if complete {
			return "No files were changed. One exact source block was found. If the candidate context identifies the intended target, correct the hunk coordinates or enable relocate=true (top-level for diff, per-hunk for files); no extra read is needed. Keep the complete source lines you already supplied. Otherwise read a focused builtin_file_slice with order=natural."
		}
	}
	matchHint := "No exact non-empty source block was found. Check indentation, including leading tabs and spaces."
	if r.ExactMatchCount == 1 {
		matchHint = "One exact source block was found, but its diagnostic context is truncated."
	} else if r.ExactMatchCount > 1 {
		matchHint = "Multiple exact source blocks were found; use surrounding context to disambiguate, not proximity alone."
	} else if len(r.NearCandidates) > 0 {
		matchHint = "No exact non-empty source block was found, but matching lines with different indentation appear in recovery.nearCandidates; inspect their exact indentation."
	}
	return "No files were changed. " + matchHint + " Read a fresh builtin_file_slice with order=natural around the intended target, then rebuild hunks against the current pre-patch file. Do not use truncated diagnostic text as source lines."
}

func patchNearCandidateLines(lines []patchTextLine, oldLines []string) ([]int, int) {
	if len(oldLines) == 0 || len(oldLines) > len(lines) {
		return nil, 0
	}
	trimmedOld := make([]string, len(oldLines))
	hasNonBlank := false
	for i, line := range oldLines {
		trimmed := strings.TrimSpace(line)
		trimmedOld[i] = trimmed
		if trimmed != "" {
			hasNonBlank = true
		}
	}
	if !hasNonBlank {
		return nil, 0
	}
	return patchKMPCandidateLines(lines, len(trimmedOld),
		func(i, j int) bool { return trimmedOld[i] == trimmedOld[j] },
		func(line patchTextLine, i int) bool { return strings.TrimSpace(line.text) == trimmedOld[i] },
	)
}

func patchExactCandidateLines(lines []patchTextLine, oldLines []string, optionalEndings ...[]string) ([]int, int) {
	if len(oldLines) == 0 || len(oldLines) > len(lines) {
		return make([]int, 0, patchRecoveryMaxCandidates), 0
	}
	var endings []string
	if len(optionalEndings) > 0 {
		endings = optionalEndings[0]
	}
	return patchKMPCandidateLines(lines, len(oldLines),
		func(i, j int) bool { return oldLines[i] == oldLines[j] && (endings == nil || endings[i] == endings[j]) },
		func(line patchTextLine, i int) bool {
			return line.text == oldLines[i] && (endings == nil || line.ending == endings[i])
		},
	)
}

func patchKMPCandidateLines(lines []patchTextLine, patternLen int, equalOld func(int, int) bool, equalLine func(patchTextLine, int) bool) ([]int, int) {
	candidates := make([]int, 0, patchRecoveryMaxCandidates)
	// KMP over whole lines bounds the scan even for large, repetitive files.
	prefix := make([]int, patternLen)
	for i, matched := 1, 0; i < patternLen; i++ {
		for matched > 0 && !equalOld(i, matched) {
			matched = prefix[matched-1]
		}
		if equalOld(i, matched) {
			matched++
		}
		prefix[i] = matched
	}
	count, matched := 0, 0
	for i, line := range lines {
		for matched > 0 && !equalLine(line, matched) {
			matched = prefix[matched-1]
		}
		if equalLine(line, matched) {
			matched++
		}
		if matched == patternLen {
			count++
			if len(candidates) < patchRecoveryMaxCandidates {
				candidates = append(candidates, i-patternLen+2)
			}
			matched = prefix[matched-1]
		}
	}
	return candidates, count
}
