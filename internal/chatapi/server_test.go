package chatapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/internal/chatapi"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/provider/together"
)

func serve(t *testing.T, handler http.HandlerFunc, tools ...engine.Tool) string {
	t.Helper()
	return serveWithProfiler(t, nil, handler, tools...)
}

func serveWithProfiler(t *testing.T, profiler *profile.Profiler, handler http.HandlerFunc, tools ...engine.Tool) string {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	chat, err := chatapi.New("assistant", together.Model{
		Name: "upstream-model", APIKey: "upstream-only", BaseURL: up.URL + "/v1",
	}, "configured instruction", tools, nil)
	if err != nil {
		t.Fatal(err)
	}
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chat.ServeHTTP(w, r.WithContext(profile.WithProfiler(r.Context(), profiler)))
	}))
	t.Cleanup(local.Close)
	return local.URL
}

func post(t *testing.T, base, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer client-placeholder")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func read(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCallerToolsStayOnWireAndTranscriptsStaySeparate(t *testing.T) {
	var calls atomic.Int32
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model       string
			Tools       []json.RawMessage
			Temperature float64
			Messages    []struct{ Role, Content, ToolCallID string }
		}
		raw := read(t, r.Body)
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer upstream-only" ||
			body.Model != "upstream-model" || body.Temperature != 0.25 || len(body.Tools) != 1 ||
			body.Messages[0].Content != "configured instruction" || !strings.Contains(raw, `"response_format"`) {
			t.Errorf("wrong upstream request %s", raw)
		}
		if calls.Add(1) == 1 {
			if len(body.Messages) != 4 || !strings.Contains(raw, `"tool_call_id":"old-17"`) {
				t.Errorf("history lost: %s", raw)
			}
		} else if len(body.Messages) != 2 || strings.Contains(raw, "old-17") {
			t.Errorf("history leaked: %s", raw)
		}
		io.WriteString(w, `{"id":"provider-id","model":"upstream-model","object":"chat.completion","created":3,"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-104","type":"function","function":{"name":"client_tool","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":12}}`)
	}, engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "server_tool"}, Call: func(context.Context, json.RawMessage) (string, error) {
		t.Fatal("server-side tool executed for caller tools")
		return "", nil
	}})
	for _, transcript := range []string{
		`[{"role":"user","content":"first"},{"role":"assistant","content":null,"tool_calls":[{"id":"old-17","type":"function","function":{"name":"client_tool","arguments":"{}"}}]},{"role":"tool","tool_call_id":"old-17","content":"tool result"}]`,
		`[{"role":"user","content":"second caller"}]`,
	} {
		body := `{"model":"assistant","messages":` + transcript + `,"temperature":0.25,"response_format":{"type":"json_object"},"tools":[{"type":"function","function":{"name":"client_tool","parameters":{"type":"object"}}}]}`
		resp := post(t, url, body)
		out := read(t, resp.Body)
		if resp.StatusCode != 200 || !strings.Contains(out, `"model":"assistant"`) || !strings.Contains(out, `"id":"call-104"`) || !strings.Contains(out, `"total_tokens":12`) {
			t.Fatal(resp.StatusCode, out)
		}
	}
}

