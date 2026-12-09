package mcptools_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestDiscoverAndCallTextTool(t *testing.T) {
	srv := server.NewMCPServer("greetings", "1")
	srv.AddTool(mcp.NewTool("hello", mcp.WithDescription("Greet a person"), mcp.WithString("name", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name := req.GetString("name", "")
			if name == "" {
				return mcp.NewToolResultError("name is required"), nil
			}
			return mcp.NewToolResultText("Hello " + name), nil
		})
	tool := discoverOne(t, srv)
	ctx := t.Context()
	var schema mcp.ToolInputSchema
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || schema.Properties["name"] == nil || tool.Name != "hello" || tool.Description != "Greet a person" {
		t.Fatalf("unexpected definition: %+v, %v", tool.ToolDefinition, err)
	}
	got, err := tool.Call(ctx, json.RawMessage(`{"name":"Ada"}`))
	if err != nil || got != "Hello Ada" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := tool.Call(ctx, json.RawMessage(`{}`)); err == nil || err.Error() != "hello: name is required" {
		t.Fatalf("tool diagnostic = %v", err)
	}
}

func discoverOne(t *testing.T, srv *server.MCPServer) engine.Tool {
	t.Helper()
	session, err := client.NewInProcessClient(srv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	ctx := t.Context()
	if err := session.Start(ctx); err != nil {
		t.Fatal(err)
	}
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
	if _, err := session.Initialize(ctx, req); err != nil {
		t.Fatal(err)
	}
	tools, err := mcptools.Discover(ctx, session)
	if err != nil || len(tools) != 1 {
		t.Fatalf("discovered %d tools: %v", len(tools), err)
	}
	return tools[0]
}
