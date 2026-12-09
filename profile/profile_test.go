package profile_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NeosphereInc/agentplane/profile"
)

type collector struct {
	mu     sync.Mutex
	begins []profile.Event
	ends   []profile.Event
}

func (s *collector) Begin(e profile.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begins = append(s.begins, e)
}

func (s *collector) Record(e profile.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ends = append(s.ends, e)
}

func TestToggleAndCaptureParenting(t *testing.T) {
	s := new(collector)
	p := profile.New(s)
	ctx := profile.WithTraceID(profile.WithProfiler(t.Context(), p), "000000000000000000000000000000ff")
	count := int64(0)
	wanted := errors.New("business error")
	child := profile.NewRecordedFunction("sandbox.read", func(ctx context.Context, n int) (int, error) {
		profile.SetUsage(ctx, &count, nil)
		return n, wanted
	})
	if n, err := child.Call(ctx, 3); n != 3 || err != wanted || len(s.ends) != 0 {
		t.Fatal(n, err, s.ends)
	}
	p.SetEnabled(true)
	root := profile.NewRecordedFunction("agent.task", func(ctx context.Context, n int) (int, error) {
		if !profile.Recording(ctx) {
			t.Fatal("missing root capture")
		}
		p.SetEnabled(true)
		if _, err := child.Call(ctx, 1); err != wanted {
			t.Fatal(err)
		}
		p.SetEnabled(false)
		count = 19
		child.Call(ctx, 2)
		if !profile.Recording(ctx) {
			t.Fatal("active root closed on disable")
		}
		p.SetEnabled(true)
		child.Call(ctx, 3)
		p.SetEnabled(false)
		return n + 1, nil
	})
	if got, err := root.Call(ctx, 3); got != 4 || err != nil {
		t.Fatal(got, err)
	}
	if len(s.begins) != 3 || len(s.ends) != 3 || p.Enabled() {
		t.Fatal(s.begins, s.ends)
	}
	first, next, top := s.ends[0], s.ends[1], s.ends[2]
	if first.ParentSpanID != top.SpanID || next.ParentSpanID != "" || top.ParentSpanID != "" ||
		first.SpanID == next.SpanID || !first.Failed || !next.Failed || top.Failed ||
		first.TokensIn == nil || *first.TokensIn != 0 || first.TokensOut != nil || top.TokensIn != nil {
		t.Fatal(s.ends)
	}
	for _, e := range s.ends {
		if e.TraceID != "000000000000000000000000000000ff" || e.Start.IsZero() || e.End.Before(e.Start) {
			t.Fatal(e)
		}
		found := false
		for _, b := range s.begins {
			if b.SpanID == e.SpanID && b.Start.Equal(e.Start) && b.End.IsZero() {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing begin for %+v", e)
		}
	}
}

func TestPanicsAndConcurrentInvocations(t *testing.T) {
	s := new(collector)
	p := profile.New(s)
	p.SetEnabled(true)
	ctx := profile.WithTraceID(profile.WithProfiler(t.Context(), p), "untrusted task name")
	panicValue := new(int)
	call := profile.NewRecordedFunction("operation", func(ctx context.Context, in int) (int, error) {
		if in < 0 {
			panic(panicValue)
		}
		return in, nil
	})
	func() {
		defer func() {
			if recover() != panicValue {
				t.Fatal("panic was changed")
			}
		}()
		call.Call(ctx, -1)
	}()
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { call.Call(ctx, 1) })
	}
	wg.Wait()
	if len(s.ends) != 33 || !s.ends[0].Failed || len(s.begins) != 33 {
		t.Fatal(s.ends)
	}
	traceID := regexp.MustCompile("^[0-9a-f]{32}$")
	spanID := regexp.MustCompile("^[0-9a-f]{16}$")
	seen := map[string]bool{}
	for _, e := range s.ends {
		if seen[e.SpanID] || !traceID.MatchString(e.TraceID) || e.TraceID != s.ends[0].TraceID || !spanID.MatchString(e.SpanID) {
			t.Fatal(e)
		}
		seen[e.SpanID] = true
	}
}

func TestConcurrentDisableStillRecordsAdmittedCall(t *testing.T) {
	s := new(collector)
	p := profile.New(s)
	p.SetEnabled(true)
	ctx := profile.WithProfiler(t.Context(), p)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	call := profile.NewRecordedFunction("model.attempt", func(ctx context.Context, in int) (int, error) {
		close(started)
		<-release
		n := int64(17)
		profile.SetUsage(ctx, nil, &n)
		return in, nil
	})
	go func() { defer close(done); call.Call(ctx, 0) }()
	<-started
	p.SetEnabled(false)
	close(release)
	<-done
	if len(s.ends) != 1 || s.ends[0].TokensOut == nil || *s.ends[0].TokensOut != 17 {
		t.Fatal(s.ends)
	}
}

//go:noinline
func increment(_ context.Context, n int) (int, error) { return n + 1, nil }

