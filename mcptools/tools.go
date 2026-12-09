// Package mcptools binds the tools of a connected MCP server to an agent.
package mcptools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/NeosphereInc/agentplane"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// Discover lists tools on an initialized client. Its caller owns the session
// and keeps it open while the agent uses the returned tools.
func Discover(ctx context.Context, session *client.Client) ([]engine.Tool, error) {
	list, err := session.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return nil, err
	}
	tools := make([]engine.Tool, 0, len(list.Tools))
	for _, tool := range list.Tools {
		schema := tool.RawInputSchema
		if len(schema) == 0 {
			schema, err = json.Marshal(tool.InputSchema)
			if err != nil {
				return nil, err
			}
		}
		call := func(ctx context.Context, args json.RawMessage) (engine.ToolResult, error) {
			response, err := session.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool.Name, Arguments: args}})
			if err != nil {
				return engine.ToolResult{}, err
			}
			result, err := toolContent(response.Content)
			if err == nil && response.IsError {
				var diagnostic []string
				for _, b := range result.Content {
					if b.Type == "text" && b.Text != "" {
						diagnostic = append(diagnostic, b.Text)
					}
				}
				if len(diagnostic) == 0 {
					err = fmt.Errorf("%s reported a tool error", tool.Name)
				} else {
					err = fmt.Errorf("%s: %s", tool.Name, strings.Join(diagnostic, "\n"))
				}
			}
			return result, err
		}
		tools = append(tools, engine.Tool{
			ToolDefinition: engine.ToolDefinition{Name: tool.Name, Description: tool.Description, InputSchema: schema},
			CallContent:    call,
			Call: func(ctx context.Context, args json.RawMessage) (string, error) {
				result, err := call(ctx, args)
				if err != nil {
					return "", err
				}
				var text []string
				for _, b := range result.Content {
					if b.Type != "text" {
						return "", fmt.Errorf("%s returned %s to a text-only caller", tool.Name, b.Type)
					}
					text = append(text, b.Text)
				}
				if len(result.Output) > 0 {
					return "", fmt.Errorf("%s returned user-visible output to a text-only caller", tool.Name)
				}
				return strings.Join(text, "\n"), nil
			},
		})
	}
	return tools, nil
}

// Unannotated text feeds the model. Unannotated media goes to the recipient;
// a short receipt lets a text-only model continue even when no tool text exists.
func toolContent(parts []mcp.Content) (engine.ToolResult, error) {
	var result engine.ToolResult
	var receipts []engine.Block
	for _, part := range parts {
		b, ann, err := contentBlock(part)
		if err != nil {
			return engine.ToolResult{}, err
		}
		if ann == nil || len(ann.Audience) == 0 {
			if b.Type == "text" {
				result.Content = append(result.Content, b)
			} else {
				result.Output = append(result.Output, b)
				receipts = append(receipts, engine.Block{Type: "text", Text: "Tool returned " + b.MIMEType})
			}
			continue
		}
		if slices.Contains(ann.Audience, mcp.RoleAssistant) {
			result.Content = append(result.Content, b)
		}
		if slices.Contains(ann.Audience, mcp.RoleUser) {
			result.Output = append(result.Output, b)
		}
	}
	if len(result.Content) == 0 {
		result.Content = receipts
	}
	return result, nil
}

func contentBlock(part mcp.Content) (engine.Block, *mcp.Annotations, error) {
	var ann *mcp.Annotations
	var kind, mimeType, encoded, uri string
	switch p := part.(type) {
	case mcp.TextContent:
		return engine.Block{Type: "text", Text: p.Text}, p.Annotations, nil
	case mcp.ImageContent:
		ann, kind, mimeType, encoded = p.Annotations, "image", p.MIMEType, p.Data
	case mcp.AudioContent:
		ann, kind, mimeType, encoded = p.Annotations, "audio", p.MIMEType, p.Data
	case mcp.ResourceLink:
		ann, mimeType, uri = p.Annotations, p.MIMEType, p.URI
		if p.Description == unknownSpawnMIME && (p.Name == "image" || p.Name == "audio" || p.Name == "video") && mimeType == p.Name+"/*" {
			return engine.Block{Type: p.Name, URI: uri}, ann, nil
		}
	case mcp.EmbeddedResource:
		ann = p.Annotations
		switch res := p.Resource.(type) {
		case mcp.TextResourceContents:
			return engine.Block{Type: "text", Text: res.Text}, ann, nil
		case mcp.BlobResourceContents:
			mimeType, encoded = res.MIMEType, res.Blob
		default:
			return engine.Block{}, nil, fmt.Errorf("unsupported embedded MCP resource %T", res)
		}
	default:
		return engine.Block{}, nil, fmt.Errorf("unsupported MCP content %T", part)
	}
	media, _, _ := strings.Cut(mimeType, "/")
	if (media != "image" && media != "audio" && media != "video") || (kind != "" && kind != media) {
		return engine.Block{}, nil, fmt.Errorf("unsupported MCP media type %q", mimeType)
	}
	b := engine.Block{Type: media, MIMEType: mimeType, URI: uri}
	if uri == "" {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(data) == 0 {
			return engine.Block{}, nil, fmt.Errorf("invalid MCP %s data", media)
		}
		b.Data = data
	}
	return b, ann, nil
}
