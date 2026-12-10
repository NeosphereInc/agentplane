package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/NeosphereInc/agentplane/profile"
)

// Block carries text, image, audio, video, tool_use or tool_result. Media
// carries inline bytes with a MIME type or a URI with an optional MIME type.
// A tool_result carries model-facing Content and the tool_use ID and Name.
// Treat payloads as immutable.
type Block struct {
	Type     string
	Text     string
	ID       string
	Name     string
	Input    json.RawMessage
	IsError  bool
	MIMEType string
	Data     []byte
	URI      string
	Content  []Block
}

func (b Block) BlockType() string { return b.Type }

type Message struct {
	Role    string // user, assistant, or tool
	Content []Block
}

type Request struct {
	System   string
	Messages []Message
	Tools    []ToolDefinition
	Options  any // Provider-specific settings, such as together.Options. The engine passes it through unread.
}

// Model generates the next assistant message. Treat request data as read-only.
type Model interface {
	Generate(context.Context, Request) ([]Block, error)
}

type ModelFunc func(context.Context, Request) ([]Block, error)

func (f ModelFunc) Generate(ctx context.Context, req Request) ([]Block, error) {
	return f(ctx, req)
}

type ToolDefinition struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// ToolResult keeps model feedback separate from artifacts delivered to the
// recipient at this tool call. A block can be included in both.
type ToolResult struct {
	Content []Block
	Output  []Block
}

type Tool struct {
	ToolDefinition
	Call func(context.Context, json.RawMessage) (string, error)
	// CallContent takes precedence when set and supports media in either audience.
	CallContent func(context.Context, json.RawMessage) (ToolResult, error)
}

// Bind prepares the registered tool's typed execution body. Both hosts keep
// the original error and choose their own transport-specific representation.
func (t Tool) Bind() profile.RecordedFunction[json.RawMessage, ToolResult] {
	if t.CallContent != nil {
		return profile.NewRecordedFunction("tool.invoke", t.CallContent)
	}
	name, call := t.Name, t.Call
	return profile.NewRecordedFunction("tool.invoke", func(ctx context.Context, args json.RawMessage) (ToolResult, error) {
		if call == nil {
			return ToolResult{}, fmt.Errorf("tool %q has no implementation", name)
		}
		text, err := call(ctx, args)
		if err != nil {
			return ToolResult{}, err
		}
		return ToolResult{Content: textContent(text)}, nil
	})
}

// publicBlock copies only user-facing fields. It never interprets a media URI.
func publicBlock(b Block) (Block, error) {
	switch b.Type {
	case "text":
		return Block{Type: "text", Text: b.Text}, nil
	case "image", "audio", "video":
		hasData, hasURI := len(b.Data) > 0, b.URI != ""
		if hasData == hasURI {
			return Block{}, fmt.Errorf("%s block requires exactly one of data or URI", b.Type)
		}
		if hasData && b.MIMEType == "" {
			return Block{}, fmt.Errorf("inline %s requires a MIME type", b.Type)
		}
		return Block{Type: b.Type, MIMEType: b.MIMEType, Data: b.Data, URI: b.URI}, nil
	default:
		return Block{}, fmt.Errorf("unsupported public block type %q", b.Type)
	}
}

func publicContent(blocks []Block) ([]Block, error) {
	content := make([]Block, 0, len(blocks))
	for _, b := range blocks {
		block, err := publicBlock(b)
		if err != nil {
			return nil, err
		}
		content = append(content, block)
	}
	return content, nil
}

func textContent(s string) []Block {
	return []Block{{Type: "text", Text: s}}
}

func contentText(content []Block) string {
	var parts []string
	for _, b := range content {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}
