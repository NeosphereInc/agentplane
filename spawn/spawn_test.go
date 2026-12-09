package spawn_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	engine "github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/spawn"
)

type fixture struct{ Dir, Role string }

func (f fixture) file(name string) string { return filepath.Join(f.Dir, f.Role+"-"+name) }
func (f fixture) signal(name string) error {
	return os.WriteFile(f.file(name), []byte(strconv.Itoa(os.Getpid())), 0600)
}
func (f fixture) child(role string) spawn.Child {
	data, _ := json.Marshal(fixture{f.Dir, role})
	return spawn.Child{Config: data, Env: []string{"WORKER_ALLOWED=fixture"}}
}

var trace = profile.TraceParent{TraceID: "11111111111111111111111111111111", SpanID: "2222222222222222"}

func until(ctx context.Context, ready func() bool) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func prepare(ctx context.Context, tree *spawn.Tree, data json.RawMessage, gotTrace profile.TraceParent) (func(context.Context, string) ([]engine.Block, error), error) {
	var f fixture
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if os.Getenv("WORKER_ALLOWED") != "fixture" || os.Getenv("AMBIENT_UNRELATED") != "" || os.Getenv("PATH") != "" || gotTrace != trace {
		return nil, errors.New("incorrect worker environment or trace")
	}
	cfg := tree.AgentConfig()
	if parentID, ok := cfg.AgentID.Parent(); !ok || parentID != cfg.ParentID {
		return nil, errors.New("worker bootstrap disagrees with generated lineage")
	}
	if err := f.signal("preparing"); err != nil {
		return nil, err
	}
	if f.Role == "prepare-fails" {
		return nil, errors.New("PRIVATE prepare error")
	}
	if f.Role == "prepare-waits" {
		<-ctx.Done()
		if err := f.signal("cleaned"); err != nil {
			return nil, err
		}
		return nil, ctx.Err()
	}
	return func(ctx context.Context, task string) ([]engine.Block, error) {
		if task != "assigned" {
			return nil, fmt.Errorf("wrong task")
		}
		if err := f.signal("started"); err != nil {
			return nil, err
		}
		var result []engine.Block
		var err error
		switch f.Role {
		case "unobserved-parent":
			if cfg.ObserveMessage != nil || tree.GroupID() != "" {
				return nil, errors.New("ungrouped worker acquired group scope")
			}
			result = []engine.Block{{Type: "text", Text: string(cfg.ParentID)}}
		case "observed-failure":
			if cfg.ObserveMessage == nil || tree.GroupID() != "host-group" || cfg.AgentID == "" || cfg.AgentID == cfg.ParentID {
				return nil, errors.New("missing worker identity or history observer")
			}
			key := engine.GroupAgentKey{GroupID: tree.GroupID(), AgentID: cfg.AgentID}
			cfg.ObserveMessage(ctx, key, engine.Message{Role: "user", Content: []engine.Block{{Type: "text", Text: string(cfg.ParentID)}}})
			if err := until(ctx, func() bool { return exists(filepath.Join(f.Dir, "release")) }); err != nil {
				return nil, err
			}
			cfg.ObserveMessage(ctx, key, engine.Message{Role: "assistant", Content: []engine.Block{{Type: "text", Text: "observed before failure"}}})
			err = errors.New("PRIVATE worker failure")
		case "warning-editor":
			result, err = tree.Spawn(ctx, f.child("warning-leaf"), task, gotTrace)
		case "warning-leaf":
			err = until(ctx, func() bool { return exists(filepath.Join(f.Dir, "release")) })
			tree.ReportIncompleteTrace()
			result = []engine.Block{{Type: "text", Text: "completed despite trace loss"}}
		case "editor":
			if tree.Depth() != 1 {
				return nil, errors.New("incorrect editor depth")
			}
			result, err = tree.Spawn(ctx, f.child("reviewer"), task, gotTrace)
		case "reviewer", "wait":
			if f.Role == "reviewer" {
				if tree.Depth() != 2 {
					return nil, errors.New("incorrect leaf depth")
				}
				if _, err := tree.Spawn(ctx, f.child("extra"), task, gotTrace); err == nil {
					return nil, errors.New("leaf spawned")
				}
			}
			err = until(ctx, func() bool { return exists(filepath.Join(f.Dir, "release")) })
			result = []engine.Block{{Type: "image", URI: "test://image"}, {Type: "text", Text: "completed"}}
		case "compliance":
			result = []engine.Block{{Type: "text", Text: os.Getenv("AGENTPLANE_COMPLIANCE")}}
		case "ok":
			result = []engine.Block{{Type: "image", URI: "test://image"}, {Type: "text", Text: "completed"}}
		case "fails":
			err = errors.New("PRIVATE task error")
		default:
			return nil, errors.New("unexpected role")
		}
		state := "finished"
		if err != nil {
			state = "stopped"
		}
		if markErr := f.signal(state); markErr != nil {
			return nil, markErr
		}
		return result, err
	}, nil
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case spawn.WorkerCommand:
			if os.Getenv("FIXTURE_PROTOCOL") == "other" {
				spawn.SetProtocolVersion(0)
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			err := spawn.Worker(ctx, prepare)
			stop()
			if err != nil {
				os.Exit(2)
			}
			os.Exit(0)
		case "__fixture_root":
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			t, err := spawn.NewRoot(ctx, os.Args[3], nil)
			if err != nil {
				os.Exit(3)
			}
			f := fixture{os.Args[2], "root"}
			go func() {
				_, _ = t.Spawn(ctx, f.child("editor"), "assigned", trace)
			}()
			<-ctx.Done()
			t.Close()
			stop()
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func wait(t *testing.T, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := until(ctx, ready); err != nil {
		t.Fatal(err)
	}
}

func pid(t *testing.T, f fixture, phase string) int {
	t.Helper()
	var n int
	wait(t, func() bool {
		data, err := os.ReadFile(f.file(phase))
		if err != nil {
			return false
		}
		n, err = strconv.Atoi(string(data))
		return err == nil && n > 0
	})
	return n
}

func TestOSRootLifetime(t *testing.T) {
	for _, policy := range []string{spawn.StopWithRoot, spawn.SurviveRoot} {
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL, syscall.SIGINT} {
			t.Run(policy+"/"+sig.String(), func(t *testing.T) {
				dir := t.TempDir()
				root := exec.Command(os.Args[0], "__fixture_root", dir, policy)
				root.Env = []string{"AMBIENT_UNRELATED=private-fixture"}
				if mode, ok := os.LookupEnv("AGENTPLANE_COMPLIANCE"); ok {
					root.Env = append(root.Env, "AGENTPLANE_COMPLIANCE="+mode)
				}
				root.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := root.Start(); err != nil {
					t.Fatal(err)
				}
				waited := false
				defer func() {
					_ = os.WriteFile(filepath.Join(dir, "release"), nil, 0600)
					if !waited {
						_ = root.Process.Kill()
						_ = root.Wait()
					}
				}()
				editor, reviewer := fixture{dir, "editor"}, fixture{dir, "reviewer"}
				pid(t, editor, "started")
				leaf := pid(t, reviewer, "started")
				group, err := syscall.Getpgid(leaf)
				if err != nil || (group == root.Process.Pid) != (policy == spawn.StopWithRoot) {
					t.Fatalf("unexpected child process group %d: %v", group, err)
				}
				target := root.Process.Pid
				if sig == syscall.SIGINT {
					target = -target
				}
				if err := syscall.Kill(target, sig); err != nil {
					t.Fatal(err)
				}
				err = root.Wait()
				waited = true
				if sig != syscall.SIGKILL && err != nil {
					t.Fatal(err)
				}
				want := "stopped"
				if policy == spawn.SurviveRoot {
					if exists(reviewer.file("stopped")) || exists(editor.file("stopped")) {
						t.Fatal("accepted descendant stopped with root")
					}
					if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
						t.Fatal(err)
					}
					want = "finished"
				}
				wait(t, func() bool { return exists(reviewer.file(want)) && exists(editor.file(want)) })
				if exists(filepath.Join(dir, "extra-started")) {
					t.Fatal("depth exceeded")
				}
			})
		}
	}
}

