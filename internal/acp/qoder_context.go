package acp

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var qoderProjectSeparator = regexp.MustCompile(`[^a-zA-Z0-9]`)
var qoderSessionID = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Qoder 1.2 can return zero token counts and no ACP usage_update while
// reporting occupancy in its session journal. Only inspect the end of the
// exact linked session, including for chats saved before this fallback.
func QoderContextRatio(provider, cwd, id string) *float64 {
	var dir string
	switch provider {
	case QoderCNProvider:
		dir = ".qoder-cn"
	case QoderProvider:
		dir = ".qoder"
	default:
		return nil
	}
	if !filepath.IsAbs(cwd) || !qoderSessionID.MatchString(id) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	project := qoderProjectSeparator.ReplaceAllString(cwd, "-")
	f, err := os.OpenInRoot(filepath.Join(home, dir, "projects"), filepath.Join(project, id+".jsonl"))
	if err != nil {
		return nil
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return nil
	}
	const tailLimit = 256 << 10
	offset := max(0, stat.Size()-tailLimit)
	data, err := io.ReadAll(io.NewSectionReader(f, offset, stat.Size()-offset))
	if err != nil {
		return nil
	}
	if offset > 0 {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	for len(data) > 0 {
		i := bytes.LastIndexByte(data, '\n')
		line := data[i+1:]
		data = data[:max(0, i)]
		if !bytes.Contains(line, []byte(`"context_usage_ratio"`)) {
			continue
		}
		var entry struct {
			Type        string
			SessionID   string `json:"sessionId"`
			IsSidechain bool
			Message     struct {
				Usage struct {
					Ratio *float64 `json:"context_usage_ratio"`
				}
			}
		}
		if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" || entry.SessionID != id || entry.IsSidechain {
			continue
		}
		if ratio := entry.Message.Usage.Ratio; ratio != nil && *ratio >= 0 && *ratio <= 1 {
			return ratio
		}
	}
	return nil
}
