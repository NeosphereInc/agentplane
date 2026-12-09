package host

import (
	"bufio"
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
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestUnavailableProfilingSocketStaysOff(t *testing.T) {
	cfg := Config{TraceOutput: &TraceOutput{Kind: "perfetto", Endpoint: filepath.Join(t.TempDir(), "missing")}}
	ctl, err := cfg.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = ctl.set(t.Context(), true); err == nil || ctl.profiler.Enabled() {
		t.Fatal("enabled despite unavailable socket")
	}
	if err = ctl.close(); err != nil {
		t.Fatal(err)
	}
}

func TestBuiltCLIProfilesLiveCompletions(t *testing.T) {
	var mu sync.Mutex
	var batches []string
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		batches = append(batches, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	}))
	defer receiver.Close()
	release := make(chan struct{})
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Stream bool }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if !body.Stream {
			fmt.Fprint(w, `{"id":"test","choices":[{"message":{"content":"finished"}}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		http.NewResponseController(w).Flush()
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	c := startTestProfileCLI(t, buildTestCLI(t), upstream.URL, TraceOutput{"otlp_http", receiver.URL})
	control, chat := c.control, c.chat
	read := func(r *http.Response) string {
		t.Helper()
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	control(true, "wrong", "", 401)
	control(true, "fixture", "http://127.0.0.1:8765", 403)
	off := chat(false)
	read(off)
	mu.Lock()
	n := len(batches)
	mu.Unlock()
	if n != 0 {
		t.Fatal("disabled profiler contacted receiver")
	}
	control(true, "fixture", "", 200)
	control(true, "fixture", "", 200)
	regular := chat(false)
	if !strings.Contains(read(regular), "finished") {
		t.Fatal("missing nonstream output")
	}
	stream := chat(true)
	<-started
	control(false, "fixture", "", 200)
	control(false, "fixture", "", 200)
	close(release)
	if wire := read(stream); !strings.Contains(wire, "[DONE]") || !strings.Contains(wire, "first") || !strings.Contains(wire, "completion_tokens") {
		t.Fatal("stream or usage truncated")
	}
	offAgain := chat(false)
	read(offAgain)
	c.stop()
	type span struct {
		TraceID, Name string
		Attributes    []struct {
			Key   string
			Value struct{ IntValue string }
		}
	}
	totals := map[string]map[string]string{}
	mu.Lock()
	defer mu.Unlock()
	for _, b := range batches {
		if strings.Contains(b, "SECRET-FIXTURE") {
			t.Fatal("prompt in telemetry")
		}
		var batch struct {
			ResourceSpans []struct{ ScopeSpans []struct{ Spans []span } }
		}
		if err := json.Unmarshal([]byte(b), &batch); err != nil {
			t.Fatal(err)
		}
		for _, resource := range batch.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, sp := range scope.Spans {
					if sp.Name != "model.attempt" {
						continue
					}
					if _, duplicate := totals[sp.TraceID]; duplicate {
						t.Fatal("duplicate model attempt")
					}
					totals[sp.TraceID] = map[string]string{}
					for _, a := range sp.Attributes {
						totals[sp.TraceID][a.Key] = a.Value.IntValue
					}
				}
			}
		}
	}
	for _, test := range []struct {
		r       *http.Response
		in, out string
	}{{regular, "3", "4"}, {stream, "7", "0"}} {
		counts := totals[test.r.Header.Get("X-Trace-ID")]
		if counts["tokens_in"] != test.in || counts["tokens_out"] != test.out {
			t.Errorf("counts = %v, want %s/%s", counts, test.in, test.out)
		}
	}
	if len(totals) != 2 {
		t.Errorf("traced %d attempts, want 2", len(totals))
	}
}

func buildTestCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "agent-engine")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	build.Dir = "../cmd/agent-engine"
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, b)
	}
	return binary
}

type testProfileCLI struct {
	t   *testing.T
	ctx context.Context
	cmd *exec.Cmd
	v1  string
}

func startTestProfileCLI(t *testing.T, binary, upstream string, output TraceOutput) *testProfileCLI {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cfg := Config{Name: "agent", Model: "test", BaseURL: upstream, TraceOutput: &output, ProfilingTokenEnv: "TEST_TRACE_OPERATOR"}
	configJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "-config", string(configJSON), "-port", "0")
	cmd.Env = append(os.Environ(), "TEST_TRACE_OPERATOR=fixture")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("startup %v", err)
	}
	_, v1, ok := strings.Cut(strings.TrimSpace(line), " at ")
	if !ok {
		t.Fatalf("startup %q", line)
	}

	return &testProfileCLI{t, ctx, cmd, v1}
}
func (c *testProfileCLI) control(on bool, token, origin string, want int) {
	t := c.t
	t.Helper()
	req, err := http.NewRequestWithContext(c.ctx, "PUT", strings.TrimSuffix(c.v1, "/v1")+"/admin/profiling", strings.NewReader(fmt.Sprintf(`{"enabled":%t}`, on)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("PUT returned %d want %d", resp.StatusCode, want)
	}
	if want == 200 {
		var applied struct{ Enabled *bool }
		if json.NewDecoder(resp.Body).Decode(&applied) != nil || applied.Enabled == nil || *applied.Enabled != on {
			t.Fatal("missing applied state")
		}
	}
}

func (c *testProfileCLI) chat(stream bool) *http.Response {
	t := c.t
	t.Helper()
	body := fmt.Sprintf(`{"model":"agent","stream":%t,"messages":[{"role":"user","content":"SECRET-FIXTURE"}]}`, stream)
	req, err := http.NewRequestWithContext(c.ctx, "POST", c.v1+"/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("chat %d", resp.StatusCode)
	}
	if len(resp.Header.Get("X-Trace-ID")) != 32 {
		t.Fatal("missing trace id")
	}
	return resp
}

func (c *testProfileCLI) stop() {
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		c.t.Fatal(err)
	}
	if err := c.cmd.Wait(); err != nil {
		c.t.Fatalf("exit: %v: %s", err, c.cmd.Stderr)
	}
}

func TestBuiltCLIRotatesPerfettoCapture(t *testing.T) {
	// Darwin bounds the full Unix socket path at 104 bytes.
	dir, err := os.MkdirTemp("/tmp", "agent-trace-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "capture.sock")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer upstream.Close()
	binary := buildTestCLI(t)
	c := startTestProfileCLI(t, binary, upstream.URL, TraceOutput{"perfetto", socket})
	call := func() string {
		r := c.chat(false)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.Header.Get("X-Trace-ID")
	}
	var previous, between string
	for i := 0; i < 2; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%d.pftrace", i))
		listener := exec.CommandContext(c.ctx, binary, "trace-listen", "-socket", socket, "-out", path)
		var stderr bytes.Buffer
		listener.Stderr = &stderr
		if err := listener.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if listener.ProcessState == nil {
				listener.Process.Kill()
				listener.Wait()
			}
		})
		for {
			if _, err := os.Stat(path); err == nil {
				break
			}
			select {
			case <-c.ctx.Done():
				t.Fatal("listener did not start")
			case <-time.After(5 * time.Millisecond):
			}
		}
		c.control(true, "fixture", "", 200)
		id := call()
		c.control(false, "fixture", "", 200)
		if err := listener.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := listener.Wait(); err != nil {
			t.Fatalf("listener: %v: %s", err, &stderr)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(b, []byte(id)) || !bytes.Contains(b, []byte("model.attempt")) {
			t.Fatal("capture missing its request")
		}
		if i == 1 && (bytes.Contains(b, []byte(previous)) || bytes.Contains(b, []byte(between))) {
			t.Fatal("capture contains an earlier request")
		}
		previous = id
		c.control(true, "fixture", "", 503)
		between = call()
	}
	c.stop()
}
