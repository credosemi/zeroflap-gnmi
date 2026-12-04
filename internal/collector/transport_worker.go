// One-shot Python worker runner shared by the transports that delegate each
// register operation to a short-lived interpreter (cmisReg on EOS, sonic on
// SONiC). The worker takes its operation as argv and prints one JSON object;
// the runner owns extraction of the embedded script, the per-run timeout, and
// clean shutdown of in-flight workers. How many run at once is bounded by the
// collector's op slots (-concurrency), not here.
package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// workerReply is the one JSON object a worker prints.
type workerReply struct {
	Status *int            `json:"status,omitempty"`
	Data   string          `json:"data,omitempty"`
	Paths  json.RawMessage `json:"paths,omitempty"` // sonic "ports" op: {"<index>": path|null}
	Error  string          `json:"error,omitempty"`
}

// workerRunner runs an embedded Python script once per operation.
//
// A worker may hold platform state while it runs (diagnostic mode on EOS), so
// a worker that outlives the daemon can leave a module in a bad state. Two
// guards: every worker gets PR_SET_PDEATHSIG so the kernel SIGTERMs it if the
// daemon dies, and Close() SIGTERMs any still-running workers and waits for
// them. Workers turn SIGTERM into an exception so their finally blocks run.
type workerRunner struct {
	label   string // error prefix, e.g. "cmisreg worker"
	python  string
	timeout time.Duration

	scriptDir string
	script    string

	mu      sync.Mutex
	running map[*exec.Cmd]struct{}
	closed  bool
}

func newWorkerRunner(label, python, scriptName string, source []byte, timeout time.Duration) (*workerRunner, error) {
	if python == "" {
		python = "python3"
	}
	dir, err := os.MkdirTemp("", "credo-worker-")
	if err != nil {
		return nil, fmt.Errorf("%s: temp dir: %w", label, err)
	}
	script := filepath.Join(dir, scriptName)
	if err := os.WriteFile(script, source, 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("%s: write script: %w", label, err)
	}
	return &workerRunner{
		label:     label,
		python:    python,
		timeout:   timeout,
		scriptDir: dir,
		script:    script,
		running:   map[*exec.Cmd]struct{}{},
	}, nil
}

// Close terminates any in-flight workers (SIGTERM, so each runs its finally),
// waits for them, and removes the extracted script. No new workers start
// after Close.
func (w *workerRunner) Close() {
	w.mu.Lock()
	w.closed = true
	cmds := make([]*exec.Cmd, 0, len(w.running))
	for c := range w.running {
		cmds = append(cmds, c)
	}
	w.mu.Unlock()
	for _, c := range cmds {
		if c.Process != nil {
			_ = c.Process.Signal(syscall.SIGTERM)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		n := len(w.running)
		w.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if w.scriptDir != "" {
		_ = os.RemoveAll(w.scriptDir)
	}
}

// run executes the worker once with args and parses its reply. A worker that
// reports an error yields a transportError; so does a timeout or a process
// that produces no JSON.
func (w *workerRunner) run(ctx context.Context, args ...string) (workerReply, error) {
	if err := ctx.Err(); err != nil {
		return workerReply{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, w.python, append([]string{w.script}, args...)...)
	// SIGTERM first so the worker's finally runs; SIGKILL if it does not exit.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.SysProcAttr = workerSysProcAttr()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return workerReply{}, &transportError{w.label + ": transport closed"}
	}
	w.running[cmd] = struct{}{}
	w.mu.Unlock()
	runErr := cmd.Run()
	w.mu.Lock()
	delete(w.running, cmd)
	w.mu.Unlock()
	if cctx.Err() == context.DeadlineExceeded {
		return workerReply{}, &transportError{w.label + " timed out"}
	}
	var r workerReply
	line := strings.TrimSpace(stdout.String())
	if line == "" || json.Unmarshal([]byte(line), &r) != nil {
		return workerReply{}, &transportError{fmt.Sprintf("%s: %v: %s", w.label, runErr, strings.TrimSpace(stderr.String()))}
	}
	if r.Error != "" {
		return workerReply{}, &transportError{w.label + ": " + r.Error}
	}
	return r, nil
}
