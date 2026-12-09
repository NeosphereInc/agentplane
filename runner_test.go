package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	engine "github.com/NeosphereInc/agentplane"
)

func add(t *testing.T, c *engine.LocalClient, cfg engine.Config) *engine.Runner {
	t.Helper()
	r, err := c.AddAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func join(t *testing.T, c *engine.LocalClient, id string, receive func(context.Context, engine.Delivery) error) {
	t.Helper()
	leave, err := c.Join(id, receive)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(leave)
}

func text(s string) []engine.Block {
	return []engine.Block{{Type: "text", Text: s}}
}

func TestGroupReplyAndCompleteToolHistory(t *testing.T) {
	c := engine.NewLocalClient()
	var alice, bea []engine.Delivery
	join(t, c, "g1", func(_ context.Context, d engine.Delivery) error {
		alice = append(alice, d)
		return nil
	})
	join(t, c, "g1", func(_ context.Context, d engine.Delivery) error {
		bea = append(bea, d)
		return nil
	})
	join(t, c, "g2", func(context.Context, engine.Delivery) error {
		t.Error("group reply reached unrelated conversation")
		return nil
	})
	logger := engine.NewMemoryLogger(2, 1)
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		if req.System != "use lookup" || len(req.Tools) != 1 || req.Tools[0].Name != "lookup" {
			t.Fatalf("wrong configuration: %#v", req)
		}
		if last.Role == "tool" {
			b := last.Content[0]
			if b.ID != "lookup-1" || b.Name != "lookup" || b.IsError {
				t.Fatalf("unmatched tool result: %#v", b)
			}
			return text(b.Text), nil
		}
		if last.Content[0].Text == "again" {
			if len(req.Messages) != 5 || req.Messages[1].Content[0].ID != req.Messages[2].Content[0].ID {
				t.Fatalf("incomplete prior tool exchange: %#v", req.Messages)
			}
			return text("remembered"), nil
		}
		return []engine.Block{{Type: "tool_use", ID: "lookup-1", Name: "lookup", Input: json.RawMessage(`{"city":"Oslo"}`)}}, nil
	})
	lookup := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "lookup"},
		Call: func(_ context.Context, args json.RawMessage) (string, error) {
			if string(args) != `{"city":"Oslo"}` {
				t.Fatalf("unexpected arguments: %s", args)
			}
			return "Oslo is in Norway", nil
		},
	}
	atlas := add(t, c, engine.Config{System: "use lookup", Model: model, Tools: []engine.Tool{lookup}, Logger: logger})
	chat := engine.Delivery{Kind: engine.Chat, From: "Alice", To: string(atlas.AgentID()), Conversation: "g1", Text: "where is Oslo?"}
	if err := c.Deliver(t.Context(), chat); err != nil {
		t.Fatal(err)
	}
	if n := len(logger.Messages("g1", 1)); n != 4 {
		t.Fatalf("partial turn returned at history limit: %d", n)
	}
	chat.Text = "again"
	if err := c.Deliver(t.Context(), chat); err != nil {
		t.Fatal(err)
	}
	if len(alice) != 2 || !reflect.DeepEqual(alice, bea) || alice[0].To != "g1" ||
		alice[0].Text != "Oslo is in Norway" || alice[1].Text != "remembered" {
		t.Fatalf("recipients saw %#v and %#v", alice, bea)
	}
	if history := logger.Messages("g1", 0); len(history) != 2 || history[0].Content[0].Text != "again" {
		t.Fatalf("trimmed history %#v", history)
	}
}