func TestCancellationAndReaping(t *testing.T) {
	t.Setenv("AMBIENT_UNRELATED", "private-fixture")
	tree, err := spawn.NewRoot(t.Context(), spawn.SurviveRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	for _, role := range []string{"prepare-waits", "wait"} {
		t.Run(role, func(t *testing.T) {
			f := fixture{t.TempDir(), role}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := tree.Spawn(ctx, f.child(role), "assigned", trace)
				done <- err
			}()
			phase := "started"
			if role == "prepare-waits" {
				phase = "preparing"
			}
			child := pid(t, f, phase)
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("caller saw %v", err)
			}
			if role == "wait" {
				if err := syscall.Kill(child, 0); err != nil {
					t.Fatal("accepted task terminated")
				}
				if err := os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				wait(t, func() bool { return exists(f.file("finished")) })
			} else {
				wait(t, func() bool { return exists(f.file("cleaned")) })
				if exists(f.file("started")) {
					t.Fatal("work ran before admission")
				}
			}
			wait(t, func() bool { return errors.Is(syscall.Kill(child, 0), syscall.ESRCH) })
		})
	}
}

// A host runner can also pass its scope explicitly from a custom handler.
// The live host drains accepted work even if its original caller leaves.
func TestGroupedWorkerAfterCallerCancellation(t *testing.T) {
	tree, err := spawn.NewRoot(t.Context(), spawn.SurviveRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	parent := engine.NewAgentID()
	key := engine.GroupAgentKey{GroupID: "host-group", AgentID: parent}
	ctx, cancel := context.WithCancel(engine.WithGroupAgent(t.Context(), key))
	defer cancel()
	history := engine.NewGroupHistory(1, 4)
	ctx = engine.WithMessageObserver(ctx, func(obsCtx context.Context, key engine.GroupAgentKey, msg engine.Message) {
		if err := obsCtx.Err(); err != nil {
			t.Errorf("observer context for %q = %v after caller cancellation, want live", msg.Role, err)
		}
		history.Record(key, msg)
	})
	f := fixture{t.TempDir(), "observed-failure"}
	done := make(chan error, 1)
	go func() {
		_, err := tree.Spawn(ctx, f.child(f.Role), "assigned", trace)
		done <- err
	}()
	wait(t, func() bool { return len(history.GroupMessages(key.GroupID)) == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("spawn returned %v after cancellation", err)
	}
	if err := os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	wait(t, func() bool { return len(history.GroupMessages(key.GroupID)) == 2 })
	rows := history.GroupMessages(key.GroupID)
	if rows[0].Key != rows[1].Key || rows[0].Key.AgentID == parent || rows[0].Message.Content[0].Text != string(parent) || rows[1].Message.Content[0].Text != "observed before failure" {
		t.Fatalf("unexpected grouped worker observations: %+v", rows)
	}
	wait(t, func() bool { return exists(f.file("stopped")) })
}

// A host observer blocked in context-aware I/O must not outlive the tree and
// keep an exited worker unreaped.
func TestCloseCancelsBlockedObserver(t *testing.T) {
	tree, err := spawn.NewRoot(t.Context(), spawn.StopWithRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	entered := make(chan context.Context, 1)
	scope := engine.WithGroupAgent(t.Context(), engine.GroupAgentKey{GroupID: "host-group", AgentID: engine.NewAgentID()})
	scope = engine.WithMessageObserver(scope, func(ctx context.Context, _ engine.GroupAgentKey, msg engine.Message) {
		if msg.Role != "user" {
			return
		}
		entered <- ctx
		<-ctx.Done()
	})
	f := fixture{t.TempDir(), "observed-failure"}
	done := make(chan error, 1)
	go func() { _, err := tree.Spawn(scope, f.child(f.Role), "assigned", trace); done <- err }()
	var observerCtx context.Context
	select {
	case observerCtx = <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker observation did not arrive")
	}
	child := pid(t, f, "started")
	tree.Close()
	select {
	case <-observerCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("observer context not cancelled within 1s of tree.Close")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Spawn() after tree.Close = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Spawn did not return within 1s of tree.Close")
	}
	wait(t, func() bool { return errors.Is(syscall.Kill(child, 0), syscall.ESRCH) })
}

func TestUngroupedSpawnParent(t *testing.T) {
	tree, err := spawn.NewRoot(t.Context(), spawn.StopWithRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	f := fixture{t.TempDir(), "unobserved-parent"}
	host := engine.NewAgentID()
	for _, tc := range []struct {
		ctx  context.Context
		want engine.AgentID
	}{
		{t.Context(), tree.AgentConfig().AgentID},
		{engine.WithGroupAgent(t.Context(), engine.GroupAgentKey{AgentID: host}), host},
	} {
		reply, err := tree.Spawn(tc.ctx, f.child(f.Role), "assigned", trace)
		if err != nil || len(reply) != 1 || reply[0].Text != string(tc.want) {
			t.Fatalf("worker returned %+v, %v; want parent %q", reply, err, tc.want)
		}
	}
}

func TestTaskResultAndAdmission(t *testing.T) {
	if _, err := spawn.NewRoot(t.Context(), "wrong", nil); err == nil {
		t.Fatal("unknown policy accepted")
	}
	root, err := spawn.NewRoot(t.Context(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f := fixture{t.TempDir(), "ok"}
	got, err := root.Spawn(t.Context(), f.child("ok"), "assigned", trace)
	if err != nil || len(got) != 2 || got[0].URI != "test://image" || got[1].Text != "completed" {
		t.Fatalf("%v %v", got, err)
	}
	for _, role := range []string{"prepare-fails", "fails"} {
		_, err := root.Spawn(t.Context(), f.child(role), "assigned", trace)
		if err == nil || err.Error() == "PRIVATE task error" || err.Error() == "PRIVATE prepare error" {
			t.Fatalf("wrong outcome for %s: %v", role, err)
		}
	}
	root.Close()
	if _, err := root.Spawn(t.Context(), f.child("ok"), "assigned", trace); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestWorkerRejectsOtherProtocol(t *testing.T) {
	root, err := spawn.NewRoot(t.Context(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f := fixture{t.TempDir(), "ok"}
	child := f.child("ok")
	child.Env = append(child.Env, "FIXTURE_PROTOCOL=other")
	if _, err := root.Spawn(t.Context(), child, "assigned", trace); !errors.Is(err, spawn.ErrWorkerProtocol) {
		t.Fatalf("protocol mismatch = %v", err)
	}
	if exists(f.file("preparing")) {
		t.Fatal("mismatched worker prepared the task")
	}
}

// Embedded hosts may cancel their process context without immediately closing
// their Tree. The broadcast still reaches accepted workers at every depth.
func TestRootContextCancellationBeforeClose(t *testing.T) {
	for _, policy := range []string{spawn.StopWithRoot, spawn.SurviveRoot} {
		t.Run(policy, func(t *testing.T) {
			host, cancel := context.WithCancel(t.Context())
			defer cancel()
			tree, err := spawn.NewRoot(host, policy, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tree.Close()
			dir := t.TempDir()
			f := fixture{dir, "editor"}
			leaf := fixture{dir, "reviewer"}
			done := make(chan error, 1)
			go func() {
				_, err := tree.Spawn(t.Context(), f.child("editor"), "assigned", trace)
				done <- err
			}()
			editorPID := pid(t, f, "started")
			pid(t, leaf, "started")
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("active root wait: %v", err)
			}
			want := "stopped"
			if policy == spawn.SurviveRoot {
				if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				want = "finished"
			}
			wait(t, func() bool { return exists(leaf.file(want)) && exists(f.file(want)) })
			wait(t, func() bool { return errors.Is(syscall.Kill(editorPID, 0), syscall.ESRCH) })
		})
	}
}

func TestNestedTraceLossStatus(t *testing.T) {
	for _, disconnected := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnected=%t", disconnected), func(t *testing.T) {
			warned := make(chan struct{}, 1)
			loggerRelease := make(chan struct{})
			defer close(loggerRelease)
			tree, err := spawn.NewRoot(t.Context(), spawn.SurviveRoot, func() {
				warned <- struct{}{}
				<-loggerRelease // A slow operator log must not hold the task reply.
			})
			if err != nil {
				t.Fatal(err)
			}
			defer tree.Close()
			dir := t.TempDir()
			f := fixture{dir, "warning-editor"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				result, err := tree.Spawn(ctx, f.child(f.Role), "assigned", trace)
				if err == nil && (len(result) != 1 || result[0].Text != "completed despite trace loss") {
					err = errors.New("trace warning changed the result")
				}
				done <- err
			}()
			pid(t, fixture{dir, "warning-leaf"}, "started")
			if disconnected {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if !disconnected {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("trace warning blocked the task result")
				}
			}
			select {
			case <-warned:
			case <-time.After(5 * time.Second):
				t.Fatal("live root missed leaf trace loss")
			}
		})
	}
}

func TestWorkerInheritsRootCompliance(t *testing.T) {
	t.Setenv("AGENTPLANE_COMPLIANCE", "off")
	tree, err := spawn.NewRoot(t.Context(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	f := fixture{Dir: t.TempDir()}
	child := f.child("compliance")
	child.Env = append(child.Env, "AGENTPLANE_COMPLIANCE=true")
	reply, err := tree.Spawn(t.Context(), child, "assigned", trace)
	if err != nil || len(reply) != 1 || reply[0].Text != "false" {
		t.Fatalf("worker compliance = %+v, %v", reply, err)
	}
}
