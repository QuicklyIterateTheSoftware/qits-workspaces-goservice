package gitmirror

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrTimeout is a command that passed its deadline. Its process group was
// killed first, so nothing is left running.
var ErrTimeout = errors.New("git timed out")

// Result is a finished command: its exit code and its stdout and stderr,
// merged, one line per line, with no trailing newline.
type Result struct {
	ExitCode int
	Output   string
}

// Cli runs a process, git or another one, as GitCli does in Java. The zero
// value is ready to use.
type Cli struct{}

// Run runs argv in dir ("" for this process's directory).
//
// env is applied last, over this process's environment, so a given
// GIT_AUTHOR_* wins over an inherited one. Every process gets
// GIT_TERMINAL_PROMPT=0 (a missing credential fails at once instead of
// waiting forever) and LC_ALL=C and LANG=C (callers read git's English
// words). Inherited GIT_* variables are dropped: GIT_DIR and friends would
// point git elsewhere, and GIT_TRACE_CURL would print the bearer.
//
// onLine, when set, sees each line as it arrives; a line ends at \n, \r or
// \r\n. A panic in onLine is ignored: the tap only watches.
//
// timeout bounds the whole command, output included; 0 means no bound
// (local commands). Past it the process group is killed and the error
// wraps ErrTimeout. A non-zero exit is a Result, not an error.
func (Cli) Run(ctx context.Context, dir string, env []string, onLine func(string), timeout time.Duration, argv ...string) (Result, error) {
	if len(argv) == 0 {
		return Result{}, errors.New("no command to run")
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(baseEnv(), env...)
	// Own process group: git spawns helpers (git-remote-https) that hold
	// the output pipe, so killing git alone would leave the read blocked.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w
	var out bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		out.WriteString(drain(r, onLine))
	}()
	err := cmd.Run()
	_ = w.Close()
	wg.Wait()

	if err != nil && ctx.Err() != nil {
		if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Result{}, fmt.Errorf("%w after %s: %s", ErrTimeout, timeout, strings.Join(argv, " "))
		}
		return Result{}, ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return Result{ExitCode: exit.ExitCode(), Output: out.String()}, nil
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Output: out.String()}, nil
}

// drain reads r to its end and returns its lines joined by \n.
func drain(r io.Reader, onLine func(string)) string {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 16*1024*1024)
	s.Split(splitLines)
	var b strings.Builder
	first := true
	for s.Scan() {
		line := s.Text()
		if !first {
			b.WriteByte('\n')
		}
		first = false
		b.WriteString(line)
		if onLine != nil {
			tap(onLine, line)
		}
	}
	// Keep reading after a scanner error, so the writer never blocks.
	_, _ = io.Copy(io.Discard, r)
	return b.String()
}

func tap(onLine func(string), line string) {
	defer func() { _ = recover() }()
	onLine(line)
}

// splitLines splits at \n, \r or \r\n, as Java's readLine does, so git's
// in-place progress lines arrive one by one.
func splitLines(data []byte, atEOF bool) (int, []byte, error) {
	for i, c := range data {
		switch c {
		case '\n':
			return i + 1, data[:i], nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil // wait: \r\n may be split across reads
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// baseEnv is this process's environment without GIT_* variables, plus no
// prompts and the C locale.
func baseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LANG=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANG=C")
}
