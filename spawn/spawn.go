// Package spawn starts trusted workers of the current executable on Linux and macOS.
package spawn

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	engine "github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/internal/compliance"
	"github.com/NeosphereInc/agentplane/profile"
)

const (
	StopWithRoot  = "stop_with_root"
	SurviveRoot   = "survive_root"
	WorkerCommand = "__agent-worker"
)

// MaxDepth is the deepest worker. A tree at this depth cannot spawn.
const MaxDepth = 2

// protocolVersion precedes the bootstrap frame. Change it whenever any frame,
// including a host's Child.Config document, changes shape.
var protocolVersion byte = 1

// ErrWorkerProtocol reports a worker executable built for a different
// parent. Pass the agent-engine executable built with this host.
var ErrWorkerProtocol = errors.New("worker executable speaks a different agent-engine worker protocol; use the agent-engine built with this host")

// Child contains the launch configuration supplied by the trusted host. Env
// supplies KEY=value entries. The tree sets the worker’s compliance mode.
type Child struct {
	Executable string // Trusted worker binary; empty re-executes the current process.
	Config     json.RawMessage
	Env        []string
}

type Tree struct {
	agentID         engine.AgentID
	parentID        engine.AgentID
	groupID         string
	observe         engine.MessageObserver
	traceIncomplete atomic.Bool
	onTraceLoss     func()
	stopWatch       func() bool
	compliance      bool
	depth           int
	policy          string
	ctx             context.Context
	cancel          context.CancelFunc
	mu              sync.Mutex // Serializes Start with closing the inherited lifetime descriptor.
	reader, writer  *os.File
}

// NewRoot reports a descendant's incomplete trace on the live root to a
// non-nil onTraceLoss. The callback may run concurrently after a caller stops waiting.
func NewRoot(parent context.Context, policy string, onTraceLoss func()) (*Tree, error) {
	enabled, err := compliance.Mode()
	if err != nil {
		return nil, err
	}
	if policy == "" {
		policy = StopWithRoot
	}
	if policy != StopWithRoot && policy != SurviveRoot {
		return nil, errors.New("unknown root lifetime policy")
	}
	t := &Tree{compliance: enabled, policy: policy, agentID: engine.NewAgentID(), onTraceLoss: onTraceLoss}
	if policy == StopWithRoot {
		var err error
		t.reader, t.writer, err = os.Pipe()
		if err != nil {
			return nil, err
		}
	}
	t.ctx, t.cancel = context.WithCancel(parent)
	t.mu.Lock()
	t.stopWatch = context.AfterFunc(parent, t.Close)
	t.mu.Unlock()
	return t, nil
}

// AgentConfig returns the process's generated identity and, in a grouped
// worker, the observer that forwards its messages to the live parent.
func (t *Tree) AgentConfig() engine.Config {
	return engine.Config{AgentID: t.agentID, ParentID: t.parentID, ObserveMessage: t.observe}
}

// GroupID is the group supplied by the host's originating turn, if any.
func (t *Tree) GroupID() string { return t.groupID }

func (t *Tree) Depth() int { return t.depth }

// ReportIncompleteTrace forwards a single diagnostic bit. It carries neither
// an exporter error nor task contents and does not alter the worker's result.
func (t *Tree) ReportIncompleteTrace() {
	if t.onTraceLoss != nil {
		t.onTraceLoss()
	} else {
		t.traceIncomplete.Store(true)
	}
}

// Close ends admission and callers' waits. Only the root owns a lifetime
// writer. Closing it broadcasts EOF to every generation of stop_with_root.
func (t *Tree) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cancel()
	if t.stopWatch != nil {
		t.stopWatch()
		t.stopWatch = nil
	}
	if t.writer != nil {
		t.writer.Close()
		t.writer = nil
	}
	if t.reader != nil {
		t.reader.Close()
		t.reader = nil
	}
}

type bootstrap struct {
	AgentID, ParentID engine.AgentID
	GroupID           string
	Observe           bool
	Config            json.RawMessage
	Depth             int
	Policy, Task      string
	Trace             profile.TraceParent
}

type result struct {
	Observation     *observation `json:",omitempty"`
	Blocks          []engine.Block
	Failed          bool
	TraceIncomplete bool `json:",omitempty"`
}

// Length-prefixed documents in each direction. The single-byte ready and
// commit messages between documents define when a worker may start the task.
const maxFrame = 64 << 20

func writeFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil || len(body) > maxFrame {
		return errors.New("invalid worker frame")
	}
	return writeBody(w, body)
}

