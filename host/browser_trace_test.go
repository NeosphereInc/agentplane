package host

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/spawn"
)

const consoleOrigin = "http://localhost:8080"

func consoleRequest(method, path string) *http.Request {
	r := httptest.NewRequest(method, consoleOrigin+path, nil)
	r.Header.Set("Origin", consoleOrigin)
	r.Header.Set("X-AgentPlane-UI", "1")
	return r
}

func invokeConsole(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func reserveTrace(t *testing.T, h http.Handler) string {
	t.Helper()
	w := invokeConsole(h, consoleRequest("POST", "/ui/traces"))
	var handle struct{ ID string }
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &handle) != nil || handle.ID == "" {
		t.Fatalf("create capture: status %d, body %q", w.Code, w.Body.String())
	}
	return handle.ID
}
func captureChat(id string) *http.Request {
	r := consoleRequest("POST", "/v1/chat/completions")
	r.Header.Set(browserCaptureHeader, id)
	return r
}
func finishTrace(h http.Handler, id string) *httptest.ResponseRecorder {
	return invokeConsole(h, consoleRequest("POST", "/ui/traces/"+id+"/finish"))
}

func TestOverlappingBrowserTraces(t *testing.T) {
	operator := &captureControl{profiler: profile.New(nil)}
	traces := newBrowserTraces(operator)
	defer traces.close()
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	record := profile.NewRecordedFunction("test.message", func(ctx context.Context, first bool) (string, error) {
		if first {
			close(started)
			<-release
		}
		return "ok", nil
	})
	fast, slow := "", ""
	h := traces.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out, _ := record.Call(r.Context(), r.Header.Get(browserCaptureHeader) == slow)
		fmt.Fprint(w, out)
	}))
	slow, fast = reserveTrace(t, h), reserveTrace(t, h)
	slowDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { slowDone <- invokeConsole(h, captureChat(slow)) }()
	<-started
	if err := operator.set(t.Context(), true); err != errCaptureConflict {
		t.Fatalf("operator enable during browser send = %v", err)
	}
	if w := invokeConsole(h, captureChat(slow)); w.Code != 409 {
		t.Fatalf("second claim = %d", w.Code)
	}
	quick := invokeConsole(h, captureChat(fast))
	fastTrace := finishTrace(h, fast)
	close(release)
	previous := <-slowDone
	slowTrace := finishTrace(h, slow)
	for _, c := range []struct{ chat, trace, other *httptest.ResponseRecorder }{{quick, fastTrace, previous}, {previous, slowTrace, quick}} {
		own, other := c.chat.Header().Get("X-Trace-ID"), c.other.Header().Get("X-Trace-ID")
		if c.chat.Code != 200 || c.trace.Code != 200 || c.trace.Header().Get("Content-Type") != "application/octet-stream" || own == "" || other == "" || !bytes.Contains(c.trace.Body.Bytes(), []byte(own)) || bytes.Contains(c.trace.Body.Bytes(), []byte(other)) || !bytes.Contains(c.trace.Body.Bytes(), []byte("test.message")) {
			t.Fatalf("crossed or missing capture: chat %d, trace %d, own %q, other %q", c.chat.Code, c.trace.Code, own, other)
		}
	}
	if w := finishTrace(h, fast); w.Code != 404 {
		t.Fatalf("repeated fetch = %d", w.Code)
	}
}

func TestBrowserTraceControlsAndBounds(t *testing.T) {
	traces := newBrowserTraces(nil)
	h := traces.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) }))
	defer traces.close()
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "http://localhost:8765") },
		func(r *http.Request) { r.Host = "example.org"; r.Header.Set("Origin", "http://example.org") },
		func(r *http.Request) { r.Header.Del("X-AgentPlane-UI") },
		func(r *http.Request) { r.Header.Add("Origin", consoleOrigin) },
	} {
		r := consoleRequest("POST", "/ui/traces")
		change(r)
		if w := invokeConsole(h, r); w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("invalid origin/control header: status %d", w.Code)
		}
	}
	id := reserveTrace(t, h)
	if w := finishTrace(h, id); w.Code != 409 {
		t.Fatalf("unclaimed finish = %d", w.Code)
	}
	foreign := captureChat(id)
	foreign.Header.Set("Origin", "http://localhost:8765")
	if w := invokeConsole(h, foreign); w.Code != 403 {
		t.Fatalf("foreign capture send = %d", w.Code)
	}
	preflight := consoleRequest("OPTIONS", "/v1/chat/completions")
	preflight.Header.Set("Access-Control-Request-Headers", "content-type, x-agentplane-capture")
	if w := invokeConsole(h, preflight); w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("capture preflight = %d", w.Code)
	}
	for i := 1; i < browserCaptureLimit; i++ {
		reserveTrace(t, h)
	}
	if w := invokeConsole(h, consoleRequest("POST", "/ui/traces")); w.Code != 429 {
		t.Fatalf("capacity limit = %d", w.Code)
	}
	traces.mu.Lock()
	entry := traces.entries[id]
	traces.mu.Unlock()
	if w := invokeConsole(h, consoleRequest("DELETE", "/ui/traces/"+id)); w.Code != 204 {
		t.Fatalf("abandon = %d", w.Code)
	}
	<-entry.done
	if _, err := os.Stat(filepath.Dir(entry.output.Endpoint)); !os.IsNotExist(err) {
		t.Fatalf("abandoned socket directory: %v", err)
	}
	if w := invokeConsole(h, captureChat(id)); w.Code != 404 {
		t.Fatalf("abandoned handle = %d", w.Code)
	}
	if w := invokeConsole(h, consoleRequest("POST", "/v1/chat/completions")); w.Code != 202 {
		t.Fatalf("normal chat under capacity = %d", w.Code)
	}

	buffer := traceBuffer{limit: 4}
	if _, err := io.WriteString(&buffer, "1234"); err != nil {
		t.Fatal(err)
	}
	if n, err := io.WriteString(&buffer, "5"); n != 0 || err == nil || buffer.data.Len() != 4 {
		t.Fatalf("over-limit write = %d, %v, len %d", n, err, buffer.data.Len())
	}
}

