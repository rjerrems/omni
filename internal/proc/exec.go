// Package proc runs commands in isolated process groups and cleans up descendants.
package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"syscall"
	"time"
	"unicode/utf8"
)

// ErrInterrupt and ErrTerminate distinguish signal-driven cancellations so
// CancellationCode can map them to conventional shell exit codes.
var (
	ErrInterrupt = errors.New("interrupted")
	ErrTerminate = errors.New("terminated")
)

// Spec describes a command. A nil Env inherits the parent's environment.
type Spec struct {
	Path        string
	Args        []string
	Env         []string
	Dir         string
	Stdin       string
	Grace       time.Duration
	NullStdin   bool
	OutputLimit int
}

// Result captures the exit status, bounded output streams, and duration of a
// completed command.
type Result struct {
	ProviderReturnCode *int
	Stdout             string
	Stderr             string
	ReturnCode         int
	Duration           time.Duration
}

// CancellationCode maps a context's cause to conventional shell exit codes.
func CancellationCode(ctx context.Context) int {
	switch {
	case errors.Is(context.Cause(ctx), ErrInterrupt):
		return 130
	case errors.Is(context.Cause(ctx), ErrTerminate):
		return 143
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return 124
	case ctx.Err() != nil:
		return 130
	default:
		return 0
	}
}

// startWithRetry gives transient inherited write descriptors time to close
// when concurrent fork/exec calls leave an executable temporarily busy.
func startWithRetry(ctx context.Context, path string, start func() error, newTimer func(time.Duration) (<-chan time.Time, func())) (int, error) {
	const maxStartAttempts = 10
	const maxBackoff = 50 * time.Millisecond
	backoff := time.Millisecond
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return CancellationCode(ctx), context.Cause(ctx)
		}
		err := start()
		if err == nil {
			return 0, nil
		}
		if !errors.Is(err, syscall.ETXTBSY) || attempt == maxStartAttempts {
			return 127, fmt.Errorf("start %s: %w", path, err)
		}

		ready, stop := newTimer(backoff)
		select {
		case <-ctx.Done():
		case <-ready:
		}
		stop()
		backoff = min(2*backoff, maxBackoff)
	}
}

// Run streams stdin without a shell. Cancellation terminates the entire group,
// then kills survivors after Grace, even if the group leader has already exited.
func Run(ctx context.Context, spec Spec) (Result, error) {
	start := time.Now()
	result := Result{ReturnCode: -1}
	grace := spec.Grace
	if grace <= 0 {
		grace = 250 * time.Millisecond
	}
	newCommand := func() (*exec.Cmd, *headTailBuffer, *headTailBuffer) {
		c := exec.Command(spec.Path, spec.Args...)
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		c.Env, c.Dir = spec.Env, spec.Dir
		if !spec.NullStdin {
			c.Stdin = bytes.NewBufferString(spec.Stdin)
		}
		var outBuf, errBuf headTailBuffer
		outBuf.limit = spec.OutputLimit
		errBuf.limit = spec.OutputLimit
		c.Stdout, c.Stderr = &outBuf, &errBuf
		// Bound Wait when descendants inherit stdout/stderr after their parent exits.
		c.WaitDelay = grace
		return c, &outBuf, &errBuf
	}
	var (
		cmd    *exec.Cmd
		stdout *headTailBuffer
		stderr *headTailBuffer
	)
	code, err := startWithRetry(ctx, spec.Path, func() error {
		cmd, stdout, stderr = newCommand()
		return cmd.Start()
	}, func(delay time.Duration) (<-chan time.Time, func()) {
		timer := time.NewTimer(delay)
		return timer.C, func() { timer.Stop() }
	})
	if err != nil {
		result.ReturnCode = code
		result.Duration = time.Since(start)
		return result, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var cleanupErr error
	select {
	case err = <-done:
		cleanupErr = cleanup(cmd.Process.Pid, grace)
	case <-ctx.Done():
		cleanupErr = cleanup(cmd.Process.Pid, grace)
		err = <-done
	}
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	result.Duration = time.Since(start)
	result.ReturnCode = cmd.ProcessState.ExitCode()
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		result.ReturnCode = 128 + int(status.Signal())
	}
	rawCode := result.ReturnCode
	result.ProviderReturnCode = &rawCode
	if ctx.Err() != nil {
		result.ReturnCode = CancellationCode(ctx)
		return result, errors.Join(context.Cause(ctx), cleanupErr)
	}
	if result.ReturnCode == 0 && errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	err = errors.Join(err, cleanupErr)
	if err != nil && result.ReturnCode == 0 {
		result.ReturnCode = 1
	}
	return result, err
}

