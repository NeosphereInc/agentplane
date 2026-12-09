package mcptools

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/NeosphereInc/agentplane/profile"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// SandboxWorkspace is a host-authorized capability for one workspace and
// effective identity. The backend must enforce both on every operation,
// including symlink resolution and races with filesystem changes. The host
// owns the capability and its lifetime. Both methods operate on UTF-8 text.
type SandboxWorkspace interface {
	ReadFile(ctx context.Context, path string) (string, error)
	WriteFile(ctx context.Context, path, content string) error
}

func hasWorkspace(workspace SandboxWorkspace) bool {
	switch value := reflect.ValueOf(workspace); value.Kind() {
	case reflect.Invalid:
		return false
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return !value.IsNil()
	default:
		return true
	}
}

type SandboxPermissions struct {
	Read  bool
	Write bool
}

var errSandboxArgs = errors.New("Invalid workspace file arguments.")

const sandboxReadSchema = `{"type":"object","properties":{"path":{"type":"string","minLength":1}},"required":["path"],"additionalProperties":false}`
const sandboxWriteSchema = `{"type":"object","properties":{"path":{"type":"string","minLength":1},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}`

// NewSandboxServer registers the granted operations with the MCP dispatcher.
// Unregistered operations are absent from discovery and rejected on direct
// invocation. Bind a narrower server for a delegated session.
func NewSandboxServer(workspace SandboxWorkspace, permissions SandboxPermissions) *server.MCPServer {
	s := server.NewMCPServer("sandbox", "1", server.WithToolCapabilities(false))
	if !hasWorkspace(workspace) {
		return s
	}
	if permissions.Read {
		read := profile.NewRecordedFunction("sandbox.read", func(ctx context.Context, args map[string]any) (string, error) {
			path, ok := sandboxPath(args)
			if !ok || len(args) != 1 {
				return "", errSandboxArgs
			}
			text, err := workspace.ReadFile(ctx, path)
			if err == nil && !utf8.ValidString(text) {
				return "", errors.New("workspace file is not UTF-8")
			}
			return text, err
		}).WithAttributes(sandboxPathAttribute)
		s.AddTool(mcp.NewToolWithRawSchema("sandbox_read_file", "Read a text file by its workspace-relative path.", json.RawMessage(sandboxReadSchema)), sandboxHandler(read))
	}
	if permissions.Write {
		write := profile.NewRecordedFunction("sandbox.write", func(ctx context.Context, args map[string]any) (string, error) {
			path, ok := sandboxPath(args)
			content, hasContent := args["content"].(string)
			if !ok || !hasContent || !utf8.ValidString(content) || len(args) != 2 {
				return "", errSandboxArgs
			}
			if err := workspace.WriteFile(ctx, path, content); err != nil {
				return "", err
			}
			return "File written.", nil
		}).WithAttributes(sandboxPathAttribute)
		s.AddTool(mcp.NewToolWithRawSchema("sandbox_write_file", "Write text to a workspace-relative path.", json.RawMessage(sandboxWriteSchema)), sandboxHandler(write))
	}
	return s
}

// sandboxPathAttribute validates the workspace-relative path for both file tools.
// It selects only the path for tracing and omits file contents.
func sandboxPathAttribute(args map[string]any) map[string]string {
	path, ok := sandboxPath(args)
	if !ok {
		return nil
	}
	return map[string]string{"path": path}
}

func sandboxPath(args map[string]any) (string, bool) {
	path, ok := args["path"].(string)
	if !ok || path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\x00\\") {
		return "", false
	}
	// A drive-qualified path can otherwise look relative on a Unix host.
	if len(path) >= 2 && path[1] == ':' && (path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z') {
		return "", false
	}
	return path, true
}

func sandboxHandler(call profile.RecordedFunction[map[string]any, string]) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := call.Call(ctx, req.GetArguments())
		switch {
		case err == nil:
			return mcp.NewToolResultText(text), nil
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err == errSandboxArgs:
			return mcp.NewToolResultError(errSandboxArgs.Error()), nil
		default:
			return mcp.NewToolResultError("Workspace file operation failed."), nil
		}
	}
}
