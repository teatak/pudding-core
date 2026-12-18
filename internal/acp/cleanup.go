package acp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/teatak/pudding-core/internal/agentprocess"
)

var conversationUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// CleanConversation passes only full IDs: agy also accepts ambiguous-to-us
// prefixes and an invocation without IDs can select unrelated conversations.
func (a Agent) CleanConversation(ctx context.Context, paths []string, id string) error {
	if !conversationUUID.MatchString(id) {
		return errors.New("expected a full Antigravity conversation UUID")
	}
	for _, path := range paths {
		cmd := exec.CommandContext(ctx, path, "conversations", "clean", "--yes", "--", id)
		a.applyEnvironment(cmd)
		agentprocess.Configure(cmd)
		cmd.Cancel = func() error { return agentprocess.Terminate(cmd) }
		output, err := cmd.Output()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				message := strings.TrimSpace(string(exit.Stderr))
				if message == fmt.Sprintf("Error: conversation %q not found", id) {
					return nil
				}
				return fmt.Errorf("agy conversations clean: %w: %s", err, message)
			}
			return err
		}
		// Active skips can exit successfully. Only acknowledge a deletion
		// when the CLI has printed its final deletion count.
		lines := bytes.Split(bytes.TrimSpace(output), []byte{'\n'})
		last := string(lines[len(lines)-1])
		if strings.HasPrefix(last, "Deleted ") && !strings.HasPrefix(last, "Deleted 0 ") && strings.Contains(last, " conversation(s), reclaimed ") {
			return nil
		}
		return errors.New("agy did not confirm conversation deletion")
	}
	return errors.New("Antigravity CLI not found")
}