func TestOverlappingQueriesMatchAtRequester(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c := engine.NewLocalClient()
	started, resume := make(chan struct{}), make(chan struct{})
	model := engine.ModelFunc(func(ctx context.Context, req engine.Request) ([]engine.Block, error) {
		word := req.Messages[len(req.Messages)-1].Content[0].Text
		if word == "first" {
			close(started)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return text("answer to " + word), nil
	})
	a := add(t, c, engine.Config{Model: model})
	history := engine.NewMemoryLogger(1, 5)
	b := add(t, c, engine.Config{Model: model, Logger: history})
	type result struct {
		d   engine.Delivery
		err error
	}
	first := make(chan result, 1)
	go func() {
		d, err := a.Query(ctx, string(b.AgentID()), "same history", "first")
		first <- result{d, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second, err := a.Query(ctx, string(b.AgentID()), "same history", "second")
	if err != nil {
		t.Fatal(err)
	}
	close(resume)
	got := <-first
	if got.err != nil || got.d.Text != "answer to first" || second.Text != "answer to second" ||
		got.d.QueryID == "" || got.d.QueryID == second.QueryID || got.d.To != string(a.AgentID()) || second.To != string(a.AgentID()) {
		t.Fatalf("answers received by A: %#v (%v), %#v", got.d, got.err, second)
	}
	observed := c.History().GroupMessages("same history")
	if len(observed) != 4 || observed[0].Message.Content[0].Text != "first" ||
		observed[1].Message.Content[0].Text != "second" || observed[2].Message.Content[0].Text != second.Text ||
		observed[3].Message.Content[0].Text != got.d.Text {
		t.Fatalf("concurrent observation order %#v", observed)
	}
	entries := history.Messages("same history", 0)
	if len(entries) != 4 || entries[0].Content[0].Text != "second" || entries[2].Content[0].Text != "first" {
		t.Fatalf("completed history %#v", entries)
	}
}

func TestCancellationModelErrorAndClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c := engine.NewLocalClient()
	logger := engine.NewMemoryLogger(1, 2)
	started := make(chan struct{})
	modelErr := errors.New("model failed")
	model := engine.ModelFunc(func(ctx context.Context, req engine.Request) ([]engine.Block, error) {
		if req.Messages[0].Content[0].Text == "fail" {
			return nil, modelErr
		}
		return []engine.Block{{Type: "tool_use", ID: "w", Name: "wait"}}, nil
	})
	wait := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "wait"},
		Call: func(ctx context.Context, _ json.RawMessage) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	a := add(t, c, engine.Config{Model: model})
	b := add(t, c, engine.Config{Model: model, Tools: []engine.Tool{wait}, Logger: logger})
	if _, err := a.Query(ctx, string(b.AgentID()), "g", "fail"); !errors.Is(err, modelErr) {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := a.Query(ctx, string(b.AgentID()), "g", "wait")
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	b.Close()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(logger.Messages("g", 0)) != 0 {
		t.Fatal("failed or canceled turn entered history")
	}
	observed := c.History().AgentMessages(engine.GroupAgentKey{GroupID: "g", AgentID: b.AgentID()})
	if len(observed) != 3 || observed[0].Message.Content[0].Text != "fail" ||
		observed[1].Message.Content[0].Text != "wait" || observed[2].Message.Content[0].Type != "tool_use" {
		t.Fatalf("partial observations of failed/canceled turns %#v", observed)
	}
	if _, err := a.Query(ctx, string(b.AgentID()), "g", "removed"); err == nil {
		t.Fatal("closed recipient remained registered")
	}
	add(t, c, engine.Config{AgentID: b.AgentID(), Model: model})
}

func TestReplacementHandlersAndReentrantDelivery(t *testing.T) {
	c := engine.NewLocalClient()
	noModel := engine.Handlers[engine.Delivery]{
		Group: func(ctx context.Context, d engine.Delivery) error {
			return c.Deliver(ctx, engine.Delivery{Kind: engine.Reply, Conversation: d.Conversation, Text: "replacement"})
		},
		Query: func(ctx context.Context, d engine.Delivery) error {
			return c.Deliver(ctx, engine.Delivery{Kind: engine.Answer, To: d.From, QueryID: d.QueryID, Text: "inner answer"})
		},
	}
	b := add(t, c, engine.Config{Handlers: noModel})
	join(t, c, "g", func(ctx context.Context, d engine.Delivery) error {
		if d.Text != "replacement" {
			t.Fatalf("replacement reply %#v", d)
		}
		answer, err := b.Query(ctx, string(b.AgentID()), "g", "nested")
		if err == nil && answer.Text != "inner answer" {
			t.Fatalf("nested answer %#v", answer)
		}
		return err
	})
	if err := c.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(b.AgentID()), Conversation: "g"}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingQueryCancellationAndLateAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c := engine.NewLocalClient()
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("ok"), nil })
	a := add(t, c, engine.Config{Model: model})
	inbox := make(chan engine.Delivery, 2)
	stop, err := c.Register("remote", func(_ context.Context, d engine.Delivery) error {
		inbox <- d
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	callCtx, stopQuery := context.WithCancel(ctx)
	defer stopQuery()
	canceled := make(chan error, 1)
	go func() {
		_, err := a.Query(callCtx, "remote", "g", "first")
		canceled <- err
	}()
	first := <-inbox
	stopQuery()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	done := make(chan engine.Delivery, 1)
	go func() {
		d, _ := a.Query(ctx, "remote", "g", "second")
		done <- d
	}()
	second := <-inbox
	if err := first.Respond(ctx, c, "remote", "late"); err != nil {
		t.Fatal(err)
	}
	if err := second.Respond(ctx, c, "remote", "current"); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.Text != "current" || got.QueryID != second.QueryID {
		t.Fatalf("late answer confused current query: %#v", got)
	}
}

func TestToolErrorReturnsToModel(t *testing.T) {
	c := engine.NewLocalClient()
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "tool" {
			result := last.Content[0]
			if !result.IsError || result.ID != "call-7" || result.Name != "lookup" {
				t.Fatalf("wrong error result %#v", result)
			}
			return text(result.Text), nil
		}
		return []engine.Block{{Type: "tool_use", ID: "call-7", Name: "lookup"}}, nil
	})
	lookup := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "lookup"},
		Call: func(context.Context, json.RawMessage) (string, error) {
			return "", errors.New("unavailable")
		},
	}
	a := add(t, c, engine.Config{Model: model, Tools: []engine.Tool{lookup}})
	got, err := a.Query(t.Context(), string(a.AgentID()), "g", "try")
	if err != nil || got.Text != "unavailable" {
		t.Fatalf("got %#v, %v", got, err)
	}
}