func BenchmarkCall(b *testing.B) {
	ctx := context.Background()
	call := profile.NewRecordedFunction("test.increment", increment)
	b.Run("direct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			increment(ctx, 1)
		}
	})
	b.Run("absent", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			call.Call(ctx, 1)
		}
	})
	b.Run("disabled", func(b *testing.B) {
		ctx := profile.WithProfiler(ctx, profile.New(new(collector)))
		b.ReportAllocs()
		for b.Loop() {
			call.Call(ctx, 1)
		}
	})
}

func TestFreshCaptureWaitsForOldRecord(t *testing.T) {
	one, two := new(collector), new(collector)
	p := profile.New(nil)
	ctx := profile.WithProfiler(t.Context(), p)
	oldDone, newDone := make(chan struct{}), make(chan struct{})
	p.Start(one, func() { close(oldDone) })
	started, release := make(chan struct{}), make(chan struct{})
	called := make(chan error, 1)
	child := profile.NewRecordedFunction("child", func(context.Context, int) (int, error) { return 0, nil })
	parent := profile.NewRecordedFunction("parent", func(ctx context.Context, _ int) (int, error) {
		close(started)
		<-release
		return child.Call(ctx, 0)
	})
	go func() { _, err := parent.Call(ctx, 0); called <- err }()
	<-started
	p.SetEnabled(false)
	p.SetEnabled(false)
	select {
	case <-oldDone:
		t.Fatal("released an in-flight sink")
	default:
	}
	p.Start(two, func() { close(newDone) })
	close(release)
	if err := <-called; err != nil {
		t.Fatal(err)
	}
	select {
	case <-oldDone:
	default:
		t.Fatal("old sink wasn't released")
	}
	if len(one.ends) != 1 || len(two.ends) != 1 || one.ends[0].Name != "parent" || two.ends[0].Name != "child" ||
		two.ends[0].ParentSpanID != "" || one.ends[0].TraceID != two.ends[0].TraceID {
		t.Fatal(one.ends, two.ends)
	}
	p.SetEnabled(false)
	select {
	case <-newDone:
	default:
		t.Fatal("idle sink wasn't released")
	}
}

func TestCaptureAdmissionDuringConcurrentReplacement(t *testing.T) {
	p := profile.New(nil)
	ctx := profile.WithProfiler(t.Context(), p)
	call := profile.NewRecordedFunction("sample", increment)
	type window struct {
		log     *collector
		drained chan struct{}
	}
	var windows []window
	var workers sync.WaitGroup
	begin := make(chan struct{})
	for range 8 {
		workers.Go(func() {
			<-begin
			for range 500 {
				call.Call(ctx, 1)
			}
		})
	}
	close(begin)
	for range 100 {
		w := window{new(collector), make(chan struct{})}
		windows = append(windows, w)
		p.Start(w.log, func() {
			w.log.mu.Lock()
			defer w.log.mu.Unlock()
			if len(w.log.begins) != len(w.log.ends) {
				t.Errorf("drained with %d begins/%d ends", len(w.log.begins), len(w.log.ends))
			}
			close(w.drained)
		})
		call.Call(ctx, 1)
	}
	p.SetEnabled(false)
	workers.Wait()
	for _, w := range windows {
		select {
		case <-w.drained:
		default:
			t.Fatal("undrained capture")
		}
		if len(w.log.ends) == 0 || len(w.log.ends) != len(w.log.begins) {
			t.Fatal(w.log)
		}
	}
}

func TestTrustedProcessParentAndWindowChanges(t *testing.T) {
	parentLog, childLog := new(collector), new(collector)
	parent, child := profile.New(parentLog), profile.New(childLog)
	parent.SetEnabled(true)
	child.SetEnabled(true)
	leaf := profile.NewRecordedFunction("agent.task", increment)
	var saved context.Context
	spawn := profile.NewRecordedFunction("agent.spawn", func(ctx context.Context, n int) (int, error) {
		saved = ctx
		link := profile.TraceParentFrom(ctx)
		if link.SpanID == "" || link.TraceID == "" {
			t.Fatal("missing active handoff")
		}
		dst := profile.WithTraceParent(profile.WithProfiler(t.Context(), child), link)
		leaf.Call(dst, n)
		child.SetEnabled(false)
		if child.Enabled() || profile.Recording(dst) {
			t.Fatal("handoff enabled or recorded work")
		}
		leaf.Call(dst, n)
		child.SetEnabled(true)
		leaf.Call(dst, n)
		parent.SetEnabled(false)
		if cold := profile.TraceParentFrom(ctx); cold.TraceID != link.TraceID || cold.SpanID != "" {
			t.Fatal("disabled source forwarded stale parent", cold)
		}
		parent.SetEnabled(true)
		if restarted := profile.TraceParentFrom(ctx); restarted.SpanID != "" {
			t.Fatal("new source window forwarded retired span", restarted)
		}
		return n, nil
	})
	spawn.Call(profile.WithProfiler(t.Context(), parent), 1)
	if len(parentLog.ends) != 1 || len(childLog.ends) != 2 {
		t.Fatal("wrong number of recorded calls")
	}
	root, a, b := parentLog.ends[0], childLog.ends[0], childLog.ends[1]
	if a.TraceID != root.TraceID || a.ParentSpanID != root.SpanID || b.TraceID != root.TraceID || b.ParentSpanID != "" {
		t.Fatal(root, a, b)
	}
	if profile.TraceParentFrom(saved).SpanID != "" {
		t.Fatal("finished span propagated")
	}
}

