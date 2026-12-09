package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

type command struct {
	Shell   string
	Env     []string
	Timeout time.Duration
	Output  io.Writer
}

type outcome struct {
	Err      error
	TimedOut bool
	Duration time.Duration
}

var running = struct {
	sync.Mutex
	pids map[int]bool
}{pids: map[int]bool{}}

// execute runs the shell command in its own process group and always kills
// that whole group when it is done. Killing only the shell on timeout leaves
// go test and its compile children running as orphans, each holding gigabytes.
func execute(c command) outcome {
	ctx, cancel := context.Background(), context.CancelFunc(func() {})
	if c.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
	}
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", c.Shell)
	if c.Env != nil {
		cmd.Env = c.Env
	}
	if c.Output == nil {
		c.Output = io.Discard
	}
	cmd.Stdout = c.Output
	cmd.Stderr = c.Output
	setProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProcessGroup(cmd.Process.Pid)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return outcome{Err: err}
	}
	pid := cmd.Process.Pid
	running.Lock()
	running.pids[pid] = true
	running.Unlock()
	err := cmd.Wait()
	killProcessGroup(pid)
	running.Lock()
	delete(running.pids, pid)
	running.Unlock()
	return outcome{Err: err, TimedOut: ctx.Err() == context.DeadlineExceeded, Duration: time.Since(start)}
}

func killRunning() {
	running.Lock()
	defer running.Unlock()
	for pid := range running.pids {
		killProcessGroup(pid)
	}
}

// onInterrupt kills every running test command and runs cleanup before
// exiting, since children in their own process groups do not get the
// terminal's Ctrl-C.
func onInterrupt(cleanup func()) (stop func()) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-signals:
			killRunning()
			cleanup()
			fmt.Fprintln(os.Stderr, "mutate4go: interrupted; test processes killed, source left untouched")
			os.Exit(130)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(signals)
		close(done)
	}
}
