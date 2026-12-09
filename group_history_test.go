package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	engine "github.com/NeosphereInc/agentplane"
)

func TestNestedQueryObservesMessagesAtEachRunner(t *testing.T) {
	c := engine.NewLocalClient()
	parentID := engine.NewAgentID()
	group := "workshop"
	var childKey engine.GroupAgentKey
	child := add(t, c, engine.Config{
		Name: "editor", ParentID: parentID,
		Model: engine.ModelFunc(func(ctx context.Context, req engine.Request) ([]engine.Block, error) {
			if key, ok := engine.GroupAgentFromContext(ctx); !ok || key != childKey {
				t.Fatalf("child scope = %#v, %v, want %#v", key, ok, childKey)
			}
			if len(req.Messages) != 1 || req.Messages[0].Content[0].Text != "check" {
				t.Fatalf("child's private request = %#v", req.Messages)
			}
			return text("checked"), nil
		}),
	})
	childKey = engine.GroupAgentKey{GroupID: group, AgentID: child.AgentID()}
	parentKey := engine.GroupAgentKey{GroupID: group, AgentID: parentID}
	var parent *engine.Runner
	delegate := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "delegate"},
		Call: func(ctx context.Context, _ json.RawMessage) (string, error) {
			key, ok := engine.GroupAgentFromContext(ctx)
			if !ok || key != parentKey {
				t.Fatalf("parent tool scope = %#v, %v", key, ok)
			}
			rows := c.History().GroupMessages(group)
			if len(rows) != 2 || rows[1].Message.Content[0].Type != "tool_use" {
				t.Fatalf("observations before child starts = %#v", rows)
			}
			answer, err := parent.Query(ctx, string(child.AgentID()), group, "check")
			if err != nil {
				return "", err
			}
			if answer.From != string(child.AgentID()) || answer.To != string(parentID) || answer.QueryID == "" {
				t.Fatalf("correlated delivery = %#v", answer)
			}
			return answer.Text, nil
		},
	}
	parent = add(t, c, engine.Config{
		AgentID: parentID, Name: "editor", Tools: []engine.Tool{delegate},
		Model: engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
			if len(req.Messages) == 1 {
				return []engine.Block{{Type: "tool_use", Name: "delegate", ID: "call"}}, nil
			}
			if len(req.Messages) != 3 || req.Messages[2].Content[0].Text != "checked" {
				t.Fatalf("parent's private request = %#v", req.Messages)
			}
			return text("done"), nil
		}),
	})
	if parent.AgentID() != parentID || child.AgentID() == parentID || parent.ParentID() != "" ||
		child.ParentID() != parentID || child.Name() != "" || parent.Name() != "editor" {
		t.Fatal("generated identities or assigned lineage/name incorrect")
	}
	if err := c.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(parentID), Conversation: group, Text: "draft"}); err != nil {
		t.Fatal(err)
	}
	wantKeys := []engine.GroupAgentKey{parentKey, parentKey, childKey, childKey, parentKey, parentKey}
	wantRoles := []string{"user", "assistant", "user", "assistant", "tool", "assistant"}
	rows := c.History().GroupMessages(group)
	if len(rows) != len(wantKeys) {
		t.Fatalf("group has %d rows, want %d", len(rows), len(wantKeys))
	}
	for i, row := range rows {
		if row.Sequence != uint64(i+1) || row.Key != wantKeys[i] || row.Message.Role != wantRoles[i] {
			t.Errorf("row %d = %#v", i, row)
		}
	}
	if got := c.History().AgentMessages(childKey); !reflect.DeepEqual(got, rows[2:4]) {
		t.Errorf("child rows = %#v", got)
	}
}

func TestIdentitySharesLiveRegistry(t *testing.T) {
	c := engine.NewLocalClient()
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("ok"), nil })
	r := add(t, c, engine.Config{Name: "editor", Model: model})
	if r.AgentID() == "" || r.Name() != "editor" {
		t.Fatalf("identity = %q, optional name = %q", r.AgentID(), r.Name())
	}
	if other, err := c.AddAgent(engine.Config{AgentID: r.AgentID(), Model: model}); err == nil {
		other.Close()
		t.Fatal("accepted colliding registration")
	}
	sameName := add(t, c, engine.Config{Name: r.Name(), Model: model})
	if sameName.AgentID() == r.AgentID() || sameName.Name() != r.Name() {
		t.Fatal("duplicate root name affected identity")
	}
	r.Close()
	if err := c.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(r.AgentID())}); err == nil {
		t.Fatal("closed runner remained registered by generated identity")
	}
}