// cleanup deliberately completes after cancellation; abandoning it leaks children.
func cleanup(pid int, grace time.Duration) error {
	return cleanupWith(runtime.GOOS, syscall.Kill, pid, grace)
}

func isGoneProcessGroupErr(goos string, err error) bool {
	// Darwin's XNU can return EPERM for an exiting or defunct group, or a
	// recycled process group ID after Wait reaps the leader.
	return errors.Is(err, syscall.ESRCH) || (goos == "darwin" && errors.Is(err, syscall.EPERM))
}

func cleanupWith(goos string, kill func(int, syscall.Signal) error, pid int, grace time.Duration) error {
	termErr := kill(-pid, syscall.SIGTERM)
	if isGoneProcessGroupErr(goos, termErr) {
		return nil
	}
	time.Sleep(grace)
	killErr := kill(-pid, syscall.SIGKILL)
	if isGoneProcessGroupErr(goos, killErr) {
		killErr = nil
	}
	if err := errors.Join(termErr, killErr); err != nil {
		return fmt.Errorf("clean up process group: %w", err)
	}
	return nil
}

// headTailBuffer retains at most limit bytes; a zero limit leaves output
// unbounded for callers that need the full stream. When total bytes written
// exceed limit, it preserves ~25% head and ~75% tail separated by a truncation
// marker. Each stream has one writer and is read only after cmd.Wait completes.
type headTailBuffer struct {
	head       []byte
	tail       []byte
	limit      int
	total      int
	overflowed bool
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.total += n
	if b.limit <= 0 {
		b.head = append(b.head, p...)
		return n, nil
	}
	if !b.overflowed {
		if len(b.head)+n <= b.limit {
			b.head = append(b.head, p...)
			return n, nil
		}
		b.overflowed = true
		headCap := b.limit / 4
		tailCap := b.limit - headCap
		if len(b.head) > headCap {
			b.appendTail(b.head[headCap:], tailCap)
			b.head = b.head[:headCap]
		} else if len(b.head) < headCap {
			need := headCap - len(b.head)
			b.head = append(b.head, p[:need]...)
			p = p[need:]
		}
		b.appendTail(p, tailCap)
		return n, nil
	}
	tailCap := b.limit - b.limit/4
	b.appendTail(p, tailCap)
	return n, nil
}

func (b *headTailBuffer) appendTail(p []byte, tailCap int) {
	if tailCap <= 0 || len(p) == 0 {
		return
	}
	if len(p) >= tailCap {
		b.tail = append(b.tail[:0], p[len(p)-tailCap:]...)
		return
	}
	if len(b.tail)+len(p) > tailCap {
		b.tail = b.tail[len(b.tail)+len(p)-tailCap:]
	}
	b.tail = append(b.tail, p...)
}

func (b *headTailBuffer) String() string {
	if !b.overflowed {
		return string(b.head)
	}
	omitted := b.total - len(b.head) - len(b.tail)
	for {
		marker := fmt.Sprintf("\n...[truncated %d bytes]...\n", omitted)
		avail := b.limit - len(marker)
		if avail <= 0 {
			head := trimHeadUTF8(b.head, b.limit)
			tail := trimTailUTF8(b.tail, b.limit-len(head))
			return string(head) + string(tail)
		}
		headBudget := avail / 4
		tailBudget := avail - headBudget
		head := trimHeadUTF8(b.head, headBudget)
		tail := trimTailUTF8(b.tail, tailBudget)
		newOmitted := b.total - len(head) - len(tail)
		finalMarker := fmt.Sprintf("\n...[truncated %d bytes]...\n", newOmitted)
		if len(head)+len(finalMarker)+len(tail) <= b.limit {
			return string(head) + finalMarker + string(tail)
		}
		omitted = newOmitted
	}
}

func trimHeadUTF8(b []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return nil
	}
	if len(b) > maxBytes {
		b = b[:maxBytes]
	}
	for i := 0; i < utf8.UTFMax && len(b) > 0; i++ {
		r, size := utf8.DecodeLastRune(b)
		if r != utf8.RuneError || size != 1 {
			break
		}
		if b[len(b)-1]&0xC0 == 0x80 {
			b = b[:len(b)-1]
			continue
		}
		if b[len(b)-1]&0xC0 == 0xC0 {
			b = b[:len(b)-1]
		}
		break
	}
	return b
}

func trimTailUTF8(b []byte, maxBytes int) []byte {
	if maxBytes <= 0 {
		return nil
	}
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	for i := 0; i < utf8.UTFMax-1 && len(b) > 0 && (b[0]&0xC0 == 0x80); i++ {
		b = b[1:]
	}
	return b
}