type remoteTransport struct {
	reply func(context.Context, engine.Delivery) error
	query func(context.Context, engine.Delivery) error
}

func (p remoteTransport) DeliverReply(ctx context.Context, d engine.Delivery) error {
	return p.reply(ctx, d)
}
func (p remoteTransport) SendQuery(ctx context.Context, d engine.Delivery) error {
	return p.query(ctx, d)
}

func TestCustomTransportRoutesAnswersToOriginatingRunner(t *testing.T) {
	var r *engine.Runner
	var groupReply engine.Delivery
	transport := remoteTransport{
		reply: func(_ context.Context, d engine.Delivery) error {
			groupReply = d
			return nil
		},
		query: func(ctx context.Context, d engine.Delivery) error {
			return r.Handle(ctx, engine.Delivery{Kind: engine.Answer, QueryID: d.QueryID, Text: "remote answer"})
		},
	}
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("hello"), nil })
	var err error
	r, err = engine.NewRunner(engine.Config{Model: model}, transport)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Handle(t.Context(), engine.Delivery{Kind: engine.Chat, Conversation: "g", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	answer, err := r.Query(t.Context(), "remote", "g", "question")
	if err != nil || answer.Text != "remote answer" || groupReply.Kind != engine.Reply || groupReply.To != "g" {
		t.Fatalf("query answer %#v (%v), group reply %#v", answer, err, groupReply)
	}
}

func TestRunnerOwnsRegisteredTools(t *testing.T) {
	client := engine.NewLocalClient()
	schema := json.RawMessage(`{"type":"object"}`)
	tools := []engine.Tool{
		{ToolDefinition: engine.ToolDefinition{Name: "lookup", Description: "first", InputSchema: schema},
			Call: func(context.Context, json.RawMessage) (string, error) { return "first result", nil }},
		{ToolDefinition: engine.ToolDefinition{Name: "search", Description: "second"},
			Call: func(context.Context, json.RawMessage) (string, error) { return "second result", nil }},
	}
	model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
		if len(req.Tools) != 2 || req.Tools[0].Name != "lookup" || req.Tools[0].Description != "first" ||
			string(req.Tools[0].InputSchema) != `{"type":"object"}` || req.Tools[1].Name != "search" {
			t.Fatalf("unexpected registered definitions: %+v", req.Tools)
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "tool" {
			return text(last.Content[0].Text), nil
		}
		return []engine.Block{{Type: "tool_use", ID: "call-1", Name: "lookup"}}, nil
	})
	runner := add(t, client, engine.Config{Model: model, Tools: tools})
	schema[0] = '!'
	tools[0] = engine.Tool{}
	answer, err := runner.Query(t.Context(), string(runner.AgentID()), "group", "hello")
	if err != nil || answer.Text != "first result" {
		t.Fatalf("lookup returned %q, %v", answer.Text, err)
	}
}

