package mcptools_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// The fixture's root confines filesystem operations. Its host binds an actor
// and authorizes each operation independently of the MCP tool registry.
type sandboxFixture struct {
	root  *os.Root
	actor string
	calls []string
}

func (f *sandboxFixture) ReadFile(_ context.Context, path string) (string, error) {
	f.calls = append(f.calls, "read "+path)
	if f.actor == "reviewer" && path == "private.txt" {
		return "unreleased partial file", errors.New("private backend diagnostic")
	}
	b, err := f.root.ReadFile(path)
	return string(b), err
}

func (f *sandboxFixture) WriteFile(_ context.Context, path, content string) error {
	f.calls = append(f.calls, "write "+path)
	if f.actor != "writer" {
		return errors.New("private backend diagnostic")
	}
	return f.root.WriteFile(path, []byte(content), 0600)
}

func sandboxRoot(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

func sandboxSession(t *testing.T, workspace mcptools.SandboxWorkspace, grant mcptools.SandboxPermissions, want ...string) *client.Client {
	t.Helper()
	s, err := client.NewInProcessClient(mcptools.NewSandboxServer(workspace, grant))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err = s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
	if _, err = s.Initialize(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListTools(t.Context(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		required := []string{"path"}
		if tool.Name == "sandbox_write_file" {
			required = append(required, "content")
		}
		if len(tool.InputSchema.Properties) != len(required) || !slices.Equal(tool.InputSchema.Required, required) {
			t.Fatalf("unexpected %s schema: %+v", tool.Name, tool.InputSchema)
		}
		for _, key := range required {
			field, ok := tool.InputSchema.Properties[key].(map[string]any)
			if !ok || field["type"] != "string" {
				t.Fatalf("unexpected %s.%s schema", tool.Name, key)
			}
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Fatalf("listed %v, want %v", names, want)
	}
	return s
}

func sandboxCall(t *testing.T, ctx context.Context, s *client.Client, tool string, args map[string]any, allowed bool) string {
	t.Helper()
	resp, err := s.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool, Arguments: args}})
	if err != nil {
		if allowed {
			t.Fatalf("%s: %v", tool, err)
		}
		return err.Error()
	}
	if resp.IsError == allowed || len(resp.Content) != 1 {
		t.Fatalf("%s: unexpected result %+v", tool, resp)
	}
	part, ok := resp.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("%s returned %T", tool, resp.Content[0])
	}
	return part.Text
}

type sandboxEvents []profile.Event

func (s *sandboxEvents) Record(e profile.Event) { *s = append(*s, e) }

func TestSandboxDelegationAndIsolation(t *testing.T) {
	const read, write = "sandbox_read_file", "sandbox_write_file"
	root := sandboxRoot(t)
	if err := root.Mkdir("drafts", 0700); err != nil {
		t.Fatal(err)
	}
	owner := &sandboxFixture{root: root, actor: "writer"}
	reviewer := &sandboxFixture{root: root, actor: "reviewer"}
	grant := mcptools.SandboxPermissions{Read: true, Write: true}
	writer := sandboxSession(t, owner, grant, read, write)
	reader := sandboxSession(t, reviewer, mcptools.SandboxPermissions{Read: true}, read)
	var events sandboxEvents
	profiler := profile.New(&events)
	profiler.SetEnabled(true)
	ctx := profile.WithProfiler(t.Context(), profiler)
	path := map[string]any{"path": "drafts/version 1.txt"}
	content := map[string]any{"path": path["path"], "content": "unreleased draft"}
	if got := sandboxCall(t, ctx, writer, write, content, true); got != "File written." {
		t.Fatal(got)
	}
	if got := sandboxCall(t, ctx, reader, read, path, true); got != "unreleased draft" {
		t.Fatal(got)
	}
	sandboxCall(t, ctx, reader, write, map[string]any{"path": path["path"], "content": "overwrite"}, false)
	if got := sandboxCall(t, ctx, writer, read, path, true); got != "unreleased draft" {
		t.Fatal("denial changed the draft")
	}
	if !slices.Equal(reviewer.calls, []string{"read drafts/version 1.txt"}) || !slices.Equal(owner.calls, []string{"write drafts/version 1.txt", "read drafts/version 1.txt"}) {
		t.Fatal("incorrect backend dispatch", owner.calls, reviewer.calls)
	}
	if got := sandboxCall(t, ctx, reader, read, map[string]any{"path": "private.txt"}, false); got != "Workspace file operation failed." {
		t.Fatal("backend diagnostic or partial content escaped", got)
	}
	other := &sandboxFixture{root: sandboxRoot(t), actor: "writer"}
	separate := sandboxSession(t, other, grant, read, write)
	if got := sandboxCall(t, ctx, separate, read, path, false); got != "Workspace file operation failed." {
		t.Fatal("separate workspace contained draft", got)
	}
	// A failed backend operation keeps its valid input path. An invalid path
	// never reaches the workspace and contributes no attributes to its span.
	sandboxCall(t, ctx, writer, read, map[string]any{"path": "../outside"}, false)
	sandboxCall(t, ctx, writer, write, map[string]any{"path": "/outside", "content": "unreleased"}, false)
	want := []struct {
		name, path string
		failed     bool
	}{
		{"sandbox.write", "drafts/version 1.txt", false},
		{"sandbox.read", "drafts/version 1.txt", false},
		{"sandbox.read", "drafts/version 1.txt", false},
		{"sandbox.read", "private.txt", true},
		{"sandbox.read", "drafts/version 1.txt", true},
		{"sandbox.read", "", true},
		{"sandbox.write", "", true},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d sandbox spans, want %d", len(events), len(want))
	}
	for i, w := range want {
		var attrs map[string]string
		if w.path != "" {
			attrs = map[string]string{"path": w.path}
		}
		if e := events[i]; e.Name != w.name || e.Failed != w.failed || !maps.Equal(e.Attributes, attrs) {
			t.Fatalf("unexpected sandbox span %d: %+v", i, e)
		}
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{root.Name(), "outside", "unreleased", "private backend diagnostic"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("operation arguments or errors entered trace")
		}
	}
}

