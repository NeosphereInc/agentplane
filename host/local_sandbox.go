package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/mcptools/sandboxdriver"
	"github.com/mark3labs/mcp-go/client"
)

// LocalSandboxConfig grants the root agent text file access to an existing directory.
type LocalSandboxConfig struct {
	Root         string   `json:"root"`
	KeyDirectory string   `json:"key_directory,omitempty"`
	Permissions  []string `json:"permissions"`
}

func (s *LocalSandboxConfig) validate() error {
	var err error
	s.Root, err = sandboxDirectory("root", s.Root)
	if err != nil {
		return err
	}
	if s.KeyDirectory != "" {
		s.KeyDirectory, err = sandboxDirectory("key_directory", s.KeyDirectory)
		if err != nil {
			return err
		}
	}
	if len(s.Permissions) == 0 {
		return errors.New("sandbox.permissions requires read or write")
	}
	for i, permission := range s.Permissions {
		if permission != "read" && permission != "write" || slices.Contains(s.Permissions[:i], permission) {
			return fmt.Errorf("invalid or duplicate sandbox permission %q", permission)
		}
	}
	return nil
}

func sandboxDirectory(field, path string) (string, error) {
	if rel, ok := strings.CutPrefix(path, "~/"); ok {
		if rel == "." || !filepath.IsLocal(rel) || rel != filepath.Clean(rel) {
			return "", fmt.Errorf("sandbox.%s requires a clean directory beneath ~/", field)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("sandbox.%s: %w", field, err)
		}
		path = filepath.Join(home, rel)
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("sandbox.%s requires a clean absolute directory or ~/subdirectory", field)
	}
	return path, nil
}

// bind adds local tools only to the root's tool list. Worker grants are
// independently derived from the parent's external MCP connections.
func (s *LocalSandboxConfig) bind(ctx context.Context, existing []engine.Tool) ([]engine.Tool, func(), error) {
	ws, err := sandboxdriver.OpenLocal(ctx, s.Root, s.KeyDirectory)
	if err != nil {
		return nil, nil, fmt.Errorf("open local sandbox: %w", err)
	}
	server := mcptools.NewSandboxServer(ws, mcptools.SandboxPermissions{
		Read:  slices.Contains(s.Permissions, "read"),
		Write: slices.Contains(s.Permissions, "write"),
	})
	session, err := client.NewInProcessClient(server)
	if err != nil {
		ws.Close()
		return nil, nil, err
	}
	closeAll := func() {
		session.Close()
		ws.Close()
	}
	if err := session.Start(ctx); err != nil {
		closeAll()
		return nil, nil, err
	}
	tools, err := initializeTools(ctx, session)
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	for i, tool := range tools {
		if slices.ContainsFunc(existing, func(t engine.Tool) bool { return t.Name == tool.Name }) {
			closeAll()
			return nil, nil, fmt.Errorf("duplicate MCP tool %q", tool.Name)
		}
		tools[i].InputSchema = server.GetTool(tool.Name).Tool.RawInputSchema
	}
	return append(existing, tools...), closeAll, nil
}