type dispatchCollector struct {
	collector
	marks int
}

func (s *dispatchCollector) Dispatch(profile.TraceParent, time.Time) string {
	s.marks++
	return "8000000000000001"
}

func TestDispatchUsesPreparedCapture(t *testing.T) {
	s := new(dispatchCollector)
	p := profile.New(s)
	p.SetEnabled(true)
	profile.NewRecordedFunction("launch", func(ctx context.Context, n int) (int, error) {
		link := profile.TraceParentFrom(ctx)
		if link.SpanID == "" || s.marks != 0 {
			t.Fatal("snapshot changed the trace", link, s.marks)
		}
		p.SetEnabled(false)
		if after := profile.TraceParentFrom(ctx); after.SpanID != "" {
			t.Fatal("new launch admitted after disable", after)
		}
		actual := link.Dispatch(ctx)
		if actual.SpanID != link.SpanID || actual.FlowID == "" || s.marks != 1 {
			t.Fatal("prepared handoff lost its captured sender", actual, s.marks)
		}
		return n, nil
	}).Call(profile.WithProfiler(t.Context(), p), 1)
}

func TestInvalidAndDisabledIncomingParent(t *testing.T) {
	trace := "00000000000000000000000000000001"
	id := "0000000000000001"
	for _, link := range []profile.TraceParent{
		{}, {TraceID: "secret", SpanID: id}, {TraceID: "00000000000000000000000000000000", SpanID: id}, {TraceID: trace, SpanID: "secret"}, {TraceID: trace, SpanID: "0000000000000000"},
	} {
		log := new(collector)
		p := profile.New(log)
		p.SetEnabled(true)
		ctx := profile.WithTraceParent(profile.WithProfiler(t.Context(), p), link)
		profile.NewRecordedFunction("work", increment).Call(ctx, 1)
		e := log.ends[0]
		if e.ParentSpanID != "" || e.TraceID == "" || e.TraceID == "secret" || e.TraceID == "00000000000000000000000000000000" || (link.TraceID == trace && e.TraceID != trace) {
			t.Fatal(link, e)
		}
	}
	log := new(collector)
	p := profile.New(log)
	ctx := profile.WithTraceParent(profile.WithProfiler(t.Context(), p), profile.TraceParent{TraceID: trace, SpanID: id})
	leaf := profile.NewRecordedFunction("work", increment)
	leaf.Call(ctx, 1)
	if len(log.ends) != 0 || p.Enabled() {
		t.Fatal("handoff enabled child tracing")
	}
	p.SetEnabled(true)
	leaf.Call(ctx, 1)
	if e := log.ends[0]; e.TraceID != trace || e.ParentSpanID != "" {
		t.Fatal("retroactive parent edge", e)
	}
	link := profile.TraceParent{TraceID: trace, SpanID: id, FlowID: "invalid"}
	leaf.Call(profile.WithTraceParent(profile.WithProfiler(t.Context(), p), link), 1)
	if e := log.ends[1]; e.TraceID != trace || e.ParentSpanID != id || e.ParentFlowID != "" {
		t.Fatal("malformed optional flow discarded a valid parent", e)
	}
}

func TestRecordedFunctionAttributes(t *testing.T) {
	s := new(collector)
	p := profile.New(s)
	ctx := profile.WithProfiler(t.Context(), p)
	values := map[string]string{"label": "é", "tokens_in": "shadow"}
	selected := 0
	base := profile.NewRecordedFunction("format", func(ctx context.Context, value string) (string, error) {
		values["label"] = "changed by body"
		return value, nil
	})
	call := base.WithAttributes(func(string) map[string]string { selected++; return values })
	if out, err := call.Call(ctx, "first"); err != nil || out != "first" || selected != 0 || len(s.begins) != 0 {
		t.Fatal("disabled operation selected attributes or changed its result")
	}
	p.SetEnabled(true)
	values["label"] = "é"
	call.Call(ctx, "recorded")
	delete(values, "label")
	base.Call(ctx, "unannotated")
	for _, events := range [][]profile.Event{s.begins, s.ends} {
		if len(events) != 2 || len(events[0].Attributes) != 1 || events[0].Attributes["label"] != "é" || events[1].Attributes != nil || selected != 1 {
			t.Fatalf("wrong metadata snapshot: %+v", events)
		}
	}
	for _, bad := range []map[string]string{{"label": strings.Repeat("x", 8192)}, {"": ""}, {"label": "bad\x00value"}, {"label": "\xff"}} {
		values = bad
		call.Call(ctx, "still recorded")
		if got := s.ends[len(s.ends)-1]; len(got.Attributes) != 0 || got.Failed {
			t.Fatal("invalid metadata changed an invocation")
		}
	}
}