func TestStreamingDeliversBeforeUpstreamFinishesAndCancels(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"model\":\"upstream-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(stopped)
	})
	req, err := http.NewRequestWithContext(ctx, "POST", url+"/v1/chat/completions", strings.NewReader(`{"model":"assistant","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, `"model":"assistant"`) || !strings.Contains(line, "hello") {
		t.Fatal(line, err)
	}
	resp.Body.Close()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("upstream did not cancel")
	}
}

type captureEvents chan profile.Event

func (e captureEvents) Record(event profile.Event) { e <- event }

func TestConfiguredToolCallsAndBufferedStream(t *testing.T) {
	var calls atomic.Int32
	tool := engine.Tool{
		ToolDefinition: engine.ToolDefinition{Name: "render", Description: "render", InputSchema: json.RawMessage(`{"type":"object","required":["size"]}`)},
		CallContent: func(ctx context.Context, input json.RawMessage) (engine.ToolResult, error) {
			if string(input) != `{"size":2}` {
				t.Errorf("bad tool arguments %s", input)
			}
			return engine.ToolResult{Content: []engine.Block{{Type: "text", Text: "model-only progress"}}, Output: []engine.Block{{Type: "image", URI: "urn:preview"}}}, nil
		},
	}
	tools := []engine.Tool{tool}
	var wantTools []any
	if err := json.Unmarshal([]byte(`[
		{"type":"function","function":{"name":"render","description":"render","parameters":{"type":"object","required":["size"]}}}
	]`), &wantTools); err != nil {
		t.Fatal(err)
	}
	events := make(captureEvents, 32)
	profiler := profile.New(events)
	profiler.SetEnabled(true)
	url := serveWithProfiler(t, profiler, func(w http.ResponseWriter, r *http.Request) {
		body := read(t, r.Body)
		var request struct {
			Stream *bool
			Tools  []any
		}
		if err := json.Unmarshal([]byte(body), &request); err != nil || request.Stream == nil || *request.Stream ||
			!reflect.DeepEqual(request.Tools, wantTools) {
			t.Errorf("managed options %s", body)
		}
		if calls.Add(1) == 1 {
			fmt.Fprint(w, `{"id":"r1","choices":[{"index":0,"message":{"role":"assistant","content":"starting","tool_calls":[{"id":"render-3","type":"function","function":{"name":"render","arguments":"{\"size\":2}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		if !strings.Contains(body, "model-only progress") || !strings.Contains(body, `"tool_call_id":"render-3"`) || strings.Contains(body, "urn:preview") || strings.Contains(body, `"tool_choice"`) {
			t.Errorf("bad followup %s", body)
		}
		fmt.Fprint(w, `{"id":"r2","model":"remote","created":4,"choices":[{"index":0,"message":{"role":"assistant","content":"done","reasoning":"hidden"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":1,"total_tokens":8}}`)
	}, tools...)
	tool.InputSchema[0] = '!'
	tools[0] = engine.Tool{}
	resp := post(t, url, `{"model":"assistant","messages":[{"role":"user","content":"draw"}],"tool_choice":"required","stream":true,"stream_options":{"include_usage":true}}`)
	out := read(t, resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") || calls.Load() != 2 ||
		strings.Contains(out, "model-only progress") || strings.Contains(out, "hidden") || strings.Contains(out, "render-3") ||
		!strings.Contains(out, `"model":"assistant"`) || !strings.Contains(out, "urn:preview") || !strings.Contains(out, `"content":"starting\ndone"`) ||
		!strings.Contains(out, `"finish_reason":"stop"`) || !strings.HasSuffix(out, "data: [DONE]\n\n") ||
		strings.Contains(out, `"usage":`) || !strings.Contains(out, `"usage_per_call":[null,{"prompt_tokens":7,"completion_tokens":1,"total_tokens":8}]`) {
		t.Fatalf("%d\n%s", resp.StatusCode, out)
	}
	var attempts []profile.Event
	var toolInvocations int
	var root profile.Event
	byID := map[string]profile.Event{}
	for len(events) > 0 {
		e := <-events
		byID[e.SpanID] = e
		switch e.Name {
		case "agent.request":
			root = e
		case "model.attempt":
			attempts = append(attempts, e)
		case "tool.invoke":
			toolInvocations++
		}
		if e.Name != "model.attempt" && (e.TokensIn != nil || e.TokensOut != nil) {
			t.Fatal("duplicate accounting on outer span")
		}
	}
	if len(attempts) != 2 || toolInvocations != 1 {
		t.Fatalf("got %d attempts and %d tool invocations", len(attempts), toolInvocations)
	}
	if root.SpanID == "" || root.Failed {
		t.Fatal("missing successful request root")
	}
	for _, e := range byID {
		for depth := 0; e.SpanID != root.SpanID; depth++ {
			if depth >= len(byID) {
				t.Fatal("cyclic request spans")
			}
			parent, ok := byID[e.ParentSpanID]
			if !ok || parent.TraceID != root.TraceID {
				t.Fatalf("orphan span %s", e.Name)
			}
			e = parent
		}
	}
	first, final := attempts[0], attempts[1]
	if first.TokensIn != nil || first.TokensOut != nil || final.TokensIn == nil || *final.TokensIn != 7 || final.TokensOut == nil || *final.TokensOut != 1 {
		t.Fatal("incorrect per-round usage")
	}

}

func TestOriginsModelsAndPrivateUpstreamErrors(t *testing.T) {
	s, err := chatapi.New("assistant", together.Model{}, "", nil, []string{"http://localhost:3000"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host, origin string
		status       int
	}{
		{"localhost:8080", "http://example.com", 403}, {"example.com:8080", "http://example.com:8080", 403},
		{"127.0.0.1:8080", "http://localhost:8765", 403}, {"localhost:8080", "http://localhost:8080", 204},
		{"127.0.0.1:8080", "http://localhost:3000", 204},
	} {
		r := httptest.NewRequest("OPTIONS", "http://"+tc.host+"/v1/chat/completions", nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Access-Control-Request-Headers", "authorization,x-stainless-os")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.status || (w.Code == 204 && w.Header().Get("Access-Control-Allow-Origin") != tc.origin) {
			t.Errorf("%v: %d", tc, w.Code)
		}
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/v1/models", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"assistant"`) {
		t.Fatal(w.Code, w.Body)
	}
	url := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "upstream-only", 429) })
	resp := post(t, url, `{"model":"assistant","messages":[{"role":"user","content":"hi"}]}`)
	if got := read(t, resp.Body); resp.StatusCode != 429 || strings.Contains(got, "upstream-only") {
		t.Fatal(resp.StatusCode, got)
	}
}

func TestManagedMediaAcrossRounds(t *testing.T) {
	var rounds atomic.Int32
	tool := engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "run"}, Call: func(context.Context, json.RawMessage) (string, error) { return "feedback", nil }}
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if rounds.Add(1) == 1 {
			fmt.Fprint(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":[{"type":"text","text":"<think>private</think>before"},{"type":"input_audio","input_audio":{"format":"wav","data":"AQI="}}],"audio":{"id":"audio-first","transcript":"alpha","data":"AA==","expires_at":10,"private_trace":"hidden"},"tool_calls":[{"id":"c7","type":"function","function":{"name":"run","arguments":"{}"}}]}}],"usage":{"total_tokens":9}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","choices":[{"message":{"role":"assistant","content":[{"type":"reasoning","text":"secret"},{"type":"text","text":"after"},{"type":"video_url","video_url":{"url":"urn:clip"}}],"audio":{"id":"audio-final","transcript":"beta","private_trace":"hidden"}},"finish_reason":"stop"}],"usage":{"total_tokens":4,"completion_tokens_details":{"audio_tokens":2}}}`)
	}, tool)
	resp := post(t, url, `{"model":"assistant","messages":[{"role":"user","content":"create audio"}],"modalities":["text","audio"],"audio":{"format":"wav","voice":"alloy"}}`)
	out := read(t, resp.Body)
	var reply struct {
		Choices []struct {
			Message struct {
				Content string
				Parts   []struct {
					Type       string
					Audio      struct{ ID string }
					InputAudio map[string]any `json:"input_audio"`
				} `json:"content_parts"`
				Audio struct{ ID string }
			}
		}
		Usage struct {
			Total   int `json:"total_tokens"`
			Details struct {
				Audio int `json:"audio_tokens"`
			} `json:"completion_tokens_details"`
		}
		UsagePerCall []json.RawMessage `json:"usage_per_call"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil || resp.StatusCode != 200 || len(reply.Choices) != 1 {
		t.Fatal(resp.StatusCode, out, err)
	}
	m := reply.Choices[0].Message
	var kinds []string
	for _, p := range m.Parts {
		kinds = append(kinds, p.Type)
	}
	if strings.Join(kinds, ",") != "text,input_audio,audio,text,video_url,audio" || m.Content != "before\nafter" ||
		m.Parts[1].InputAudio["data"] != "AQI=" || m.Parts[2].Audio.ID != "audio-first" ||
		m.Parts[5].Audio.ID != "audio-final" || m.Audio.ID != "audio-final" ||
		reply.Usage.Total != 13 || reply.Usage.Details.Audio != 0 || len(reply.UsagePerCall) != 2 ||
		strings.Contains(out, "private") || strings.Contains(out, "hidden") || strings.Contains(out, "secret") {
		t.Fatal(out)
	}
}

func TestManagedUsageCoversEveryRound(t *testing.T) {
	tool := engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "run"}, Call: func(context.Context, json.RawMessage) (string, error) { return "feedback", nil }}
	const (
		first       = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"completion_tokens_details":{"reasoning_tokens":3},"prompt_tokens_details":{"cached_tokens":5}}`
		second      = `{"prompt_tokens":150,"completion_tokens":20,"total_tokens":170,"completion_tokens_details":{"reasoning_tokens":4},"prompt_tokens_details":{"cached_tokens":0}}`
		audioOnly   = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"completion_tokens_details":{"audio_tokens":2}}`
		fractional  = `{"total_tokens":1,"cost":0.5,"tier":"flex"}`
		fractional2 = `{"total_tokens":2,"cost":0.25,"tier":"flex"}`
		nullDetails = `{"prompt_tokens":100,"prompt_tokens_details":null}`
		nullDetail2 = `{"prompt_tokens":150,"prompt_tokens_details":null}`
		withDetails = `{"prompt_tokens":150,"prompt_tokens_details":{"cached_tokens":0}}`
	)
	for _, tc := range []struct {
		name        string
		usages      []string // Each upstream call's usage; "" omits it.
		wantUsage   string   // "": usage omitted.
		wantPerCall string   // "": usage_per_call omitted.
	}{
		{name: "details summed", usages: []string{first, second},
			wantUsage: `{"completion_tokens":30,"completion_tokens_details":{"reasoning_tokens":7},"prompt_tokens":250,"prompt_tokens_details":{"cached_tokens":5},"total_tokens":280}`},
		{name: "details in one round", usages: []string{audioOnly, second},
			wantUsage:   `{"completion_tokens":30,"prompt_tokens":250,"total_tokens":280}`,
			wantPerCall: "[" + audioOnly + "," + second + "]"},
		{name: "fractional and non-numeric", usages: []string{fractional, fractional2},
			wantUsage:   `{"cost":0.75,"total_tokens":3}`,
			wantPerCall: "[" + fractional + "," + fractional2 + "]"},
		{name: "null in every round", usages: []string{nullDetails, nullDetail2}, wantUsage: `{"prompt_tokens":250}`},
		{name: "null in one round", usages: []string{nullDetails, withDetails},
			wantUsage:   `{"prompt_tokens":250}`,
			wantPerCall: "[" + nullDetails + "," + withDetails + "]"},
		{name: "round omits usage", usages: []string{"", second}, wantPerCall: "[null," + second + "]"},
		{name: "no round reports usage", usages: []string{"", ""}},
		{name: "single round", usages: []string{first}, wantUsage: first},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var rounds atomic.Int32
				url := serve(t, func(w http.ResponseWriter, r *http.Request) {
					round := int(rounds.Add(1))
					usage := ""
					if u := tc.usages[round-1]; u != "" {
						usage = `,"usage":` + u
					}
					if round < len(tc.usages) {
						fmt.Fprint(w, `{"id":"1","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"run","arguments":"{}"}}]}}]`+usage+`}`)
						return
					}
					fmt.Fprint(w, `{"id":"2","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]`+usage+`}`)
				}, tool)
				resp := post(t, url, fmt.Sprintf(`{"model":"assistant","messages":[{"role":"user","content":"go"}],"stream":%t,"stream_options":{"include_usage":true}}`, stream))
				out := read(t, resp.Body)
				if resp.StatusCode != 200 || int(rounds.Load()) != len(tc.usages) {
					t.Fatalf("managed request: status %d after %d rounds, want 200 after %d: %s", resp.StatusCode, rounds.Load(), len(tc.usages), out)
				}
				chunks := []string{out}
				if stream {
					chunks = nil
					for _, line := range strings.Split(out, "\n") {
						if data, ok := strings.CutPrefix(line, "data: "); ok && data != "[DONE]" {
							chunks = append(chunks, data)
						}
					}
				}
				// Compare wire bytes: integer formatting and raw passthrough are the contract.
				var gotUsage, gotPerCall string
				for _, chunk := range chunks {
					var reply struct {
						Usage        json.RawMessage
						UsagePerCall json.RawMessage `json:"usage_per_call"`
					}
					if err := json.Unmarshal([]byte(chunk), &reply); err != nil {
						t.Fatalf("decode %s: %v", chunk, err)
					}
					if reply.Usage != nil || reply.UsagePerCall != nil {
						gotUsage, gotPerCall = string(reply.Usage), string(reply.UsagePerCall)
					}
				}
				if gotUsage != tc.wantUsage || gotPerCall != tc.wantPerCall {
					t.Errorf("usage = %s, usage_per_call = %s; want %s, %s\n%s", gotUsage, gotPerCall, tc.wantUsage, tc.wantPerCall, out)
				}
			})
		}
	}
}

