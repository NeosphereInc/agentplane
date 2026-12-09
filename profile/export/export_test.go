package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NeosphereInc/agentplane/profile"
)

const traceID = "11111111111111111111111111111111"
const parentID = "2222222222222222"
const childID = "3333333333333333"

func testEvent(id, parent, name string) profile.Event {
	start := time.Now()
	return profile.Event{TraceID: traceID, SpanID: id, ParentSpanID: parent, Start: start, End: start.Add(7 * time.Millisecond), Name: name}
}

func capture(t *testing.T) (string, string, context.CancelFunc, <-chan error) {
	t.Helper()
	// macOS restricts the entire socket pathname to 104 bytes.
	dir, err := os.MkdirTemp("/tmp", "ae-trace-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket, out := filepath.Join(dir, "s"), filepath.Join(dir, "capture.pftrace")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Listen(ctx, socket, out) }()
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(out); err == nil {
			return socket, out, cancel, done
		}
		select {
		case err := <-done:
			t.Fatalf("listener: %v", err)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatal("listener did not start")
	return "", "", nil, nil
}

// A second test process independently connects, inherits only the test's trace
// identifiers, and reports the token counts of its own invocation.
func TestProducerProcess(t *testing.T) {
	path := os.Getenv("AGENT_ENGINE_TEST_TRACE_SOCKET")
	if path == "" {
		return
	}
	e, err := Open(t.Context(), "perfetto", path)
	if err != nil {
		t.Fatal(err)
	}
	var link profile.TraceParent
	if err := json.Unmarshal([]byte(os.Getenv("AGENT_ENGINE_TEST_TRACE_PARENT")), &link); err != nil {
		t.Fatal(err)
	}
	p := profile.New(e)
	p.SetEnabled(true)
	task := profile.WithTraceParent(profile.WithProfiler(t.Context(), p), link)
	call := profile.NewRecordedFunction("model.attempt", func(ctx context.Context, n int64) (int64, error) {
		profile.SetUsage(ctx, &n, nil)
		return n, nil
	})
	if _, err := call.Call(task, 19); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPerfettoAcrossProcesses(t *testing.T) {
	socket, out, stop, done := capture(t)
	parent, err := Open(t.Context(), "perfetto", socket)
	if err != nil {
		t.Fatal(err)
	}
	p := profile.New(parent)
	p.SetEnabled(true)
	call := profile.NewRecordedFunction("writer", func(ctx context.Context, _ struct{}) (profile.TraceParent, error) {
		link := profile.TraceParentFrom(ctx).Dispatch(ctx)
		encoded, err := json.Marshal(link)
		if err != nil {
			return link, err
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProducerProcess$")
		cmd.Env = []string{"AGENT_ENGINE_TEST_TRACE_SOCKET=" + socket, "AGENT_ENGINE_TEST_TRACE_PARENT=" + string(encoded)}
		if output, err := cmd.CombinedOutput(); err != nil {
			return link, fmt.Errorf("child: %s: %w", output, err)
		}
		return link, nil
	})
	root, err := call.Call(profile.WithProfiler(t.Context(), p), struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Close(); err != nil {
		t.Fatal(err)
	}
	// Once a producer drains, its packets are visible before listener shutdown.
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"Producer 1", "Producer 2", "writer", "model.attempt", "parent_span_id", root.SpanID, root.TraceID, "tokens_in", "dispatch"} {
		if !bytes.Contains(data, []byte(needle)) {
			t.Fatalf("missing %q", needle)
		}
	}
	var packets int
	for len(data) > 0 {
		key, n := binary.Uvarint(data)
		if key != 10 || n <= 0 {
			t.Fatal("invalid Trace.packet")
		}
		data = data[n:]
		size, n := binary.Uvarint(data)
		if n <= 0 || size == 0 || size > uint64(len(data)-n) {
			t.Fatal("truncated TracePacket")
		}
		data = data[n+int(size):]
		packets++
	}
	if packets < 8 {
		t.Fatalf("too few packets: %d", packets)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("listener socket was not removed")
	}
	// This optional independent oracle uses the official Perfetto binary.
	if tool := os.Getenv("PERFETTO_TRACE_PROCESSOR"); tool != "" {
		sql := `select count(*) as verified from slice s join flow f on f.slice_in=s.id
			join slice marker on marker.id=f.slice_out
			join slice writer on writer.id=marker.parent_id
			where writer.name='writer' and marker.name='dispatch' and s.name='model.attempt' and s.dur>=0
			and extract_arg(s.arg_set_id,'debug.tokens_in')=19
			and extract_arg(s.arg_set_id,'debug.parent_span_id')=extract_arg(writer.arg_set_id,'debug.span_id')
 and extract_arg(s.arg_set_id,'debug.trace_id')=extract_arg(writer.arg_set_id,'debug.trace_id');`
		out, err := exec.CommandContext(t.Context(), tool, "query", out, sql).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("| 1 |")) {
			t.Fatalf("Trace Processor: %s %v", out, err)
		}
	}
}

// A lone begin must reach the live file even if its body blocks indefinitely.
func TestPerfettoFlushesIdleBegin(t *testing.T) {
	socket, path, stop, done := capture(t)
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	e, err := Open(t.Context(), "perfetto", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	}()
	span := testEvent(parentID, "", "waiting.for.input")
	e.Begin(span)
	deadline := time.Now().Add(time.Second)
	for {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(span.SpanID)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("an idle producer did not flush its open span")
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.Record(span)
}

func TestDisconnectedProducerPreservesOtherProducer(t *testing.T) {
	socket, file, stop, done := capture(t)
	bad, err := openSocket(t.Context(), t.Context(), socket)
	if err != nil {
		t.Fatal(err)
	}
	open := testEvent(parentID, "", "unfinished")
	if err := bad.send(t.Context(), []item{{event: open, begin: true}}); err != nil {
		t.Fatal(err)
	}
	bad.conn.Write([]byte{0, 0, 0, 20, '{'})
	bad.conn.Close()
	good, err := Open(t.Context(), "perfetto", socket)
	if err != nil {
		t.Fatal(err)
	}
	good.Record(testEvent(childID, "", "completed"))
	if err := good.Close(); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("unreported truncated frame: %v", err)
	}
	data, err := os.ReadFile(file)
	if err != nil || !bytes.Contains(data, []byte("unfinished")) || !bytes.Contains(data, []byte("completed")) || !bytes.Contains(data, []byte("capture.incomplete")) {
		t.Fatal("trace did not retain partial and healthy producers")
	}
}

func TestExistingPathsPreserved(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ae-path-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path, out := filepath.Join(dir, "s"), filepath.Join(dir, "o")
	for _, existing := range []string{out, path} {
		if err := os.WriteFile(existing, []byte("owned"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Listen(t.Context(), path, out); err == nil {
			t.Fatal("existing path reused")
		}
		data, err := os.ReadFile(existing)
		if err != nil || string(data) != "owned" {
			t.Fatal("existing path changed")
		}
		os.Remove(existing)
	}
	os.Chmod(dir, 0755)
	if err := Listen(t.Context(), path, out); err == nil {
		t.Fatal("nonprivate socket directory accepted")
	}
}

type receivedTraces struct {
	ResourceSpans []struct {
		ScopeSpans []struct {
			Scope struct{ Name string }
			Spans []receivedSpan
		}
	}
}

// Decode the JSON at the receiver independently of the producer's wire types.
type receivedSpan struct {
	TraceID, SpanID, ParentSpanID string
	Start                         string `json:"startTimeUnixNano"`
	End                           string `json:"endTimeUnixNano"`
	Status                        map[string]int
	Attributes                    []struct {
		Key   string
		Value map[string]string
	}
}

func TestOTLPParentAndChild(t *testing.T) {
	var payloads [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "POST" || r.URL.Path != "/v1/traces" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong OTLP request")
		}
		var payload json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		payloads = append(payloads, payload)
		fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	e, err := Open(t.Context(), "otlp_http", server.URL+"/v1/traces")
	if err != nil {
		t.Fatal(err)
	}
	parent, child := testEvent(parentID, "", "parent"), testEvent(childID, parentID, "child")
	n := int64(0)
	child.TokensOut = &n
	child.Failed = true
	e.Begin(parent)
	e.Record(parent)
	e.Record(child)
	n = 42
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if len(payloads) < 2 {
		t.Fatalf("receiver got %d requests, want a probe and at least one export", len(payloads))
	}
	var got []receivedSpan
	for i, payload := range payloads {
		var x receivedTraces
		if err := json.Unmarshal(payload, &x); err != nil {
			t.Fatal(err)
		}
		if i == 0 && (x.ResourceSpans == nil || len(x.ResourceSpans) != 0) {
			t.Fatalf("readiness probe = %s, want empty resourceSpans array", payload)
		}
		for _, resource := range x.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				if scope.Scope.Name != "agent-engine" {
					t.Errorf("scope name = %q, want agent-engine", scope.Scope.Name)
				}
				got = append(got, scope.Spans...)
			}
		}
	}
	if len(got) != 2 {
		t.Fatalf("receiver got %d spans, want 2", len(got))
	}
	if root := got[0]; root.SpanID != parentID || root.Status != nil || root.Attributes != nil {
		t.Errorf("root span with no reported counts: %+v", root)
	}
	s := got[1]
	if s.ParentSpanID != parentID || s.TraceID != traceID || s.SpanID != childID ||
		s.Start != strconv.FormatInt(child.Start.UnixNano(), 10) || s.End != strconv.FormatInt(child.End.UnixNano(), 10) ||
		s.Status["code"] != 2 || len(s.Attributes) != 1 || s.Attributes[0].Key != "tokens_out" || s.Attributes[0].Value["intValue"] != "0" {
		t.Errorf("failed child span with zero output tokens: %+v", s)
	}
}

func TestOTLPRejectAndReadiness(t *testing.T) {
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if received.Add(1) == 1 {
			fmt.Fprint(w, "{}")
			return
		}
		fmt.Fprint(w, `{"partialSuccess":{"rejectedSpans":"1","errorMessage":"PRIVATE RECEIVER DETAIL"}}`)
	}))
	defer server.Close()
	e, err := Open(t.Context(), "otlp_http", server.URL)
	if err != nil {
		t.Fatal(err)
	}
	e.Record(testEvent(parentID, "", "operation"))
	if err := e.Close(); err == nil || !strings.Contains(err.Error(), "1 spans rejected") || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("unsafe or missing partial error: %v", err)
	}
	server.Close()
	if _, err := Open(t.Context(), "otlp_http", server.URL); err == nil {
		t.Fatal("unreachable receiver enabled")
	}
}

