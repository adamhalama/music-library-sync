package engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ExecRunner interface {
	Run(ctx context.Context, spec ExecSpec) ExecResult
}

type SubprocessRunner struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

const spotifyRateLimitAbortThresholdSeconds = 300

var spotifyRateLimitPattern = regexp.MustCompile(`(?i)rate/request limit\. retry will occur after:\s*([0-9]+)\s*s`)

type tailBuffer struct {
	buf []byte
	max int
}

func newTailBuffer(max int) *tailBuffer {
	if max <= 0 {
		max = 64 * 1024
	}
	return &tailBuffer{
		buf: make([]byte, 0, max),
		max: max,
	}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	overflow := len(t.buf) + len(p) - t.max
	if overflow > 0 {
		t.buf = append(t.buf[:0], t.buf[overflow:]...)
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *tailBuffer) String() string {
	return string(t.buf)
}

type flushWriter interface {
	Flush() error
}

func NewSubprocessRunner(stdin io.Reader, stdout, stderr io.Writer) *SubprocessRunner {
	return &SubprocessRunner{Stdin: stdin, Stdout: stdout, Stderr: stderr}
}

func (r *SubprocessRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	start := time.Now()
	if spec.Bin == "" {
		return ExecResult{ExitCode: 1, Duration: time.Since(start), Err: errors.New("missing binary")}
	}

	baseCtx := ctx
	baseCancel := func() {}
	if spec.Timeout > 0 {
		baseCtx, baseCancel = context.WithTimeout(ctx, spec.Timeout)
	}
	defer baseCancel()

	runCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	cmd := exec.CommandContext(runCtx, spec.Bin, spec.Args...)
	cmd.Dir = spec.Dir
	InheritSourceLock(ctx, cmd)
	if spec.prepareCommand != nil {
		cleanup, err := spec.prepareCommand(cmd)
		if err != nil {
			return ExecResult{ExitCode: 1, Duration: time.Since(start), Err: err}
		}
		defer cleanup()
	}
	if spec.PrepareEnvironment != nil {
		env, cleanup, err := spec.PrepareEnvironment(cmd.Environ())
		if err != nil {
			return ExecResult{ExitCode: 1, Duration: time.Since(start), Err: err}
		}
		defer cleanup()
		cmd.Env = env
	}
	cmd.Stdin = r.Stdin
	if spec.Stdin != nil {
		cmd.Stdin = spec.Stdin
	}
	configureCommandForTermination(cmd)
	cmd.Cancel = nil

	stdoutTail := newTailBuffer(64 * 1024)
	stderrTail := newTailBuffer(64 * 1024)

	var outputFailure error
	var abortOnce sync.Once
	abortOnOutput := func(line string) {
		var failure error
		if spec.AbortOnOutput != nil {
			failure = spec.AbortOnOutput(line)
		}
		if retryAfter, ok := parseSpotifyRateLimitRetryAfterSeconds(line); failure == nil && ok && retryAfter >= spotifyRateLimitAbortThresholdSeconds {
			failure = errors.New("Spotify rate-limit retry window is too long")
		}
		if failure != nil {
			abortOnce.Do(func() { outputFailure = failure; cancel() })
		}
	}

	stdoutSink := io.Writer(stdoutTail)
	if r.Stdout != nil {
		stdoutSink = io.MultiWriter(r.Stdout, stdoutTail)
	}
	stderrSink := io.Writer(stderrTail)
	if r.Stderr != nil {
		stderrSink = io.MultiWriter(r.Stderr, stderrTail)
	}
	stdoutSink = newLineObserverWriter(stdoutSink, joinLineObservers(abortOnOutput, spec.StdoutObservers))
	stderrSink = newLineObserverWriter(stderrSink, joinLineObservers(abortOnOutput, spec.StderrObservers))
	var stdoutRedactor, stderrRedactor *redactingOutput
	if spec.RedactOutput != nil {
		stdoutRedactor = &redactingOutput{dst: stdoutSink, redact: spec.RedactOutput}
		stderrRedactor = &redactingOutput{dst: stderrSink, redact: spec.RedactOutput}
		stdoutSink, stderrSink = stdoutRedactor, stderrRedactor
	}
	cmd.Stdout = stdoutSink
	cmd.Stderr = stderrSink

	err := cmd.Start()
	if err == nil {
		done := make(chan struct{})
		watcherDone := make(chan struct{})
		var terminationErr error
		// Descendants can hold the output pipes open after the leader exits.
		// Watch for cancellation until Wait has drained the pipes.
		go func() {
			defer close(watcherDone)
			select {
			case <-runCtx.Done():
				terminateCommand(cmd)
				terminationErr = runCtx.Err()
			case <-done:
			}
		}()
		err = cmd.Wait()
		close(done)
		<-watcherDone
		if err == nil {
			err = terminationErr
		}
	}
	if stdoutRedactor != nil {
		_ = stdoutRedactor.flush()
		_ = stderrRedactor.flush()
	}
	flushWriterIfSupported(r.Stdout)
	flushWriterIfSupported(r.Stderr)
	result := ExecResult{
		Duration:   time.Since(start),
		StdoutTail: stdoutTail.String(),
		StderrTail: stderrTail.String(),
		Err:        err,
	}
	if outputFailure != nil {
		result.Err = outputFailure
		result.ExitCode = 1
		return result
	}
	if err == nil {
		result.ExitCode = 0
		return result
	}

	if runCtx.Err() == context.DeadlineExceeded {
		result.TimedOut = true
	}
	if runCtx.Err() == context.Canceled {
		result.Interrupted = true
		result.ExitCode = 130
		return result
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result
	}

	if errors.Is(err, exec.ErrNotFound) {
		result.ExitCode = 127
		return result
	}

	result.ExitCode = 1
	return result
}

// Buffer through a line boundary so a token split across subprocess writes
// is masked before it reaches any output writer, observer, or failure tail.
type redactingOutput struct {
	dst    io.Writer
	redact func(string) string
	buffer []byte
}

func (w *redactingOutput) Write(p []byte) (int, error) {
	w.buffer = append(w.buffer, p...)
	if end := bytes.LastIndexAny(w.buffer, "\r\n") + 1; end > 0 {
		_, err := io.WriteString(w.dst, w.redact(string(w.buffer[:end])))
		w.buffer = append(w.buffer[:0], w.buffer[end:]...)
		return len(p), err
	}
	return len(p), nil
}

func (w *redactingOutput) flush() error {
	if len(w.buffer) == 0 {
		return nil
	}
	_, err := io.WriteString(w.dst, w.redact(string(w.buffer)))
	w.buffer = nil
	return err
}

func flushWriterIfSupported(w io.Writer) {
	if f, ok := w.(flushWriter); ok {
		_ = f.Flush()
	}
}

type lineObserverWriter struct {
	dst      io.Writer
	onLine   func(line string)
	buf      []byte
	lineLock sync.Mutex
}

func newLineObserverWriter(dst io.Writer, onLine func(line string)) *lineObserverWriter {
	return &lineObserverWriter{
		dst:    dst,
		onLine: onLine,
		buf:    make([]byte, 0, 256),
	}
}

func (w *lineObserverWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.dst.Write(p)
	if n > len(p) {
		n = len(p)
	}
	if n > 0 {
		w.consumeLines(p[:n])
	}
	return n, err
}

func (w *lineObserverWriter) consumeLines(p []byte) {
	if w.onLine == nil {
		return
	}
	w.lineLock.Lock()
	defer w.lineLock.Unlock()

	for _, b := range p {
		switch b {
		case '\n', '\r':
			line := strings.TrimSpace(string(w.buf))
			w.buf = w.buf[:0]
			if line != "" {
				w.onLine(line)
			}
		default:
			w.buf = append(w.buf, b)
		}
	}
	if len(w.buf) > 0 {
		w.onLine(strings.TrimSpace(string(w.buf)))
	}
}

func parseSpotifyRateLimitRetryAfterSeconds(line string) (int, bool) {
	match := spotifyRateLimitPattern.FindStringSubmatch(strings.TrimSpace(line))
	if len(match) != 2 {
		return 0, false
	}
	seconds, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, false
	}
	return seconds, true
}

func joinLineObservers(base func(line string), extras []func(line string)) func(line string) {
	if base == nil && len(extras) == 0 {
		return nil
	}
	filtered := make([]func(line string), 0, len(extras)+1)
	if base != nil {
		filtered = append(filtered, base)
	}
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		filtered = append(filtered, extra)
	}
	if len(filtered) == 0 {
		return nil
	}
	return func(line string) {
		for _, fn := range filtered {
			fn(line)
		}
	}
}
