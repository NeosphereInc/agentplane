package mcptools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/spawn"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ErrSandboxToolGrant reports a known host configuration conflict without exposing credentials.
var ErrSandboxToolGrant = errors.New("worker sandbox permissions require a separately scoped MCP endpoint and credential")

// AgentSpec is the child definition a parent supplies with one delegated task.
type AgentSpec struct {
	Prompt string `json:"prompt"`
}

// NewSpawnServer offers task delegation when run is non-nil.
func NewSpawnServer(run func(context.Context, AgentSpec, string) ([]engine.Block, error)) *server.MCPServer {
	s := server.NewMCPServer("agents", "1", server.WithToolCapabilities(false))
	if run == nil {
		return s
	}
	nonblank := map[string]any{"type": "string", "minLength": 1, "pattern": `\S`}
	agent := map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"prompt"},
		"properties": map[string]any{"prompt": nonblank},
	}
	schema, _ := json.Marshal(map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"agent", "task"},
		"properties": map[string]any{"agent": agent, "task": nonblank},
	})
	s.AddTool(mcp.NewToolWithRawSchema("spawn_agent", "Define a child agent, delegate one task to it, and wait for its reply.", schema),
		func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agent, task, ok := spawnArguments(r.GetArguments())
			if !ok {
				return mcp.NewToolResultError("Provide only an agent prompt and a nonempty task."), nil
			}
			blocks, err := run(ctx, agent, task)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, ErrSandboxToolGrant) {
					return mcp.NewToolResultError(ErrSandboxToolGrant.Error()), nil
				}
				if errors.Is(err, spawn.ErrWorkerProtocol) {
					return mcp.NewToolResultError(spawn.ErrWorkerProtocol.Error()), nil
				}
				// Provider errors can include response contents and credentials.
				return mcp.NewToolResultError("The delegated agent could not complete its task."), nil
			}
			result := &mcp.CallToolResult{}
			hasMedia := slices.ContainsFunc(blocks, func(b engine.Block) bool { return b.Type != "text" })
			for _, block := range blocks {
				part, err := spawnContent(block)
				if err != nil {
					return mcp.NewToolResultError("The delegated agent returned unsupported content."), nil
				}
				if text, ok := part.(mcp.TextContent); ok && hasMedia {
					// Keep captions with their attachments and make the child's text
					// available for the parent model's continuation.
					text.Annotations = &mcp.Annotations{Audience: []mcp.Role{mcp.RoleAssistant, mcp.RoleUser}}
					part = text
				}
				result.Content = append(result.Content, part)
			}
			return result, nil
		})
	return s
}

func spawnArguments(args map[string]any) (AgentSpec, string, bool) {
	obj, _ := args["agent"].(map[string]any)
	task, _ := args["task"].(string)
	if len(args) != 2 || strings.TrimSpace(task) == "" {
		return AgentSpec{}, "", false
	}
	prompt, _ := obj["prompt"].(string)
	if len(obj) != 1 || strings.TrimSpace(prompt) == "" {
		return AgentSpec{}, "", false
	}
	return AgentSpec{Prompt: prompt}, task, true
}

// A link may have a known display category but no known concrete MIME type.
const unknownSpawnMIME = "Delegated media reference with an unspecified MIME type"

func spawnContent(b engine.Block) (mcp.Content, error) {
	if b.Type == "text" {
		return mcp.NewTextContent(b.Text), nil
	}
	switch b.Type {
	case "image", "audio", "video":
	default:
		return nil, errors.New("invalid public content")
	}
	if b.MIMEType != "" && !strings.HasPrefix(strings.ToLower(b.MIMEType), b.Type+"/") {
		return nil, errors.New("media kind conflicts with MIME type")
	}
	if b.URI != "" {
		if len(b.Data) > 0 {
			return nil, errors.New("media has bytes and a reference")
		}
		if b.MIMEType == "" {
			return mcp.NewResourceLink(b.URI, b.Type, unknownSpawnMIME, b.Type+"/*"), nil
		}
		return mcp.NewResourceLink(b.URI, b.Type, "", b.MIMEType), nil
	}
	if b.MIMEType == "" || len(b.Data) == 0 {
		return nil, errors.New("invalid inline media")
	}
	encoded := base64.StdEncoding.EncodeToString(b.Data)
	switch b.Type {
	case "image":
		return mcp.NewImageContent(encoded, b.MIMEType), nil
	case "audio":
		return mcp.NewAudioContent(encoded, b.MIMEType), nil
	default:
		return mcp.NewEmbeddedResource(mcp.BlobResourceContents{URI: "urn:agent-engine:video", MIMEType: b.MIMEType, Blob: encoded}), nil
	}
}