func TestHandlerReplacesInheritedScopeEvenWithoutGroup(t *testing.T) {
	c := engine.NewLocalClient()
	foreign := engine.GroupAgentKey{GroupID: "foreign-group", AgentID: engine.NewAgentID()}
	var actual engine.AgentID
	handler := func(ctx context.Context, d engine.Delivery) error {
		key, ok := engine.GroupAgentFromContext(ctx)
		if ok || key.AgentID != actual || key.GroupID != "" {
			t.Errorf("empty group inherited scope %#v, %v", key, ok)
		}
		if observe := engine.MessageObserverFromContext(ctx); observe == nil {
			t.Error("runner handler did not install an observer")
		}
		return nil
	}
	r := add(t, c, engine.Config{Handlers: engine.Handlers[engine.Delivery]{Group: handler, Query: handler}})
	actual = r.AgentID()
	err := c.Deliver(engine.WithGroupAgent(t.Context(), foreign), engine.Delivery{Kind: engine.Chat, To: string(actual)})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryWithoutGroupKeepsPrivateContext(t *testing.T) {
	c := engine.NewLocalClient()
	logger := engine.NewMemoryLogger(1, 2)
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("ok"), nil })
	r := add(t, c, engine.Config{Model: model, Logger: logger, ObserveMessage: func(context.Context, engine.GroupAgentKey, engine.Message) {
		t.Error("unscoped delivery called the group observer")
	}})
	if err := r.Handle(t.Context(), engine.Delivery{Kind: engine.Chat, Text: "test"}); err != nil {
		t.Fatal(err)
	}
	if len(c.History().GroupMessages("")) != 0 || len(logger.Messages("", 0)) != 2 {
		t.Fatal("unscoped turn should only enter this agent's private logger")
	}
	c.History().Record(engine.GroupAgentKey{GroupID: "g"}, engine.Message{})
	if len(c.History().GroupMessages("g")) != 0 {
		t.Fatal("recorded a message without an agent identity")
	}
}

func TestGroupHistoryBoundsAndSnapshotOwnership(t *testing.T) {
	history := engine.NewGroupHistory(2, 2)
	first := engine.GroupAgentKey{GroupID: "g", AgentID: "a"}
	second := engine.GroupAgentKey{GroupID: "g", AgentID: "b"}
	media := []byte{1}
	args := json.RawMessage("args")
	msg := engine.Message{Role: "tool", Content: []engine.Block{
		{Type: "tool_result", Input: args, Content: []engine.Block{{Type: "image", Data: media}}},
	}}
	history.Record(first, msg)
	history.Record(second, msg)
	history.Record(first, msg)
	args[0], media[0] = 'x', 9
	msg.Content[0].Content[0].Type = "changed"
	check := func(row engine.LoggedMessage) {
		t.Helper()
		b := row.Message.Content[0]
		if string(b.Input) != "args" || b.Content[0].Data[0] != 1 || b.Content[0].Type != "image" {
			t.Fatalf("retained message aliased external data: %#v", b)
		}
	}
	rows := history.GroupMessages("g")
	if len(rows) != 2 || rows[0].Sequence != 2 || rows[1].Sequence != 3 || rows[0].Key != second || rows[1].Key != first {
		t.Fatalf("wrapped rows = %#v", rows)
	}
	check(rows[1])
	rows[1].Message.Content[0].Input[0]++
	rows[1].Message.Content[0].Content[0].Data[0]++
	rows[1].Message.Content[0].Content[0].Type = "query mutation"
	filtered := history.AgentMessages(first)
	if len(filtered) != 1 || filtered[0].Sequence != 3 {
		t.Fatalf("filtered rows = %#v", filtered)
	}
	check(filtered[0])
	for _, group := range []string{"g2", "g3", "g4"} {
		history.Record(engine.GroupAgentKey{GroupID: group, AgentID: first.AgentID}, msg)
	}
	if len(history.GroupMessages("g")) != 0 || len(history.GroupMessages("g2")) != 0 ||
		len(history.AgentMessages(first)) != 0 || history.GroupMessages("g4")[0].Sequence != 6 {
		t.Fatal("group eviction changed sequence or kept evicted rows")
	}
}

func TestHistoryEvictsLeastRecentlyUsed(t *testing.T) {
	logger := engine.NewMemoryLogger(100, 1)
	history := engine.NewGroupHistory(100, 1)
	msg := engine.Message{Role: "user", Content: text("hi")}
	for i := range 150 {
		for _, id := range []string{"active", fmt.Sprint(i)} {
			logger.Append(id, msg)
			history.Record(engine.GroupAgentKey{GroupID: id, AgentID: "a"}, msg)
		}
	}
	for id, want := range map[string]int{"active": 1, "50": 0, "51": 1} {
		if len(logger.Messages(id, 0)) != want || len(history.GroupMessages(id)) != want {
			t.Fatalf("%q retained by recency: want %d rows", id, want)
		}
	}
}

