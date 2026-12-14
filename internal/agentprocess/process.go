// Package agentprocess owns the subprocess lifetime shared by ACP and Codex.
package agentprocess

import (
	"context"
	"log/slog"
	"os/exec"
	"sync"
	"time"
)

const (
	shutdownGrace = 750 * time.Millisecond
	closeGrace    = 2 * time.Second
)

type Process struct {
	cmd      *exec.Cmd
	done     <-chan struct{}
	killOnce sync.Once
	unwatch  func() bool
}

// Watch starts the shutdown budget when the engine stops, even if a prompt
// still holds the session lock waiting for an interrupt acknowledgement.
func Watch(lifetime context.Context, cmd *exec.Cmd, done <-chan struct{}) *Process {
	p := &Process{cmd: cmd, done: done}
	p.unwatch = context.AfterFunc(lifetime, func() { p.waitOrKill(shutdownGrace) })
	return p
}

func (p *Process) Kill() {
	p.killOnce.Do(func() {
		if err := Terminate(p.cmd); err != nil {
			slog.Warn("terminate agent process group", "pid", p.cmd.Process.Pid, "err", err)
		}
	})
}

// Wait is called once by the stdout reader.
func (p *Process) Wait() error {
	err := p.cmd.Wait()
	p.unwatch()
	// Join a tree kill already in progress and disarm both timeouts before
	// the reader publishes its final result.
	p.killOnce.Do(func() {})
	return err
}

// Close keeps the normal grace period for session release and account changes.
func (p *Process) Close() {
	p.waitOrKill(closeGrace)
	<-p.done
}

func (p *Process) waitOrKill(grace time.Duration) {
	select {
	case <-p.done:
	case <-time.After(grace):
		p.Kill()
	}
}