// Keep the export request blocked while flooding a bounded queue. Calling code
// returns immediately; Close discloses the loss after the receiver recovers.
func TestSlowReceiver(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if posts.Add(1) == 2 {
			close(entered)
			<-release
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()
	e, err := Open(t.Context(), "otlp_http", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	event := testEvent(parentID, "", "model.attempt")
	e.Record(event)
	select {
	case <-entered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("no export request")
	}
	for range queueSize + 1 {
		e.Record(event)
	}
	close(release)
	if err := e.Close(); err == nil || !strings.Contains(err.Error(), "1 events dropped") {
		t.Fatalf("missing queue loss: %v", err)
	}
}

func TestBoundedCloseAfterRequestCancellation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, "{}")
		case 2:
			close(entered)
			<-release
		default:
			<-release
		}
	}))
	defer srv.Close()
	defer close(release)
	enable, cancel := context.WithCancel(t.Context())
	e, err := Open(enable, "otlp_http", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	event := testEvent(parentID, "", "model.attempt")
	for range batchSize * 4 {
		e.Record(event)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("enable request cancellation leaked into exporter")
	}
	start := time.Now()
	err = e.Close()
	if err == nil || time.Since(start) > drainTimeout+time.Second {
		t.Fatalf("unbounded or unreported close at %s: %v", time.Since(start), err)
	}
	if repeated := e.Close(); repeated != err {
		t.Fatalf("Close changed results: %v / %v", err, repeated)
	}
}

func TestOTLPDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Store(true); fmt.Fprint(w, "{}") }))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	if _, err := Open(t.Context(), "otlp_http", redirect.URL); err == nil || followed.Load() {
		t.Fatal("redirected to a different trace receiver")
	}
}

func TestOTLPAcknowledgement(t *testing.T) {
	for _, test := range []struct {
		name, mime, body string
		accepted         bool
	}{
		{"standard", "application/json; charset=utf-8", `{}`, true},
		{"future", "application/json", `{"extension":{"format":"new"}}`, true},
		{"warning", "application/json", `{"partialSuccess":{"rejectedSpans":"0","errorMessage":"sensitive receiver warning"}}`, true},
		{"wrong media", "text/plain", `{}`, false},
		{"http error", "application/json", `{"error":{"message":"sensitive receiver error"}}`, false},
		{"status error", "application/json", `{"code":16,"message":"sensitive credentials"}`, false},
		{"false success", "application/json", `{"success":false}`, false},
		{"array", "application/json", `[]`, false},
		{"impossible count", "application/json", `{"partialSuccess":{"rejectedSpans":"3"}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", test.mime)
				fmt.Fprint(w, test.body)
			}))
			defer srv.Close()
			e, err := Open(t.Context(), "otlp_http", srv.URL)
			if (err == nil) != test.accepted {
				t.Fatalf("readiness err=%v want accepted=%t", err, test.accepted)
			}
			if err != nil {
				if strings.Contains(err.Error(), "sensitive") {
					t.Fatal("raw receiver details leaked")
				}
				return
			}
			e.Record(testEvent(parentID, "", "model.attempt"))
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An accepted child may start doing work after its caller has returned. Keep
// the edge that was captured at the handoff without reusing a finished scope.
func TestOTLPDetachedProcessParent(t *testing.T) {
	var mu sync.Mutex
	var spans []receivedSpan
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload receivedTraces
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		mu.Lock()
		for _, res := range payload.ResourceSpans {
			for _, scope := range res.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	}))
	defer collector.Close()
	open := func() (*Exporter, *profile.Profiler) {
		t.Helper()
		sink, err := Open(t.Context(), "otlp_http", collector.URL)
		if err != nil {
			t.Fatal(err)
		}
		p := profile.New(sink)
		p.SetEnabled(true)
		return sink, p
	}
	parent, p := open()
	var saved context.Context
	spawn := profile.NewRecordedFunction("agent.spawn", func(ctx context.Context, _ int) (profile.TraceParent, error) {
		saved = ctx
		return profile.TraceParentFrom(ctx), nil
	})
	token, err := spawn.Call(profile.WithProfiler(t.Context(), p), 0)
	if err != nil {
		t.Fatal(err)
	}
	if after := profile.TraceParentFrom(saved); after.TraceID != token.TraceID || after.SpanID != "" {
		t.Fatal("finished invocation forwarded", after)
	}
	if err := parent.Close(); err != nil {
		t.Fatal(err)
	}
	child, c := open()
	ctx := profile.WithTraceParent(profile.WithProfiler(t.Context(), c), token)
	task := profile.NewRecordedFunction("group.handle", func(context.Context, int) (int, error) { return 1, nil })
	if _, err := task.Call(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(spans) != 2 || spans[1].TraceID != spans[0].TraceID || spans[1].ParentSpanID != spans[0].SpanID || spans[1].SpanID == spans[0].SpanID || spans[1].Start < spans[0].End {
		t.Fatalf("invalid deferred remote spans %+v", spans)
	}
}

func TestStringAttributesOnExportedSpan(t *testing.T) {
	const label = "drafts/été & editor"
	sock, output, stop, done := capture(t)
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	var got []receivedSpan
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg receivedTraces
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		for _, r := range msg.ResourceSpans {
			for _, s := range r.ScopeSpans {
				got = append(got, s.Spans...)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	}))
	defer receiver.Close()
	for _, d := range []struct{ kind, endpoint string }{{"perfetto", sock}, {"otlp_http", receiver.URL}} {
		exporter, err := Open(t.Context(), d.kind, d.endpoint)
		if err != nil {
			t.Fatal(err)
		}
		e := testEvent(parentID, "", "render")
		e.Attributes = map[string]string{"label": label, "empty": "", "tokens_out": "not a count"}
		n := int64(0)
		e.TokensOut = &n
		exporter.Begin(e)
		exporter.Record(e)
		e.Attributes["label"] = "caller reused map"
		if err := exporter.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || len(got[0].Attributes) != 3 {
		t.Fatalf("OTLP metadata: %+v", got)
	}
	attrs := map[string]map[string]string{}
	for _, a := range got[0].Attributes {
		attrs[a.Key] = a.Value
	}
	if empty, present := attrs["empty"]["stringValue"]; !present || empty != "" || attrs["label"]["stringValue"] != label || attrs["tokens_out"]["intValue"] != "0" {
		t.Fatalf("OTLP types or values changed: %v", attrs)
	}
	data, err := os.ReadFile(output)
	if err != nil || !bytes.Contains(data, []byte(label)) || bytes.Contains(data, []byte("caller reused map")) || bytes.Contains(data, []byte("not a count")) {
		t.Fatal("Perfetto lost metadata or exported a stale value")
	}
	if tool := os.Getenv("PERFETTO_TRACE_PROCESSOR"); tool != "" {
		sql := `SELECT count(*) FROM slice WHERE name='render' AND extract_arg(arg_set_id,'debug.label')='drafts/été & editor' AND extract_arg(arg_set_id,'debug.tokens_out')=0`
		out, err := exec.CommandContext(t.Context(), tool, "query", output, sql).CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("| 1 |")) {
			t.Fatalf("selected slice: %s %v", out, err)
		}
	}
}

func TestLongEscapedAttributesSplitSocketBatch(t *testing.T) {
	// Each value fits comfortably; JSON's HTML escaping makes the batch exceed a frame.
	value := "é" + strings.Repeat("<", 4094)
	events := make([]wireEvent, batchSize)
	for i := range events {
		events[i] = wireEvent{Name: "format", Span: fmt.Sprintf("%016x", i+1), Trace: traceID, Start: 1, End: 2, Attributes: map[string]string{"label": value}}
	}
	reader, writer := net.Pipe()
	defer reader.Close()
	end := make(chan error, 1)
	go func() { defer writer.Close(); s := socket{conn: writer}; end <- s.writeEvents(events) }()
	seen, frames := 0, 0
	for seen < len(events) {
		f, err := readFrame(reader)
		frames++
		if err != nil || f.Sequence != uint64(frames) || len(f.Events) == 0 {
			t.Fatalf("frame %d: %v", frames, err)
		}
		for _, e := range f.Events {
			if seen >= len(events) || e.Span != events[seen].Span || e.Attributes["label"] != value {
				t.Fatal("span metadata lost or reordered")
			}
			seen++
		}
	}
	if err := <-end; err != nil || frames < 2 {
		t.Fatalf("split into %d frames: %v", frames, err)
	}
}