func TestBrowserTraceExpiresWithoutDownload(t *testing.T) {
	traces := newBrowserTraces(nil)
	traces.ttl = time.Millisecond * 25
	defer traces.close()
	id, status, err := traces.create(t.Context(), consoleOrigin)
	if err != nil {
		t.Fatalf("create = %d, %v", status, err)
	}
	traces.mu.Lock()
	entry := traces.entries[id]
	traces.mu.Unlock()
	select {
	case <-entry.done:
	case <-time.After(2 * time.Second):
		t.Fatal("collector did not reap expired trace")
	}
	if _, err := os.Stat(filepath.Dir(entry.output.Endpoint)); !os.IsNotExist(err) {
		t.Fatalf("expired trace socket remains: %v", err)
	}
}

func TestHostBrowserTraceIncludesWorkers(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || len(q.Messages) < 2 {
			t.Errorf("upstream request: %v", err)
			http.Error(w, "invalid", 400)
			return
		}
		role, last := q.Messages[0].Content, q.Messages[len(q.Messages)-1]
		if last.Role == "user" && role != "reviewer" {
			next := "editor"
			if role == "editor" {
				next = "reviewer"
			}
			args, _ := json.Marshal(map[string]any{"agent": map[string]string{"prompt": next}, "task": "private worker task"})
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"child","type":"function","function":{"name":"spawn_agent","arguments":%q}}]}}]}`, args)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"checked"}}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`)
	}))
	defer upstream.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Open(t.Context(), Config{Name: "writer", System: "writer", Model: "fixture", BaseURL: upstream.URL, SpawnEnabled: true}, WithWorkerExecutable(exe))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	s := httptest.NewServer(rt.Handler())
	defer s.Close()
	request := func(path, handle, payload string) ([]byte, http.Header, int) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), "POST", s.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Origin", s.URL)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-AgentPlane-UI", "1")
		if handle != "" {
			r.Header.Set(browserCaptureHeader, handle)
		}
		resp, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return body, resp.Header, resp.StatusCode
	}
	data, _, status := request("/ui/traces", "", "{}")
	var id struct{ ID string }
	if status != 201 || json.Unmarshal(data, &id) != nil || id.ID == "" {
		t.Fatalf("create = %d %q", status, data)
	}
	answer, head, status := request("/v1/chat/completions", id.ID, `{"model":"writer","messages":[{"role":"user","content":"private root message"}]}`)
	if status != 200 || !bytes.Contains(answer, []byte("checked")) {
		t.Fatalf("chat = %d %s", status, answer)
	}
	trace, _, status := request("/ui/traces/"+id.ID+"/finish", "", "{}")
	if status != 200 {
		t.Fatalf("download = %d %q", status, trace)
	}
	for _, label := range []string{head.Get("X-Trace-ID"), "agent.request", "agent.spawn", "group.handle", "Producer 1", "Producer 2", "Producer 3", "parent_span_id", "tokens_in"} {
		if label == "" || !bytes.Contains(trace, []byte(label)) {
			t.Errorf("missing trace field %q", label)
		}
	}
	for _, s := range []string{"private worker task", "private root message", "checked", id.ID} {
		if bytes.Contains(trace, []byte(s)) {
			t.Errorf("trace contains private fixture value %q", s)
		}
	}
	if decoder := os.Getenv("PERFETTO_TRACE_PROCESSOR"); decoder != "" {
		file := filepath.Join(t.TempDir(), "message.pftrace")
		if err := os.WriteFile(file, trace, 0600); err != nil {
			t.Fatal(err)
		}
		sql := `select count(*) as linked_workers from slice child
			join flow f on f.slice_in=child.id
			join slice marker on marker.id=f.slice_out
			join slice parent on parent.id=marker.parent_id
			where child.name='group.handle' and parent.name='agent.spawn'
			and extract_arg(child.arg_set_id,'debug.parent_span_id')=extract_arg(parent.arg_set_id,'debug.span_id')
			and extract_arg(child.arg_set_id,'debug.trace_id')=extract_arg(parent.arg_set_id,'debug.trace_id')`
		out, err := exec.CommandContext(t.Context(), decoder, "query", file, sql).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("| 2 |")) {
			t.Fatalf("Perfetto worker links: %s, %v", out, err)
		}
	}

}

func TestWorkerFinishesAfterBrowserCollectorRetires(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"finished"}}]}`)
	}))
	defer upstream.Close()
	lost := make(chan struct{}, 1)
	tree, err := spawn.NewRoot(t.Context(), spawn.StopWithRoot, func() { lost <- struct{}{} })
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	plan := workerPlan{
		Agent:         Config{Model: "fixture", BaseURL: upstream.URL},
		BrowserSocket: filepath.Join(t.TempDir(), "retired.sock"),
	}
	config, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := tree.Spawn(t.Context(), spawn.Child{Config: config}, "complete this task", profile.TraceParent{})
	if err != nil || len(blocks) != 1 || blocks[0].Text != "finished" {
		t.Fatalf("worker result with retired trace: %v, %v", blocks, err)
	}
	select {
	case <-lost:
	case <-time.After(time.Second):
		t.Fatal("worker did not report trace loss")
	}
}
