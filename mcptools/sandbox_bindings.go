package mcptools

import (
	"context"
	"errors"
	"sync"

	"github.com/NeosphereInc/agentplane"
)

type sandboxBinding struct {
	workspace   SandboxWorkspace
	permissions SandboxPermissions
}

// SandboxBindings routes in-process file calls by the running group and agent.
// Pass its pointer to NewSandboxServer. That server advertises its configured
// operations; each call also requires a matching host binding and permission.
// The zero value has no bindings.
type SandboxBindings struct {
	mu       sync.RWMutex
	bindings map[engine.GroupAgentKey]sandboxBinding
}

// Bind gives one group and agent access to a host-opened workspace. To share
// files, bind the same workspace to another key with its own permissions.
// The returned function removes the binding. Already dispatched calls can
// finish; the host owns the handle and must drain callers before closing it.
func (b *SandboxBindings) Bind(key engine.GroupAgentKey, workspace SandboxWorkspace, permissions SandboxPermissions) (func(), error) {
	if key.GroupID == "" || key.AgentID == "" || !hasWorkspace(workspace) {
		return nil, errors.New("sandbox binding requires a group, an agent and a workspace")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.bindings[key]; exists {
		return nil, errors.New("sandbox workspace already bound for this group and agent")
	}
	if b.bindings == nil {
		b.bindings = make(map[engine.GroupAgentKey]sandboxBinding)
	}
	b.bindings[key] = sandboxBinding{workspace: workspace, permissions: permissions}
	return sync.OnceFunc(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.bindings, key)
	}), nil
}

func (b *SandboxBindings) lookup(ctx context.Context) sandboxBinding {
	key, ok := engine.GroupAgentFromContext(ctx)
	if !ok {
		return sandboxBinding{}
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.bindings[key]
}

var errSandboxPermission = errors.New("sandbox operation is not granted")

func (b *SandboxBindings) ReadFile(ctx context.Context, path string) (string, error) {
	binding := b.lookup(ctx)
	if !binding.permissions.Read {
		return "", errSandboxPermission
	}
	return binding.workspace.ReadFile(ctx, path)
}

func (b *SandboxBindings) WriteFile(ctx context.Context, path, content string) error {
	binding := b.lookup(ctx)
	if !binding.permissions.Write {
		return errSandboxPermission
	}
	return binding.workspace.WriteFile(ctx, path, content)
}
