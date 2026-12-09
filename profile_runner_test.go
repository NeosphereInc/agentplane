package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	engine "github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/provider/together"
)

type spanLog struct {
	mu     sync.Mutex
	events []profile.Event
}

func (s *spanLog) Record(e profile.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *spanLog) enable() *profile.Profiler {
	p := profile.New(s)
	p.SetEnabled(true)
	return p
}

func TestProfilingAtRealProviderAndTool(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, "private upstream diagnostic", http.StatusServiceUnavailable)
		case 2:
			io.WriteString(w, `{"usage":{"prompt_tokens":10,"completion_tokens":3},"choices":[{"message":{"tool_calls":[{"id":"call-1","type":"function","function":{"name":"private_tool","arguments":"{}"}}]}}]}`)
		case 3:
			var payload struct {
				Messages []struct {
					Role       string
					Content    json.RawMessage
					ToolCallID string `json:"tool_call_id"`
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 3 {
				t.Errorf("followup payload error %v, %d messages", err, len(payload.Messages))
			} else if last := payload.Messages[2]; last.Role != "tool" || last.ToolCallID != "call-1" || string(last.Content) != `"private tool failure"` {
				t.Errorf("unexpected tool feedback %+v", last)
			}
			io.WriteString(w, `{"usage":{"prompt_tokens":0},"choices":[{"message":{"content":"done"}}]}`)
		default:
			http.Error(w, "extra request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := engine.NewLocalClient()
	log := new(spanLog)
	assistant := add(t, c, engine.Config{
		Profiler: log.enable(),
		Model:    together.Model{Name: "private-model", BaseURL: srv.URL, HTTPClient: srv.Client()},
		Tools: []engine.Tool{{
			ToolDefinition: engine.ToolDefinition{Name: "private_tool"},
			CallContent: func(context.Context, json.RawMessage) (engine.ToolResult, error) {
				return engine.ToolResult{}, errors.New("private tool failure")
			},
		}},
	})
	var reply string
	join(t, c, "room", func(_ context.Context, d engine.Delivery) error { reply = d.Text; return nil })
	trace := profile.NewTraceID()
	err := c.Deliver(profile.WithTraceID(t.Context(), trace), engine.Delivery{Kind: engine.Chat, To: string(assistant.AgentID()), Conversation: "room", Text: "private request"})
	if err != nil || reply != "done" || calls.Load() != 3 {
		t.Fatalf("reply %q after %d HTTP calls: %v", reply, calls.Load(), err)
	}

	parentNames := map[string]string{"group.handle": "", "turn.next": "group.handle", "model.generate": "turn.next", "model.attempt": "model.generate", "tool.execute": "group.handle", "tool.invoke": "tool.execute", "turn.emit": "group.handle"}
	byID := make(map[string]profile.Event)
	byName := make(map[string][]profile.Event)
	for _, e := range log.events {
		if _, exists := byID[e.SpanID]; exists || e.TraceID != trace || e.End.Before(e.Start) {
			t.Fatal(e)
		}
		byID[e.SpanID] = e
		byName[e.Name] = append(byName[e.Name], e)
	}
	for _, e := range log.events {
		parent, known := parentNames[e.Name]
		if !known || byID[e.ParentSpanID].Name != parent {
			t.Fatalf("unexpected operation or parent: %+v", e)
		}
		if e.Name != "model.attempt" && (e.TokensIn != nil || e.TokensOut != nil || e.Failed != (e.Name == "tool.invoke")) {
			t.Fatalf("wrong outcome or duplicate usage: %+v", e)
		}
	}
	wantCounts := map[string]int{"group.handle": 1, "turn.next": 2, "model.generate": 2, "model.attempt": 3, "tool.execute": 1, "tool.invoke": 1, "turn.emit": 1}
	for name, want := range wantCounts {
		if got := len(byName[name]); got != want {
			t.Fatalf("%s: got %d events, want %d", name, got, want)
		}
	}
	attempts := byName["model.attempt"]
	first, retry, next := attempts[0], attempts[1], attempts[2]
	if !first.Failed || first.TokensIn != nil || first.TokensOut != nil || first.ParentSpanID != retry.ParentSpanID || next.ParentSpanID == retry.ParentSpanID {
		t.Fatal(attempts)
	}
	if retry.Failed || retry.TokensIn == nil || *retry.TokensIn != 10 || retry.TokensOut == nil || *retry.TokensOut != 3 {
		t.Fatal(retry)
	}
	if next.Failed || next.TokensIn == nil || *next.TokensIn != 0 || next.TokensOut != nil {
		t.Fatal(next)
	}
}

func TestLocalPeerHasItsOwnProfiler(t *testing.T) {
	for _, mode := range []string{"default-off", "enabled"} {
		t.Run(mode, func(t *testing.T) {
			c := engine.NewLocalClient()
			aLog, bLog := new(spanLog), new(spanLog)
			var bProfiler *profile.Profiler
			if mode == "enabled" {
				bProfiler = bLog.enable()
			}
			b := add(t, c, engine.Config{Profiler: bProfiler, Model: engine.ModelFunc(func(ctx context.Context, _ engine.Request) ([]engine.Block, error) {
				if profile.FromContext(ctx) != bProfiler || profile.Recording(ctx) != (bProfiler != nil) {
					t.Fatal("peer inherited caller's capture")
				}
				return text("reply from B"), nil
			})})
			var a *engine.Runner
			a = add(t, c, engine.Config{Profiler: aLog.enable(), Model: engine.ModelFunc(func(ctx context.Context, _ engine.Request) ([]engine.Block, error) {
				answer, err := a.Query(ctx, string(b.AgentID()), "inner", "question")
				return text(answer.Text), err
			})})
			var got string
			join(t, c, "outer", func(_ context.Context, d engine.Delivery) error { got = d.Text; return nil })
			if err := c.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(a.AgentID()), Conversation: "outer", Text: "ask B"}); err != nil || got != "reply from B" {
				t.Fatalf("%q %v", got, err)
			}
			names := func(events []profile.Event) []string {
				var res []string
				for _, e := range events {
					res = append(res, e.Name)
				}
				return res
			}
			if !slices.Equal(names(aLog.events), []string{"model.generate", "turn.next", "turn.emit", "group.handle"}) {
				t.Fatal(aLog.events)
			}
			if bProfiler == nil {
				if len(bLog.events) != 0 {
					t.Fatal(bLog.events)
				}
				return
			}
			if !slices.Equal(names(bLog.events), []string{"model.generate", "turn.next", "turn.emit", "query.handle"}) {
				t.Fatal(bLog.events)
			}
			bRoot := bLog.events[len(bLog.events)-1]
			if bRoot.TraceID != aLog.events[0].TraceID || bRoot.ParentSpanID != "" || bRoot.TraceID == "" {
				t.Fatal(aLog.events, bLog.events)
			}
		})
	}
}
