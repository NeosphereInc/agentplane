package engine_test

import (
	"context"
	"strings"
	"testing"

	engine "github.com/NeosphereInc/agentplane"
)

func TestGeneratedAgentIDLineage(t *testing.T) {
	root := engine.NewAgentID()
	if root == "" || strings.Contains(string(root), ".") {
		t.Fatalf("unexpected root %q", root)
	}
	if parent, ok := root.Parent(); ok || parent != "" {
		t.Fatalf("root.Parent() = (%q, %v)", parent, ok)
	}

	const siblings = 24
	children := make(chan engine.AgentID, siblings)
	for range siblings {
		go func() { children <- root.NewChildID() }()
	}
	seen := make(map[engine.AgentID]bool)
	for range siblings {
		child := <-children
		if seen[child] || strings.Count(string(child), ".") != 1 || !strings.HasPrefix(string(child), string(root)+".") {
			t.Fatalf("duplicate or malformed child %q of %q", child, root)
		}
		seen[child] = true
		grandchild := child.NewChildID()
		for id, want := range map[engine.AgentID]engine.AgentID{child: root, grandchild: child} {
			if parent, ok := id.Parent(); !ok || parent != want {
				t.Fatalf("Parent(%q) = (%q, %v), want %q", id, parent, ok, want)
			}
		}
	}

	empty := engine.AgentID("")
	if id := empty.NewChildID(); id == "" || strings.Contains(string(id), ".") {
		t.Fatalf("empty parent produced invalid root %q", id)
	}
	for _, id := range []engine.AgentID{"", "opaque", "opaque.editor", ".invalid", "tail.", "opaque.ABC", "opaque.01234567890123456789012345", ".ABCDEFG234567ABCDEFG234567A"} {
		if parent, ok := id.Parent(); ok || parent != "" {
			t.Fatalf("opaque ID %q returned parent %q", id, parent)
		}
	}
}

func TestLocalAgentIDCreationAndRestore(t *testing.T) {
	c := engine.NewLocalClient()
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("ok"), nil })
	root := add(t, c, engine.Config{Name: "root.name", Model: model})
	child := add(t, c, engine.Config{ParentID: root.AgentID(), Model: model})
	grandchild := add(t, c, engine.Config{ParentID: child.AgentID(), Model: model})
	for _, r := range []*engine.Runner{child, grandchild} {
		parent, ok := r.AgentID().Parent()
		if !ok || parent != r.ParentID() {
			t.Fatalf("agent %q encoded parent %q, runner parent %q", r.AgentID(), parent, r.ParentID())
		}
	}
	grandchild.Close()
	restored := add(t, c, engine.Config{AgentID: grandchild.AgentID(), Name: "ignored child label", Model: model})
	if restored.AgentID() != grandchild.AgentID() || restored.ParentID() != child.AgentID() || restored.Name() != "" {
		t.Fatalf("restored grandchild = %q, parent %q, name %q", restored.AgentID(), restored.ParentID(), restored.Name())
	}
	if r, err := c.AddAgent(engine.Config{AgentID: root.AgentID().NewChildID(), ParentID: child.AgentID(), Model: model}); err == nil {
		r.Close()
		t.Fatal("accepted conflicting encoded and explicit parent")
	}
	opaqueRoot := add(t, c, engine.Config{AgentID: "opaque.root", Name: "opaque", Model: model})
	opaqueChild := add(t, c, engine.Config{AgentID: "preissued", ParentID: opaqueRoot.AgentID(), Model: model})
	if opaqueRoot.ParentID() != "" || opaqueRoot.Name() != "opaque" || opaqueChild.AgentID() != "preissued" || opaqueChild.ParentID() != opaqueRoot.AgentID() {
		t.Fatal("opaque identity or host-assigned lineage changed on restore")
	}
	issued := opaqueRoot.AgentID().NewChildID()
	if parent, ok := issued.Parent(); !ok || parent != opaqueRoot.AgentID() {
		t.Fatalf("child %q lost its opaque parent", issued)
	}

	history := c.History()
	for _, r := range []*engine.Runner{root, child, restored} {
		if err := c.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(r.AgentID()), Conversation: "group", Text: "hello"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(history.GroupMessages("group")); got != 6 {
		t.Fatalf("group retained %d messages, want 6", got)
	}
	for _, r := range []*engine.Runner{root, child, restored} {
		key := engine.GroupAgentKey{GroupID: "group", AgentID: r.AgentID()}
		rows := history.AgentMessages(key)
		if len(rows) != 2 || rows[0].Key != key || rows[1].Key != key {
			t.Fatalf("exact history for %q = %#v", r.AgentID(), rows)
		}
	}
}
