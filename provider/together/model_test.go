package together_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/provider/together"
)

func TestChatCompletesTwoCallsToSameTool(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test" {
			http.Error(w, "wrong endpoint or authorization", http.StatusBadRequest)
			return
		}
		var request struct {
			Model    string
			Messages []struct {
				Role, Content string
				ID            string `json:"tool_call_id"`
				ToolCalls     []struct {
					ID       string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
			Tools []struct {
				Function struct {
					Name       string
					Parameters struct{ Type string }
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		calls++
		if request.Model != "test-model" || len(request.Tools) != 1 || request.Tools[0].Function.Name != "echo" ||
			request.Tools[0].Function.Parameters.Type != "object" || len(request.Messages) < 2 ||
			request.Messages[0].Role != "system" || request.Messages[1].Content != "compare both" {
			http.Error(w, "missing prompt or tool definition", http.StatusBadRequest)
			return
		}
		switch calls {
		case 1:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Checking","tool_calls":[{"id":"x","type":"function","function":{"name":"echo","arguments":"{\"value\":\"one\"}"}},{"id":"y","type":"function","function":{"name":"echo","arguments":"{\"value\":\"two\"}"}}]}}]}`)
		case 2:
			msgs := request.Messages
			if len(msgs) != 5 || msgs[2].Role != "assistant" || msgs[2].Content != "Checking" || len(msgs[2].ToolCalls) != 2 ||
				msgs[2].ToolCalls[0].ID != "x" || msgs[2].ToolCalls[1].ID != "y" ||
				msgs[3].Role != "tool" || msgs[3].ID != "x" || msgs[3].Content != "one" ||
				msgs[4].Role != "tool" || msgs[4].ID != "y" || msgs[4].Content != "two" {
				http.Error(w, "tool call/result mismatch", http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Compared one and two"}}]}`)
		default:
			http.Error(w, "extra request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := engine.NewLocalClient()
	runner, err := client.AddAgent(engine.Config{
		System: "Be brief",
		Model:  together.Model{Name: "test-model", APIKey: "test", BaseURL: srv.URL + "/v1", HTTPClient: srv.Client()},
		Tools: []engine.Tool{{
			ToolDefinition: engine.ToolDefinition{Name: "echo", InputSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`)},
			Call: func(_ context.Context, data json.RawMessage) (string, error) {
				var args struct{ Value string }
				err := json.Unmarshal(data, &args)
				return args.Value, err
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	var replies []string
	leave, err := client.Join("project", func(_ context.Context, d engine.Delivery) error {
		if d.Conversation != "project" || d.From != string(runner.AgentID()) {
			return fmt.Errorf("wrong conversation or sender: %+v", d)
		}
		replies = append(replies, d.Text)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	err = client.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, From: "reader", To: string(runner.AgentID()), Conversation: "project", Text: "compare both"})
	if err != nil || !slices.Equal(replies, []string{"Checking\nCompared one and two"}) {
		t.Fatalf("reader received %q: %v", replies, err)
	}
}

func TestGenerateSendsOnlySetOptions(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	temperature, reasoning := 0.6, false
	m := together.Model{BaseURL: srv.URL, HTTPClient: srv.Client()}
	for _, opts := range []any{nil, "other provider", together.Options{Temperature: &temperature, ReasoningEffort: "low", MaxTokens: 3072, Reasoning: &reasoning}} {
		if _, err := m.Generate(t.Context(), engine.Request{Options: opts}); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range bodies[:2] {
		for _, key := range []string{"temperature", "reasoning_effort", "max_tokens", "reasoning"} {
			if _, ok := b[key]; ok {
				t.Errorf("unset %s was sent", key)
			}
		}
	}
	if b := bodies[2]; b["temperature"] != 0.6 || b["reasoning_effort"] != "low" || b["max_tokens"] != 3072.0 ||
		fmt.Sprint(b["reasoning"]) != "map[enabled:false]" {
		t.Errorf("sampling not sent: %v", b)
	}
}
