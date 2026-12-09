package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/profile"
)

func TestInvalidLocalSandboxConfig(t *testing.T) {
	for _, sandbox := range []string{
		`{}`, `{"root":"/tmp"}`, `{"root":"/tmp","permissions":[]}`,
		`{"root":"relative","permissions":["read"]}`,
		`{"root":"/tmp","permissions":["read"],"key_directory":"relative"}`,
		`{"root":"~/../escape","permissions":["read"]}`,
		`{"root":"~/","permissions":["read"]}`,
		`{"root":"/tmp","permissions":["read","read"]}`,
		`{"root":"/tmp","permissions":["execute"]}`,
		`{"root":"/tmp","permissions":["read"],"credential_env":"E2B_API_KEY"}`,
	} {
		if _, err := readConfig(`{"model":"fixture","sandbox":` + sandbox + `}`); err == nil {
			t.Errorf("accepted sandbox %s", sandbox)
		}
	}
}

type sandboxEvents []profile.Event

func (events *sandboxEvents) Record(e profile.Event) { *events = append(*events, e) }

func TestLocalSandboxReadsWithCallContextAndStaysAtRoot(t *testing.T) {
	// This fixture grants an existing plaintext draft to a read-only agent.
	t.Setenv("AGENTPLANE_COMPLIANCE", "off")
	dir := t.TempDir()
	sandbox := LocalSandboxConfig{Root: dir, Permissions: []string{"read"}}
	if err := os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("private draft"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "outside")); err != nil {
		t.Fatal(err)
	}
	tools, closeTools, err := sandbox.bind(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTools()
	if len(tools) != 1 || tools[0].Name != "sandbox_read_file" {
		t.Fatalf("unexpected sandbox tools: %v", tools)
	}
	var events sandboxEvents
	p := profile.New(&events)
	p.SetEnabled(true)
	ctx := profile.WithProfiler(t.Context(), p)
	text, err := tools[0].Call(ctx, json.RawMessage(`{"path":"draft.txt"}`))
	if err != nil || text != "draft" {
		t.Fatalf("read = %q, %v", text, err)
	}
	if !slices.ContainsFunc(events, func(e profile.Event) bool {
		return e.Name == "sandbox.read" && e.Attributes["path"] == "draft.txt"
	}) {
		t.Fatal("missing workspace-relative path on the sandbox read span")
	}
	if _, err := tools[0].Call(ctx, json.RawMessage(`{"path":"outside"}`)); err == nil {
		t.Fatal("read followed an outside symlink")
	}
	if _, _, err := sandbox.bind(ctx, tools); err == nil {
		t.Fatal("duplicate sandbox tool accepted")
	}
	parent, err := readConfig(`{"model":"fixture","allowed_worker_tools":[".*"]}`)
	if err != nil {
		t.Fatal(err)
	}
	parent.Sandbox = &sandbox
	external, release, err := parent.tools(ctx, true, nil)
	defer release()
	if err != nil {
		t.Fatal(err)
	}
	child, err := external.child(parent, mcptools.AgentSpec{Prompt: "review"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var plan workerPlan
	if err := json.Unmarshal(child.Config, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Agent.Sandbox != nil || len(plan.Grants) != 0 || strings.Contains(string(child.Config), dir) {
		t.Fatalf("worker inherited a local workspace: %s", child.Config)
	}
}

func TestOpenDoesNotMutateSharedConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	if err := os.Mkdir(filepath.Join(home, "workspace"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Model: "fixture", Sandbox: &LocalSandboxConfig{Root: "~/workspace", Permissions: []string{"read"}}}
	var calls sync.WaitGroup
	for range 4 {
		calls.Go(func() {
			r, err := Open(t.Context(), cfg)
			if err != nil {
				t.Error(err)
				return
			}
			if err := r.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	calls.Wait()
	if cfg.Sandbox.Root != "~/workspace" {
		t.Fatalf("Open changed root to %q", cfg.Sandbox.Root)
	}
}

func TestRuntimeCancellationAndWorkerSelection(t *testing.T) {
	// A worker found on PATH is never selected implicitly.
	path := t.TempDir()
	if err := os.WriteFile(filepath.Join(path, "agent-engine"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path)
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := Config{Model: "fixture"}
	r, err := Open(parent, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := r.AddTo(engine.NewLocalClient()); !errors.Is(err, context.Canceled) {
		t.Fatalf("AddTo after cancellation = %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.SpawnEnabled = true
	if _, err := Open(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "WithWorkerExecutable") {
		t.Fatalf("missing worker executable = %v", err)
	}
	if _, err := Open(t.Context(), cfg, WithWorkerExecutable("agent-engine")); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative worker executable = %v", err)
	}
}

func TestStartupRejectsInvalidCompliance(t *testing.T) {
	t.Setenv("AGENTPLANE_COMPLIANCE", "typo")
	_, hostErr := Open(t.Context(), Config{Model: "fixture"})
	for _, err := range []error{hostErr, RunWorker(t.Context())} {
		if err == nil || !strings.Contains(err.Error(), "AGENTPLANE_COMPLIANCE") {
			t.Fatalf("startup error = %v", err)
		}
	}
}

func TestHostUsesConfiguredWorkspaceKeyDirectory(t *testing.T) {
	t.Setenv("AGENTPLANE_COMPLIANCE", "on")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	root := filepath.Join(home, "work")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(`{"model":"fixture","sandbox":{"root":"~/work","key_directory":"~/private-keys","permissions":["read","write"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Open(t.Context(), cfg)
	if os.Geteuid() == 0 {
		if err == nil || !strings.Contains(err.Error(), "non-root") {
			t.Fatalf("root host startup = %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	var write engine.Tool
	for _, tool := range rt.tools {
		if tool.Name == "sandbox_write_file" {
			write = tool
		}
	}
	if write.Call == nil {
		t.Fatal("missing write tool")
	}
	if _, err := write.Call(t.Context(), json.RawMessage(`{"path":"draft","content":"sensitive text"}`)); err != nil {
		t.Fatal(err)
	}
	disk, err := os.ReadFile(filepath.Join(root, "draft"))
	if err != nil || len(disk) == 0 || strings.Contains(string(disk), "sensitive text") {
		t.Fatalf("file encryption check failed: %v", err)
	}
	keys, err := os.ReadDir(filepath.Join(home, "private-keys"))
	if err != nil || len(keys) != 1 {
		t.Fatalf("configured key directory: %d entries, %v", len(keys), err)
	}
}