func TestLastAllowedRoundCannotRunUnreportableTool(t *testing.T) {
	var requests, effects atomic.Int32
	tool := engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "record"}, Call: func(context.Context, json.RawMessage) (string, error) {
		effects.Add(1)
		return "recorded", nil
	}}
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-%d","type":"function","function":{"name":"record","arguments":"{}"}}]}}]}`, n)
	}, tool)
	resp := post(t, url, `{"model":"assistant","messages":[{"role":"user","content":"record"}]}`)
	out := read(t, resp.Body)
	if resp.StatusCode != 502 || !strings.Contains(out, "32-round limit") || requests.Load() != 32 || effects.Load() != 31 {
		t.Fatalf("status %d, requests %d, effects %d, response %s", resp.StatusCode, requests.Load(), effects.Load(), out)
	}
}

func TestFailedProviderMarksRequestAndAttempt(t *testing.T) {
	events := make(captureEvents, 8)
	p := profile.New(events)
	p.SetEnabled(true)
	base := serveWithProfiler(t, p, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"private upstream detail\"},\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":0}}\n\n")
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"private upstream detail"},"usage":{"prompt_tokens":5,"completion_tokens":0}}`)
	})
	for _, stream := range []bool{false, true} {
		req := fmt.Sprintf(`{"model":"assistant","messages":[{"role":"user","content":"hi"}],"stream":%t}`, stream)
		response := post(t, base, req)
		output := read(t, response.Body)
		if strings.Contains(output, "private upstream detail") || !strings.Contains(output, "error") {
			t.Fatal("incorrect error redaction")
		}
		if stream {
			if response.StatusCode != 200 || !strings.HasSuffix(output, "data: [DONE]\n\n") {
				t.Fatalf("failed stream: %d %q", response.StatusCode, output)
			}
		} else if response.StatusCode != 429 {
			t.Fatalf("upstream status %d", response.StatusCode)
		}
		if len(events) != 2 {
			t.Fatalf("got %d spans, want 2", len(events))
		}
		attempt, root := <-events, <-events
		if attempt.TokensIn == nil || *attempt.TokensIn != 5 || attempt.TokensOut == nil || *attempt.TokensOut != 0 || root.TokensIn != nil || root.TokensOut != nil {
			t.Fatal("lost or duplicated billed failure usage")
		}

		if !attempt.Failed || !root.Failed || attempt.Name != "model.attempt" || root.Name != "agent.request" || attempt.ParentSpanID != root.SpanID {
			t.Fatalf("incorrect failed trace, attempt %v, root %v", attempt, root)
		}
	}
}

func TestInvalidConfiguredSchemaOnlyAffectsManagedRequests(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"done"}}]}`)
	}, engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "invalid", InputSchema: json.RawMessage("{")}})
	const prefix = `{"model":"assistant","messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct {
		options string
		status  int
	}{
		{"", http.StatusInternalServerError},
		{`,"n":2`, http.StatusBadRequest},
		{`,"tools":[]`, http.StatusOK},
		{`,"functions":[]`, http.StatusOK},
	} {
		resp := post(t, url, prefix+tc.options+"}")
		if body := read(t, resp.Body); resp.StatusCode != tc.status ||
			(tc.status == http.StatusInternalServerError && !strings.Contains(body, "Configured tool has an invalid schema.")) {
			t.Errorf("options %q: status %d, body %s", tc.options, resp.StatusCode, body)
		}
	}
}

func TestDuplicateToolNamesFailConstruction(t *testing.T) {
	tools := []engine.Tool{
		{ToolDefinition: engine.ToolDefinition{Name: "search"}},
		{ToolDefinition: engine.ToolDefinition{Name: "fetch"}},
		{ToolDefinition: engine.ToolDefinition{Name: "search"}},
	}
	handler, err := chatapi.New("assistant", together.Model{}, "", tools, nil)
	if handler != nil || err == nil || err.Error() != `duplicate tool name "search"` {
		t.Errorf("New(duplicate tools) = %v, %v, want error naming %q", handler, err, "search")
	}
}

func BenchmarkManagedToolCatalog(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	b.Cleanup(upstream.Close)
	for _, size := range []int{1, 32} {
		b.Run(fmt.Sprintf("tools=%d", size), func(b *testing.B) {
			tools := make([]engine.Tool, size)
			for i := range tools {
				tools[i].Name = fmt.Sprintf("tool_%d", i)
				tools[i].InputSchema = json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)
			}
			server, err := chatapi.New("agent", together.Model{Name: "upstream", BaseURL: upstream.URL}, "", tools, nil)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodPost, "http://localhost/v1/chat/completions",
					strings.NewReader(`{"model":"agent","messages":[{"role":"user","content":"hello"}]}`))
				w := httptest.NewRecorder()
				server.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("completion status %d: %s", w.Code, w.Body)
				}
			}
		})
	}
}
