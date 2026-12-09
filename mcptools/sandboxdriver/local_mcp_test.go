package sandboxdriver_test

import (
	"testing"

	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/mcptools/sandboxdriver"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

func openLocalSession(t *testing.T, root string, grant mcptools.SandboxPermissions) *client.Client {
	t.Helper()
	workspace, err := sandboxdriver.Open(t.Context(), "", "", root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workspace.Close() })
	return newSandboxSession(t, workspace, grant)
}

func newSandboxSession(t *testing.T, workspace mcptools.SandboxWorkspace, grant mcptools.SandboxPermissions) *client.Client {
	t.Helper()
	session, err := client.NewInProcessClient(mcptools.NewSandboxServer(workspace, grant))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	if err := session.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "workspace-test", Version: "1"}
	if _, err := session.Initialize(t.Context(), init); err != nil {
		t.Fatal(err)
	}
	return session
}

func requireToolText(t *testing.T, session *client.Client, req mcp.CallToolRequest, want string) {
	t.Helper()
	reply, err := session.CallTool(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if reply.IsError || len(reply.Content) != 1 {
		t.Fatalf("%s returned %+v", req.Params.Name, reply)
	}
	if got, ok := reply.Content[0].(mcp.TextContent); !ok || got.Text != want {
		t.Fatalf("%s returned %#v, want %q", req.Params.Name, reply.Content[0], want)
	}
}

func writeDraft(text string) mcp.CallToolRequest {
	return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "sandbox_write_file", Arguments: map[string]any{"path": "draft.txt", "content": text}}}
}

func readDraft() mcp.CallToolRequest {
	return mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "sandbox_read_file", Arguments: map[string]any{"path": "draft.txt"}}}
}

func TestLocalMCPReopensIsolatedDrafts(t *testing.T) {
	// Exercise the public default key location in an isolated account.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	roots := []string{t.TempDir(), t.TempDir()}
	drafts := []string{"原稿\r\n", "separate draft 🌿\n"}
	// Completing this subtest closes both writer sessions and directory handles.
	t.Run("writers", func(t *testing.T) {
		for i, root := range roots {
			writer := openLocalSession(t, root, mcptools.SandboxPermissions{Write: true})
			requireToolText(t, writer, writeDraft(drafts[i]), "File written.")
		}
	})
	for i, root := range roots {
		reader := openLocalSession(t, root, mcptools.SandboxPermissions{Read: true})
		tools, err := reader.ListTools(t.Context(), mcp.ListToolsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if len(tools.Tools) != 1 || tools.Tools[0].Name != "sandbox_read_file" {
			t.Fatalf("reviewer discovered %+v", tools.Tools)
		}
		requireToolText(t, reader, readDraft(), drafts[i])
		if reply, err := reader.CallTool(t.Context(), writeDraft("overwrite")); err == nil && !reply.IsError {
			t.Fatal("reviewer write succeeded")
		}
		requireToolText(t, reader, readDraft(), drafts[i])
	}
}
