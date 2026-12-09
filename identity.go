package engine

import (
	"context"
	"crypto/rand"
	"strings"
)

// AgentID identifies one agent independently of its name or transport address.
type AgentID string

// NewAgentID generates a single-segment root identity.
func NewAgentID() AgentID { return AgentID(rand.Text()) }

// NewChildID adds one random segment to id. An empty parent creates a root.
func (id AgentID) NewChildID() AgentID {
	segment := NewAgentID()
	if id == "" {
		return segment
	}
	return id + "." + segment
}

// Parent recovers the immediate parent encoded in id. Root and opaque IDs
// have no encoded parent. A host-supplied ID ending in "." and a
// rand.Text-shaped segment is indistinguishable from an issued child of the
// preceding prefix.
func (id AgentID) Parent() (AgentID, bool) {
	i := strings.LastIndexByte(string(id), '.')
	// rand.Text uses at least 128 random bits in the RFC 4648 base32 alphabet.
	if i < 1 || len(id)-i-1 < 26 {
		return "", false
	}
	for _, c := range id[i+1:] {
		if !(c >= 'A' && c <= 'Z' || c >= '2' && c <= '7') {
			return "", false
		}
	}
	return id[:i], true
}

// GroupAgentKey identifies an agent operating in a particular group.
type GroupAgentKey struct {
	GroupID string
	AgentID AgentID
}

func (key GroupAgentKey) valid() bool {
	return key.GroupID != "" && key.AgentID != ""
}

// MessageObserver receives each newly produced model-facing message before the
// turn continues. Calls from different turns may overlap. An observer must
// return promptly once its context is done, or it delays worker reaping.
type MessageObserver func(context.Context, GroupAgentKey, Message)

type messageScope struct {
	key     GroupAgentKey
	observe MessageObserver
}

type messageScopeContextKey struct{}

func messageScopeFromContext(ctx context.Context) messageScope {
	scope, _ := ctx.Value(messageScopeContextKey{}).(messageScope)
	return scope
}

// WithGroupAgent establishes the host-selected group and agent for a call.
func WithGroupAgent(ctx context.Context, key GroupAgentKey) context.Context {
	scope := messageScopeFromContext(ctx)
	scope.key = key
	return context.WithValue(ctx, messageScopeContextKey{}, scope)
}

// GroupAgentFromContext returns the host-selected key. The boolean is true
// when both fields are present. Ungrouped turns still carry their AgentID.
func GroupAgentFromContext(ctx context.Context) (GroupAgentKey, bool) {
	key := messageScopeFromContext(ctx).key
	return key, key.valid()
}

// WithMessageObserver lets a host forward delegated messages to its history.
func WithMessageObserver(ctx context.Context, observe MessageObserver) context.Context {
	scope := messageScopeFromContext(ctx)
	scope.observe = observe
	return context.WithValue(ctx, messageScopeContextKey{}, scope)
}

// MessageObserverFromContext returns the host's observer, or nil if absent.
func MessageObserverFromContext(ctx context.Context) MessageObserver {
	return messageScopeFromContext(ctx).observe
}