func TestDuplicateToolNamesFailRegistration(t *testing.T) {
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("unused"), nil })
	cfg := engine.Config{Model: model, Tools: []engine.Tool{
		{ToolDefinition: engine.ToolDefinition{Name: "search"}},
		{ToolDefinition: engine.ToolDefinition{Name: "fetch"}},
		{ToolDefinition: engine.ToolDefinition{Name: "search"}},
	}}
	const want = `duplicate tool name "search"`
	if r, err := engine.NewRunner(cfg, remoteTransport{}); r != nil || err == nil || err.Error() != want {
		t.Errorf("NewRunner(duplicate tools) = %v, %v, want error %q", r, err, want)
	}
	if r, err := engine.NewLocalClient().AddAgent(cfg); r != nil || err == nil || err.Error() != want {
		t.Errorf("AddAgent(duplicate tools) = %v, %v, want error %q", r, err, want)
	}
}

// The host and local sandbox own the compliance policy, so an embedded runner ignores it.
func TestNewRunnerIgnoresCompliancePolicy(t *testing.T) {
	t.Setenv("AGENTPLANE_COMPLIANCE", "invalid")
	model := engine.ModelFunc(func(context.Context, engine.Request) ([]engine.Block, error) { return text("unused"), nil })
	r, err := engine.NewRunner(engine.Config{Model: model}, remoteTransport{})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

func BenchmarkRunnerToolCatalog(b *testing.B) {
	for _, size := range []int{1, 32} {
		b.Run(fmt.Sprintf("tools=%d", size), func(b *testing.B) {
			tools := make([]engine.Tool, size)
			for i := range tools {
				tools[i].Name = fmt.Sprintf("tool_%d", i)
				tools[i].InputSchema = json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)
			}
			client := engine.NewLocalClient()
			model := engine.ModelFunc(func(_ context.Context, req engine.Request) ([]engine.Block, error) {
				if len(req.Tools) != size {
					b.Fatalf("model received %d tools, want %d", len(req.Tools), size)
				}
				return text("done"), nil
			})
			runner, err := client.AddAgent(engine.Config{
				Model: model, Tools: tools, Logger: engine.NewMemoryLogger(1, 1),
			})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(runner.Close)
			chat := engine.Delivery{Kind: engine.Chat, To: string(runner.AgentID()), Conversation: "group", Text: "hello"}
			b.ReportAllocs()
			for b.Loop() {
				if err := client.Deliver(b.Context(), chat); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestLiveToolsBindDefinitionAndExecutionForWholeTurn(t *testing.T) {
	var tools engine.ToolSet
	tool := func(version string) engine.Tool {
		return engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "lookup", Description: version}, Call: func(context.Context, json.RawMessage) (string, error) { return version, nil }}
	}
	old, newTool := tool("old"), tool("new")
	if err := tools.Replace([]engine.Tool{old}); err != nil {
		t.Fatal(err)
	}
	var observed []string
	model := engine.ModelFunc(func(ctx context.Context, req engine.Request) ([]engine.Block, error) {
		last := req.Messages[len(req.Messages)-1]
		version := req.Tools[0].Description
		if last.Role == "tool" {
			if last.Content[0].Text != version {
				t.Errorf("definition %q used callback %q", version, last.Content[0].Text)
			}
			observed = append(observed, version)
			return text("done"), nil
		}
		if err := tools.Replace([]engine.Tool{newTool}); err != nil {
			return nil, err
		}
		if err := tools.Replace([]engine.Tool{old, old}); err == nil {
			t.Error("accepted duplicate tools")
		}
		return []engine.Block{{Type: "tool_use", ID: "call", Name: "lookup", Input: json.RawMessage("{}")}}, nil
	})
	client := engine.NewLocalClient()
	runner := add(t, client, engine.Config{Model: model, ToolSet: &tools})
	for _, group := range []string{"first", "next"} {
		if err := client.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(runner.AgentID()), Conversation: group, Text: "lookup"}); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(observed, []string{"old", "new"}) {
		t.Fatal(observed)
	}
	if _, err := client.AddAgent(engine.Config{Model: model, Tools: []engine.Tool{old}, ToolSet: &tools}); err == nil {
		t.Fatal("ambiguous tool sources were accepted")
	}
}
