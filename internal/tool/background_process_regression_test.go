package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBackgroundProcessPollWakesAllReadersOnNewOutput(t *testing.T) {
	process := &backgroundProcess{running: true, done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan struct{}, 2)
	for range 2 {
		go func() {
			process.waitForPoll(ctx, 0, 5*time.Second)
			returned <- struct{}{}
		}()
	}
	writer := backgroundProcessWriter{process: process, stream: ProgressStderr}
	encoded := []byte("中")
	_, _ = writer.Write(encoded[:1])
	select {
	case <-returned:
		t.Fatal("poll returned before a complete output rune was readable")
	case <-time.After(30 * time.Millisecond):
	}
	_, _ = writer.Write(encoded[1:])
	for range 2 {
		select {
		case <-returned:
		case <-time.After(time.Second):
			t.Fatal("poll did not wake on output from a still-running process")
		}
	}
	snapshot := process.pollPayload(0, backgroundProcessPollDefault, 0)
	if snapshot["running"] != true || snapshot["nextOffset"] != int64(len(encoded)) {
		t.Fatalf("output wake changed execution state or offsets: %+v", snapshot)
	}
	chunks := snapshot["output"].([]backgroundProcessOutputChunk)
	if len(chunks) != 1 || chunks[0].Stream != ProgressStderr || chunks[0].Content != "中" {
		t.Fatalf("output was not preserved: %+v", chunks)
	}
	// Reading does not consume logs for another caller, but the returned cursor
	// must wait for new output rather than repeatedly replaying the same chunk.
	ctxNext, stop := context.WithCancel(context.Background())
	defer stop()
	nextReturned := make(chan struct{})
	go func() {
		process.waitForPoll(ctxNext, int64(len(encoded)), 5*time.Second)
		close(nextReturned)
	}()
	select {
	case <-nextReturned:
		t.Fatal("next cursor woke on already-read output")
	case <-time.After(30 * time.Millisecond):
	}
	_, _ = (backgroundProcessWriter{process: process, stream: ProgressStdout}).Write([]byte("ready"))
	select {
	case <-nextReturned:
	case <-time.After(time.Second):
		t.Fatal("new poll did not wake after the previous broadcast")
	}
}

func TestBackgroundProcessPollReturnsUnreadAndInvalidCursorsImmediately(t *testing.T) {
	process := &backgroundProcess{running: true, done: make(chan struct{})}
	process.output.Append(ProgressStdout, []byte(strings.Repeat("x", backgroundProcessOutputLimit+1)))
	for _, offset := range []int64{0, process.output.baseOffset, process.output.nextOffset + 1} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		process.waitForPoll(ctx, offset, 5*time.Second)
		if ctx.Err() != nil {
			cancel()
			t.Fatalf("poll waited for existing output or cursor correction: %d", offset)
		}
		cancel()
		payload := process.pollPayload(offset, backgroundProcessPollDefault, 0)
		if offset == 0 && payload["truncated"] != true {
			t.Fatal("stale cursor lost truncation indicator")
		}
		if offset > process.output.nextOffset && payload["nextOffset"] != process.output.nextOffset {
			t.Fatal("future cursor was not corrected")
		}
	}
}

func TestBackgroundProcessOutputPreservesSplitUTF8(t *testing.T) {
	var buffer backgroundProcessOutputBuffer
	stdout := []byte("中")
	stderr := []byte("文")
	buffer.Append(ProgressStdout, stdout[:1])
	buffer.Append(ProgressStderr, stderr[:2])
	if buffer.nextOffset != 0 {
		t.Fatalf("incomplete runes were published: offset=%d", buffer.nextOffset)
	}
	buffer.Append(ProgressStdout, stdout[1:])
	buffer.Append(ProgressStderr, stderr[2:])
	chunks, next, truncated, more := buffer.Read(0, backgroundProcessPollDefault)
	if got := backgroundOutputText(chunks); got != "中文" || next != 6 || truncated || more {
		t.Fatalf("split UTF-8 corrupted: output=%q next=%d truncated=%v more=%v", got, next, truncated, more)
	}
	if len(chunks) != 2 || chunks[0].Stream != ProgressStdout || chunks[1].Stream != ProgressStderr || chunks[1].Offset != 3 {
		t.Fatalf("stream identity or offsets lost: %+v", chunks)
	}
}