func TestHistoryByteBudgetDropsOldestWholeEntries(t *testing.T) {
	const budget = 64 << 20 // each store's documented byte budget
	blob := make([]byte, budget+1)
	media := func(label string, n int) engine.Message {
		return engine.Message{Role: "user", Content: []engine.Block{{Type: "image", Text: label, Data: blob[:n]}}}
	}
	labels := func(messages []engine.Message) (got []string, bytes int) {
		for _, m := range messages {
			got = append(got, m.Content[0].Text)
			bytes += len(m.Content[0].Text) + len(m.Content[0].Data)
		}
		return got, bytes
	}
	logger := engine.NewMemoryLogger(100, 100)
	logger.Append("idle", media("i1", 30<<20))
	logger.Append("active", media("a1", 20<<20), media("a2", 10<<20))
	logger.Append("active", media("a3", 30<<20))
	logger.Append("active", media("a4", 1))
	idle, _ := labels(logger.Messages("idle", 0))
	active, bytes := labels(logger.Messages("active", 0))
	if len(idle) != 0 || !reflect.DeepEqual(active, []string{"a1", "a2", "a3", "a4"}) || bytes > budget {
		t.Fatalf("idle %v, active %v with %d bytes", idle, active, bytes)
	}
	logger.Append("active", media("a5", 30<<20))
	if active, bytes = labels(logger.Messages("active", 0)); !reflect.DeepEqual(active, []string{"a3", "a4", "a5"}) || bytes > budget {
		t.Fatalf("split a tool batch or broke chronology: %v with %d bytes", active, bytes)
	}
	logger.Append("active", media("huge", budget+1))
	if active, _ = labels(logger.Messages("active", 0)); !reflect.DeepEqual(active, []string{"huge"}) {
		t.Fatalf("oversized newest batch: %v", active)
	}

	history := engine.NewGroupHistory(100, 100)
	record := func(group, label string, n int) {
		history.Record(engine.GroupAgentKey{GroupID: group, AgentID: "a"}, media(label, n))
	}
	record("idle", "i1", 30<<20)
	record("active", "a1", 30<<20)
	record("idle", "i2", 1)
	record("active", "a2", 30<<20)
	rows := append(history.GroupMessages("idle"), history.GroupMessages("active")...)
	var messages []engine.Message
	for _, row := range rows {
		messages = append(messages, row.Message)
	}
	got, bytes := labels(messages)
	if !reflect.DeepEqual(got, []string{"i2", "a1", "a2"}) || rows[0].Sequence != 3 || bytes > budget {
		t.Fatalf("group rows %v with %d bytes", got, bytes)
	}
}

func TestWorkerObserverOwnsItsSnapshot(t *testing.T) {
	id := engine.NewAgentID()
	parent := engine.NewAgentID()
	media := []byte{17}
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		return req.Messages[0].Content, nil
	})
	var roles []string
	observe := func(ctx context.Context, key engine.GroupAgentKey, msg engine.Message) {
		contextKey, ok := engine.GroupAgentFromContext(ctx)
		if !ok || key != contextKey || key != (engine.GroupAgentKey{GroupID: "g", AgentID: id}) {
			t.Fatalf("worker observation scope = %#v, context = %#v", key, contextKey)
		}
		roles = append(roles, msg.Role)
		msg.Content[0].Data[0]++
		msg.Content[0].Type = "changed"
	}
	transport := remoteTransport{reply: func(_ context.Context, d engine.Delivery) error {
		if d.From != string(id) || len(d.Content) != 1 || d.Content[0].Type != "image" || d.Content[0].Data[0] != 17 {
			t.Fatalf("delivered corrupted worker response %#v", d)
		}
		return nil
	}}
	r, err := engine.NewRunner(engine.Config{AgentID: id, ParentID: parent, Model: model, ObserveMessage: observe}, transport)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	err = r.Handle(t.Context(), engine.Delivery{Kind: engine.Chat, Conversation: "g",
		Content: []engine.Block{{Type: "image", MIMEType: "image/png", Data: media}},
	})
	if err != nil || media[0] != 17 || !reflect.DeepEqual(roles, []string{"user", "assistant"}) {
		t.Fatalf("worker observer roles = %v, media = %v, err = %v", roles, media, err)
	}
}