func TestSandboxArgumentsAndPermissions(t *testing.T) {
	const read, write = "sandbox_read_file", "sandbox_write_file"
	both := mcptools.SandboxPermissions{Read: true, Write: true}
	f := &sandboxFixture{root: sandboxRoot(t), actor: "writer"}
	ctx := t.Context()
	session := sandboxSession(t, f, both, read, write)
	for _, path := range []string{"", ".", "..", "../draft", "/draft", "dir/../draft", "dir/./draft", "dir//draft", "draft/", "a\x00b", `dir\file`, "C:/draft", "C:relative"} {
		sandboxCall(t, ctx, session, read, map[string]any{"path": path}, false)
		sandboxCall(t, ctx, session, write, map[string]any{"path": path, "content": "new"}, false)
	}
	for _, args := range []map[string]any{{}, {"path": 42}, {"path": "draft", "provider": "alternate"}, {"path": "draft", "credential": "fixture"}, {"path": "draft", "content": "x"}} {
		sandboxCall(t, ctx, session, read, args, false)
	}
	for _, args := range []map[string]any{{"path": "draft"}, {"path": "draft", "content": nil}, {"path": "draft", "content": "new", "identity": "owner"}} {
		sandboxCall(t, ctx, session, write, args, false)
	}
	if len(f.calls) != 0 {
		t.Fatalf("invalid arguments reached workspace: %v", f.calls)
	}
	// A syntactically valid path still requires confinement at the backend.
	outside := filepath.Join(t.TempDir(), "separate.txt")
	if err := os.WriteFile(outside, []byte("other workspace"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.root.Symlink(outside, "linked"); err != nil {
		t.Fatal(err)
	}
	if got := sandboxCall(t, ctx, session, read, map[string]any{"path": "linked"}, false); got != "Workspace file operation failed." {
		t.Fatal("read disclosed external file", got)
	}
	if got := sandboxCall(t, ctx, session, write, map[string]any{"path": "linked", "content": "edit"}, false); got != "Workspace file operation failed." {
		t.Fatal("write escaped root", got)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "other workspace" {
		t.Fatal("outside file changed", err)
	}
	if err := f.root.WriteFile("binary", []byte{0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	if got := sandboxCall(t, ctx, session, read, map[string]any{"path": "binary"}, false); got != "Workspace file operation failed." {
		t.Fatal(got)
	}
	writeOnly := sandboxSession(t, f, mcptools.SandboxPermissions{Write: true}, write)
	sandboxCall(t, ctx, writeOnly, write, map[string]any{"path": "draft", "content": ""}, true)
	sandboxCall(t, ctx, writeOnly, read, map[string]any{"path": "draft"}, false)
	var absent *sandboxFixture
	for _, s := range []*client.Client{sandboxSession(t, f, mcptools.SandboxPermissions{}), sandboxSession(t, nil, both), sandboxSession(t, absent, both)} {
		sandboxCall(t, ctx, s, read, map[string]any{"path": "draft"}, false)
		sandboxCall(t, ctx, s, write, map[string]any{"path": "draft", "content": "x"}, false)
	}
}