func TestBackgroundProcessOutputFlushesIncompleteUTF8OnCompletion(t *testing.T) {
	args := commandHelperArgs("exit", "0")
	cmd := exec.Command(args[0], args[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	process := &backgroundProcess{
		manager: newBackgroundProcessManager(time.Hour), cmd: cmd,
		id: "utf8", running: true, done: make(chan struct{}),
	}
	defer process.cancelExpiry()
	process.output.Append(ProgressStdout, []byte{'x', 0xe4, 0xb8})
	process.output.Append(ProgressStderr, []byte{0xe6})
	process.wait()
	snapshot := process.logSnapshot(0, backgroundProcessPollDefault, 0)
	if snapshot.Process.Running || snapshot.TailOffset != 7 {
		t.Fatalf("completion did not publish UTF-8 tails: %+v", snapshot)
	}
	streams := map[string]string{}
	for _, chunk := range snapshot.Output {
		streams[chunk.Stream] += chunk.Content
	}
	if streams[ProgressStdout] != "x�" || streams[ProgressStderr] != "�" {
		t.Fatalf("incomplete EOF tails lost or combined across streams: %+v", streams)
	}
	process.output.Finish()
	if process.output.nextOffset != 7 {
		t.Fatal("finishing an already completed stream duplicated the tail")
	}
}

func TestBackgroundProcessSplitUTF8RetainsValidRingOffsets(t *testing.T) {
	var buffer backgroundProcessOutputBuffer
	buffer.Append(ProgressStdout, []byte(strings.Repeat("a", backgroundProcessOutputLimit)))
	character := []byte("中")
	buffer.Append(ProgressStdout, character[:2])
	// Read buffers are reusable: retaining a prefix must copy its bytes.
	character[0] = 0
	buffer.Append(ProgressStdout, []byte{0xad, 0xff, 'z'})
	if buffer.bytes > backgroundProcessOutputLimit || buffer.nextOffset != backgroundProcessOutputLimit+7 {
		t.Fatalf("unexpected capacity or decoded byte offset: bytes=%d offset=%d", buffer.bytes, buffer.nextOffset)
	}
	chunks, next, truncated, more := buffer.Read(backgroundProcessOutputLimit-1, 8)
	if got := backgroundOutputText(chunks); got != "a中�z" || !utf8.ValidString(got) || next != buffer.nextOffset || truncated || more {
		t.Fatalf("ring corrupted split/invalid UTF-8: %q next=%d truncated=%v more=%v", got, next, truncated, more)
	}
}

type backgroundRejectedCommandRunner struct{ cmd *exec.Cmd }

func TestBackgroundProcessForegroundGlobalQuotaIsolation(t *testing.T) {
	for _, occupiedForeground := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreground_pool_full_%v", occupiedForeground), func(t *testing.T) {
			manager := newBackgroundProcessManager(time.Hour)
			manager.runningTotal = backgroundProcessGlobalLimit
			if occupiedForeground {
				manager.foregroundTotal = foregroundProcessGlobalLimit
			}
			// A missing executable tests admission and failed-start cleanup without
			// creating dozens of persistent processes just to fill the global pool.
			for _, foreground := range []bool{false, true} {
				var command *foregroundCommand
				if foreground {
					command = &foregroundCommand{}
				}
				execution := &commandExecution{Cmd: exec.Command(filepath.Join(t.TempDir(), "missing-executable"))}
				_, err := manager.startPrepared("new-session", "", "", "", "", "", false, execution, command)
				if foreground == occupiedForeground {
					payload := decodeToolResult(t, backgroundProcessError(Result{}, err))
					if payload["reason"] != "global_process_limit" {
						t.Fatalf("full pool admitted command: %v", err)
					}
				} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, exec.ErrNotFound) {
					t.Fatalf("other pool blocked command admission: %v", err)
				}
				wantForeground := 0
				if occupiedForeground {
					wantForeground = foregroundProcessGlobalLimit
				}
				if manager.runningTotal != backgroundProcessGlobalLimit || manager.foregroundTotal != wantForeground || len(manager.runningBySession) != 0 || len(manager.foregroundBySession) != 0 {
					t.Fatal("failed start leaked process quota")
				}
			}
		})
	}
}

func (r *backgroundRejectedCommandRunner) Prepare(commandSpec) (*commandExecution, error) {
	r.cmd = exec.Command(os.Args[0])
	return &commandExecution{Cmd: r.cmd}, nil
}

func TestBackgroundProcessRejectedStartClosesPipes(t *testing.T) {
	for _, reason := range []string{"closed", "session_limit", "global_limit"} {
		t.Run(reason, func(t *testing.T) {
			runner := &backgroundRejectedCommandRunner{}
			manager := newBackgroundProcessManager(time.Hour, runner)
			switch reason {
			case "closed":
				_ = manager.Close()
			case "session_limit":
				manager.runningBySession["session"] = backgroundProcessPerSessionLimit
			case "global_limit":
				manager.runningTotal = backgroundProcessGlobalLimit
			}
			_, err := manager.Start(commandSpec{SessionID: "session", CWD: t.TempDir(), SandboxMode: CommandSandboxBypass, Executable: "unused"}, "", "", "unused", "", false)
			if err == nil {
				t.Fatal("rejected command started")
			}
			if reader, ok := runner.cmd.Stdin.(*os.File); ok {
				defer reader.Close()
				if _, err := reader.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("rejected start retained its pipe reader: %v", err)
				}
			}
		})
	}
}
