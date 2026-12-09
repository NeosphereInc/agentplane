package mcptools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/mcptools/sandboxdriver"
)

func TestRunnerUsesGroupAgentWorkspace(t *testing.T) {
	const read, write = "sandbox_read_file", "sandbox_write_file"
	const denied = "Workspace file operation failed."
	const path = `{"path":"draft.txt"}`
	var bindings mcptools.SandboxBindings
	both := mcptools.SandboxPermissions{Read: true, Write: true}
	reader := mcptools.SandboxPermissions{Read: true}
	session := sandboxSession(t, &bindings, both, read, write)
	tools, err := mcptools.Discover(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	// Forward the test's tool call through the runner and return its MCP result.
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "tool" {
			return []engine.Block{{Type: "text", Text: last.Content[0].Text}}, nil
		}
		name, args, _ := strings.Cut(last.Content[0].Text, " ")
		return []engine.Block{{Type: "tool_use", ID: "call", Name: name, Input: json.RawMessage(args)}}, nil
	})
	client := engine.NewLocalClient()
	addAgent := func(parentID engine.AgentID) *engine.Runner {
		t.Helper()
		r, err := client.AddAgent(engine.Config{ParentID: parentID, Model: model, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		return r
	}
	writer := addAgent("")
	reviewer := addAgent(writer.AgentID())
	if parentID, ok := reviewer.AgentID().Parent(); !ok || parentID != writer.AgentID() {
		t.Fatalf("reviewer ID %q does not encode writer %q as its parent", reviewer.AgentID(), writer.AgentID())
	}
	caller := addAgent("")
	open := func(content string) *sandboxdriver.Workspace {
		t.Helper()
		w, err := sandboxdriver.OpenLocal(t.Context(), t.TempDir(), filepath.Join(t.TempDir(), "keys"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { w.Close() })
		if err := w.WriteFile(t.Context(), "draft.txt", content); err != nil {
			t.Fatal(err)
		}
		return w
	}
	first, second := open("first draft"), open("second draft")
	bind := func(group string, runner *engine.Runner, w *sandboxdriver.Workspace, grant mcptools.SandboxPermissions) {
		t.Helper()
		release, err := bindings.Bind(engine.GroupAgentKey{GroupID: group, AgentID: runner.AgentID()}, w, grant)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
	bind("first", writer, first, both)
	bind("second", writer, second, reader)
	check := func(t *testing.T, target *engine.Runner, group, name, args, want string) {
		t.Helper()
		// Every request starts with Writer's first-group context; the receiving
		// runner must establish its own scope even if it has no binding.
		parent := engine.WithGroupAgent(t.Context(), engine.GroupAgentKey{GroupID: "first", AgentID: writer.AgentID()})
		got, err := caller.Query(parent, string(target.AgentID()), group, name+" "+args)
		if err != nil || got.Text != want {
			t.Fatalf("%s/%s %s(%s) = %q, %v; want %q", group, target.AgentID(), name, args, got.Text, err, want)
		}
	}
	// Writer can read and write here. Its child needs a separate grant for either operation.
	check(t, reviewer, "first", read, path, denied)
	check(t, reviewer, "first", write, `{"path":"draft.txt","content":"denied"}`, denied)
	check(t, writer, "first", read, path, "first draft")
	bind("first", reviewer, first, reader)
	t.Run("groups", func(t *testing.T) {
		t.Run("first", func(t *testing.T) {
			t.Parallel()
			check(t, writer, "first", write, `{"path":"draft.txt","content":"revised"}`, "File written.")
			check(t, reviewer, "first", read, path, "revised")
			check(t, reviewer, "first", write, `{"path":"draft.txt","content":"denied"}`, denied)
			check(t, writer, "first", read, path, "revised")
		})
		t.Run("second", func(t *testing.T) {
			t.Parallel()
			check(t, writer, "second", write, `{"path":"draft.txt","content":"denied"}`, denied)
			check(t, writer, "second", read, path, "second draft")
			check(t, reviewer, "second", read, path, denied)
			check(t, reviewer, "second", write, `{"path":"draft.txt","content":"denied"}`, denied)
			forged := fmt.Sprintf(`{"path":"draft.txt","group_id":"first","agent_id":%q}`, writer.AgentID())
			check(t, writer, "second", read, forged, "Invalid workspace file arguments.")
		})
	})
	// Direct MCP access supplies no trusted turn context.
	if got := sandboxCall(t, t.Context(), session, read, map[string]any{"path": "draft.txt"}, false); got != denied {
		t.Errorf("unscoped MCP read = %q, want %q", got, denied)
	}
}

func TestSandboxBindingLifetime(t *testing.T) {
	var bindings mcptools.SandboxBindings
	workspace := &sandboxFixture{root: sandboxRoot(t), actor: "writer"}
	key := engine.GroupAgentKey{GroupID: "group", AgentID: engine.NewAgentID()}
	grant := mcptools.SandboxPermissions{Write: true}
	var missing *sandboxFixture
	for _, w := range []mcptools.SandboxWorkspace{nil, missing} {
		if _, err := bindings.Bind(key, w, grant); err == nil {
			t.Errorf("Bind accepted absent workspace %T", w)
		}
	}
	for _, invalid := range []engine.GroupAgentKey{{GroupID: "group"}, {AgentID: key.AgentID}} {
		if _, err := bindings.Bind(invalid, workspace, grant); err == nil {
			t.Errorf("Bind accepted incomplete key %+v", invalid)
		}
	}
	release, err := bindings.Bind(key, workspace, grant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bindings.Bind(key, workspace, grant); err == nil {
		t.Fatal("Bind replaced an existing assignment")
	}
	release()
	ctx := engine.WithGroupAgent(t.Context(), key)
	if err := bindings.WriteFile(ctx, "draft.txt", "revoked"); err == nil || len(workspace.calls) != 0 {
		t.Fatalf("released binding wrote: err=%v, backend calls=%v", err, workspace.calls)
	}
	rebind, err := bindings.Bind(key, workspace, grant)
	if err != nil {
		t.Fatal(err)
	}
	defer rebind()
	release()
	if err := bindings.WriteFile(ctx, "draft.txt", "rebound"); err != nil {
		t.Fatalf("second release of old binding revoked replacement: %v", err)
	}
}