func writeBody(w io.Writer, body []byte) error {
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(body)))
	if _, err := w.Write(size[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

func readFrame(r io.Reader, v any) error {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n == 0 || n > maxFrame {
		return errors.New("invalid worker frame length")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	// Never drop a field, such as a tool grant, that this build does not know.
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("invalid worker frame")
	}
	return nil
}

// A worker sends this instead of its ready message when the protocol differs.
const incompatible = 'V'

func mark(r io.Reader, want byte) error {
	var b [1]byte
	_, err := io.ReadFull(r, b[:])
	if err == nil && b[0] == incompatible {
		return ErrWorkerProtocol
	}
	if err != nil || b[0] != want {
		return errors.New("worker did not confirm admission")
	}
	return nil
}

// Spawn waits for one task. Cancellation before commit aborts startup. After
// commit it only ends this wait; a live parent still drains the result and reaps the worker.
func (t *Tree) Spawn(ctx context.Context, child Child, task string, trace profile.TraceParent) ([]engine.Block, error) {
	if t.depth >= MaxDepth {
		return nil, errors.New("child is not permitted")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	exe := child.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, err
		}
	} else if !filepath.IsAbs(exe) {
		return nil, errors.New("worker executable must be an absolute path")
	}
	input, send, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer input.Close()
	defer send.Close()
	recv, output, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer output.Close()
	cmd := exec.Command(exe, WorkerCommand)
	// The tree owns the startup setting, including when a child supplies its own environment.
	cmd.Env = append(append([]string{}, child.Env...), compliance.Env+"="+strconv.FormatBool(t.compliance))
	cmd.ExtraFiles = []*os.File{input, output}
	if t.policy == SurviveRoot {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	t.mu.Lock()
	err = t.ctx.Err()
	if err == nil {
		if t.reader != nil {
			cmd.ExtraFiles = append(cmd.ExtraFiles, t.reader)
		}
		err = cmd.Start()
	}
	t.mu.Unlock()
	if err != nil {
		recv.Close()
		return nil, err
	}
	input.Close()
	output.Close()

	// EOF before commit cancels preparation. Closing our receive end also
	// interrupts a wait for a worker that has not reached its ready message.
	abort := func() { send.Close(); recv.Close() }
	stopCaller := context.AfterFunc(ctx, abort)
	stopTree := context.AfterFunc(t.ctx, abort)
	// A root tool belongs to its calling runner, including ungrouped turns.
	// Descendants keep the trusted scope established at launch.
	key := engine.GroupAgentKey{GroupID: t.groupID, AgentID: t.agentID}
	observe := t.observe
	if t.depth == 0 {
		host, grouped := engine.GroupAgentFromContext(ctx)
		if host.AgentID != "" {
			key = host
		}
		if grouped {
			observe = engine.MessageObserverFromContext(ctx)
		}
	}
	msg := bootstrap{
		Config: child.Config, Depth: t.depth + 1, Policy: t.policy, Task: task, Trace: trace,
		AgentID: key.AgentID.NewChildID(), ParentID: key.AgentID, GroupID: key.GroupID, Observe: observe != nil,
	}
	_, err = send.Write([]byte{protocolVersion})
	if err == nil {
		err = writeFrame(send, msg)
	}
	if err == nil {
		err = mark(recv, 'R')
	}
	stopCaller()
	stopTree()
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if t.ctx.Err() != nil {
		err = t.ctx.Err()
	}
	if err == nil {
		_, err = send.Write([]byte{'G'})
	}
	if err != nil {
		abort()
		// Give cooperative workers time to close clients opened in preparation.
		// A wedged initializer cannot keep a canceled caller waiting forever.
		// A canceled caller can leave immediately. Cleanup is bounded separately;
		// the CLI's graceful trace-export deadline is five seconds.
		go func() {
			escalate := time.AfterFunc(6*time.Second, func() { _ = cmd.Process.Kill() })
			defer escalate.Stop()
			_ = cmd.Wait()
		}()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if t.ctx.Err() != nil {
			return nil, t.ctx.Err()
		}
		if errors.Is(err, ErrWorkerProtocol) {
			return nil, err
		}
		return nil, errors.New("worker failed before accepting the task")
	}
	done := make(chan result, 1)
	go func() {
		// Observation outlives this caller's wait but not the tree: Close cancels
		// a blocked observer so the drainer can still reach cmd.Wait.
		obsCtx, stopObs := context.WithCancel(context.WithoutCancel(ctx))
		defer stopObs()
		defer context.AfterFunc(t.ctx, stopObs)()
		var reply result
		var readErr error
		for {
			reply = result{}
			readErr = readFrame(recv, &reply)
			if readErr != nil || reply.Observation == nil {
				break
			}
			event := reply.Observation
			if !msg.Observe || event.AgentID == "" {
				readErr = errors.New("unexpected worker observation")
				break
			}
			eventKey := engine.GroupAgentKey{GroupID: key.GroupID, AgentID: event.AgentID}
			eventCtx := engine.WithGroupAgent(obsCtx, eventKey)
			observe(eventCtx, eventKey, engine.Message{Role: event.Role, Content: messageBlocks(event.Content)})
		}
		recv.Close()
		lostTrace := readErr == nil && reply.TraceIncomplete
		if lostTrace {
			// An intermediate worker must include descendant loss in its own reply.
			t.traceIncomplete.Store(true)
		}
		if waitErr := cmd.Wait(); readErr != nil || waitErr != nil {
			reply = result{Failed: true}
		}
		done <- reply
		if lostTrace && t.onTraceLoss != nil {
			// Local logging cannot delay either the task result or process reaping.
			t.onTraceLoss()
		}
	}()
	select {
	case reply := <-done:
		if reply.Failed {
			return nil, errors.New("accepted child task failed")
		}
		return reply.Blocks, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.ctx.Done():
		return nil, t.ctx.Err()
	}
}

// Worker is the fixed internal subcommand. Prepare initializes the configured
// agent before admission. The returned function receives the child's process context.
func Worker(parent context.Context, prepare func(context.Context, *Tree, json.RawMessage, profile.TraceParent) (func(context.Context, string) ([]engine.Block, error), error)) error {
	enabled, err := compliance.Mode()
	if err != nil {
		return err
	}
	// Only these explicit descriptors may cross exec again, via Spawn's ExtraFiles.
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	input := os.NewFile(3, "worker request")
	output := os.NewFile(4, "worker reply")
	defer input.Close()
	defer output.Close()
	var version [1]byte
	if _, err := io.ReadFull(input, version[:]); err != nil {
		return errors.New("invalid worker bootstrap")
	}
	var b bootstrap
	err = readFrame(input, &b)
	if version[0] != protocolVersion {
		// The frame was drained first so the parent's write completes and it reads this reply.
		_, _ = output.Write([]byte{incompatible})
		return ErrWorkerProtocol
	}
	if err != nil || b.AgentID == "" || b.ParentID == "" || (b.Observe && b.GroupID == "") || b.Depth < 1 || b.Depth > MaxDepth || (b.Policy != StopWithRoot && b.Policy != SurviveRoot) {
		return errors.New("invalid worker bootstrap")
	}
	ctx, cancel := context.WithCancel(parent)
	t := &Tree{compliance: enabled, depth: b.Depth, policy: b.Policy, ctx: ctx, cancel: cancel, agentID: b.AgentID, parentID: b.ParentID, groupID: b.GroupID}
	// A nested worker can finish after its caller stops waiting. Serialize its
	// forwarded frames with this worker's own observations and final reply.
	var outputMu sync.Mutex
	var observationErr error
	accepting := false
	if b.Observe {
		t.observe = func(_ context.Context, key engine.GroupAgentKey, message engine.Message) {
			outputMu.Lock()
			defer outputMu.Unlock()
			if !accepting || observationErr != nil || key.GroupID != b.GroupID {
				return
			}
			observationErr = writeObservation(output, key.AgentID, message, maxFrame)
		}
	}
	defer t.Close()
	if b.Policy == StopWithRoot {
		syscall.CloseOnExec(5)
		// An inherited pipe may be blocking. Register it with Go's poller so
		// closing a finished worker also releases its local EOF watcher.
		if syscall.SetNonblock(5, true) != nil {
			return errors.New("missing root lifetime pipe")
		}
		t.reader = os.NewFile(5, "root lifetime")
		go func(r *os.File) { var one [1]byte; _, _ = r.Read(one[:]); cancel() }(t.reader)
	}
	// Before commit a disappearing parent aborts preparation even in survival mode.
	decision := make(chan error, 1)
	go func() {
		err := mark(input, 'G')
		if err != nil {
			cancel()
		}
		decision <- err
	}()
	run, err := prepare(ctx, t, b.Config, b.Trace)
	if err != nil || run == nil || ctx.Err() != nil {
		return errors.New("worker preparation failed")
	}
	if _, err = output.Write([]byte{'R'}); err != nil {
		return errors.New("worker readiness failed")
	}
	select {
	case err = <-decision:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	outputMu.Lock()
	accepting = true
	outputMu.Unlock()
	blocks, err := run(ctx, b.Task)
	reply := result{Blocks: blocks}
	if err != nil {
		reply = result{Failed: true}
	}
	reply.TraceIncomplete = t.traceIncomplete.Load()
	outputMu.Lock()
	defer outputMu.Unlock()
	accepting = false
	if sendErr := writeFrame(output, reply); sendErr != nil {
		// A detached worker can finish after the process waiting for its reply exits.
		if errors.Is(sendErr, syscall.EPIPE) && err == nil {
			return nil
		}
		return errors.New("worker result could not be delivered")
	}
	return nil
}
