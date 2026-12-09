package export

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func interval(id, parent int, name string, start, end int64) wireEvent {
	e := wireEvent{Trace: traceID, Span: fmt.Sprintf("%016x", id), Name: name, Start: start, End: end}
	if parent != 0 {
		e.Parent = fmt.Sprintf("%016x", parent)
	}
	return e
}

func begin(p *producer, e wireEvent) {
	e.Begin, e.End = true, 0
	p.accept(e)
}

// This fixture uses the same file writer as both the browser and the CLI.
// Use the independent Perfetto decoder to verify the native slice hierarchy.
func verifyLayout(t *testing.T, data *bytes.Buffer, file *traceFile, sql string) {
	t.Helper()
	if err := file.flush(); err != nil {
		t.Fatal(err)
	}
	tool := os.Getenv("PERFETTO_TRACE_PROCESSOR")
	if tool == "" {
		t.Skip("set PERFETTO_TRACE_PROCESSOR to verify native slices")
	}
	path := filepath.Join(t.TempDir(), "layout.pftrace")
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), tool, "query", path, sql).CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("| 1 |")) {
		t.Fatalf("unexpected Perfetto layout: %s (%v)", out, err)
	}
}

func TestPerfettoNativeStack(t *testing.T) {
	var data bytes.Buffer
	file := newTrace(&data)
	p := newProducer(file, 1)
	root := interval(1, 0, "root", 1, 30)
	a := interval(2, 1, "A", 2, 8)
	b := interval(3, 1, "B", 3, 6)
	grand := interval(4, 3, "grand", 3, 6)
	next := interval(5, 1, "next", 8, 10)
	parallel := interval(6, 0, "independent", 2, 8)
	outlives := interval(7, 1, "outlives", 20, 40)
	late := interval(8, 1, "late", 12, 16)
	begin(p, root)
	begin(p, a)
	begin(p, b)
	begin(p, grand)
	p.accept(grand)
	p.accept(b)
	p.accept(a)
	p.accept(next)
	p.accept(parallel)
	begin(p, outlives)
	p.accept(root)
	p.accept(outlives)
	p.accept(late)
	verifyLayout(t, &data, file, `
	with expected(name,ts,dur,parent,logical) as (values
	('root',1,29,null,null),('A',2,6,'root',1),('B',3,3,null,1),
	('grand',3,3,'B',3),('next',8,2,'root',1),('independent',2,6,null,null),
	('outlives',20,20,null,1),('late',12,4,null,1))
	select count(*)=8 and (select count(*) from slice)=8 as correct
	from expected e join slice s using(name) left join slice p on p.id=s.parent_id
	where s.ts=e.ts and s.dur=e.dur and p.name is e.parent
	and (e.logical is null or extract_arg(s.arg_set_id,'debug.parent_span_id')=printf('%016x',e.logical))
	and (select count(*) from flow f join slice src on src.id=f.slice_out join slice dst on dst.id=f.slice_in where src.track_id=dst.track_id)=0`)
}

func TestPerfettoDispatchOwnership(t *testing.T) {
	var data bytes.Buffer
	file := newTrace(&data)
	p, worker := newProducer(file, 1), newProducer(file, 2)
	parent, child := interval(1, 0, "parent", 1, 12), interval(2, 1, "child", 2, 11)
	begin(p, parent)
	begin(p, child)
	// The receiving record can arrive first even when causal timestamps tie.
	remote := interval(3, 1, "worker", 3, 8)
	remote.Flow = fmt.Sprintf("%016x", trackID(remote.Trace, remote.Span))
	worker.accept(remote)
	p.accept(wireEvent{Trace: traceID, Span: parent.Span, Start: 3, Dispatch: remote.Flow})
	other := interval(4, 1, "second", 7, 10)
	other.Flow = "0000000000000020"
	p.accept(wireEvent{Trace: traceID, Span: parent.Span, Start: 6, Dispatch: other.Flow})
	worker.accept(other)
	// Disconnect both still-running local scopes. The dispatch instants must
	// stay under the sender even with an unfinished concurrent local child.
	p.drainOpen()
	verifyLayout(t, &data, file, `select count(*)=2 and count(distinct f.slice_in)=2 and (select count(*) from flow)=2 and (select count(*) from flow where slice_in=slice_out)=0 as correct
	from flow f join slice src on src.id=f.slice_out join slice dst on dst.id=f.slice_in
	join slice parent on parent.id=src.parent_id
	where parent.name='parent' and src.name='dispatch' and dst.name in ('worker','second')
	and extract_arg(src.arg_set_id,'debug.parent_span_id')=extract_arg(parent.arg_set_id,'debug.span_id')
	and ((dst.name='worker' and src.ts=3 and dst.ts=3) or (dst.name='second' and src.ts=6 and dst.ts=7))`)
}

// An existing embedder can forward a pure TraceParentFrom snapshot to several
// workers without recording an explicit handoff at each launch.
func TestPerfettoLegacyFanout(t *testing.T) {
	var data bytes.Buffer
	file := newTrace(&data)
	p, worker := newProducer(file, 1), newProducer(file, 2)
	parent := interval(1, 0, "arbitrary function", 1, 2)
	p.accept(parent)
	worker.accept(interval(2, 1, "first", 3, 4))
	worker.accept(interval(3, 1, "second", 5, 6))
	verifyLayout(t, &data, file, `select count(*)=2 and count(distinct f.slice_in)=2 and (select count(*) from flow)=2 as correct
	from flow f join slice src on src.id=f.slice_out join slice dst on dst.id=f.slice_in
	where src.name='arbitrary function' and dst.name in ('first','second')`)
}

func TestPerfettoDelayedEndAndHandoff(t *testing.T) {
	var data bytes.Buffer
	file := newTrace(&data)
	p := newProducer(file, 1)
	parent, child := interval(1, 0, "parent", 1, 5), interval(2, 1, "child", 2, 8)
	begin(p, parent)
	begin(p, child)
	p.accept(child)
	p.accept(parent)
	// A complete-only or old sender has no containment certificate. The child
	// ended after its parent even though the listener saw its completion first.
	second := interval(3, 0, "second", 10, 20)
	inline := interval(4, 3, "inline", 11, 16)
	inline.Enclosed = true
	begin(p, second)
	p.accept(inline)
	p.accept(wireEvent{Trace: traceID, Span: second.Span, Start: 12, Dispatch: "0000000000000010"})
	p.accept(second)
	verifyLayout(t, &data, file, `select
	(select count(*) from slice where name in ('parent','child') and depth=0)=2 and
	(select dur from slice where name='parent')=4 and (select dur from slice where name='child')=6 and
	(select count(*) from slice where name='dispatch' and depth=0 and ts=12
	and extract_arg(arg_set_id,'debug.parent_span_id')='0000000000000003')=1 as correct`)
}

func TestPerfettoBoundsPendingWork(t *testing.T) {
	var data bytes.Buffer
	file := newTrace(&data)
	p := newProducer(file, 1)
	const calls = maxPendingSpans + 32
	root := interval(1, 0, "root", 1, 4*calls)
	begin(p, root)
	for i := 0; i < calls; i++ {
		at := int64(2*i + 3)
		e := interval(10+i, 1, "call", at, at+1)
		e.Enclosed = true
		p.accept(e)
	}
	if p.pending != 0 || len(p.lanes) != 1 {
		t.Fatalf("serial children left %d pending, %d lanes", p.pending, len(p.lanes))
	}
	p.accept(root)
	// A long, unresolved grandparent prevents committing its nested subtree.
	// At the bound, subsequent serial grandchildren can share one spare lane.
	root.End = root.End * 3
	root.Start = 4*calls + 1
	root.Span = "0000000000000002"
	outer := interval(3, 2, "outer", root.Start+1, root.End-1)
	begin(p, root)
	begin(p, outer)
	for i := 0; i < calls; i++ {
		at := outer.Start + int64(2*i+1)
		e := interval(10000+i, 3, "nested", at, at+1)
		e.Enclosed = true
		p.accept(e)
		if p.pending > maxPendingSpans {
			t.Fatalf("retained %d unresolved events", p.pending)
		}
	}
	p.accept(outer)
	p.accept(root)
	if len(p.lanes) != 2 || p.pending != 0 {
		t.Fatalf("nested calls left %d pending, %d lanes", p.pending, len(p.lanes))
	}
	verifyLayout(t, &data, file, fmt.Sprintf(`select count(*)=%d and count(distinct track_id)=2
	and count(*) filter(where name='call' and depth=1)=%d
	and count(*) filter(where name='nested' and extract_arg(arg_set_id,'debug.parent_span_id')='0000000000000003')=%d
	and count(*) filter(where dur<0)=0 as correct from slice`, 2*calls+3, calls, calls))
}

func TestPerfettoBoundsQueuedDispatches(t *testing.T) {
	var data bytes.Buffer
	file := newTrace(&data)
	p := newProducer(file, 1)
	const launches = 2 * maxPendingSpans
	parent := interval(1, 0, "root", 1, launches+5)
	sender := interval(2, 1, "sender", 2, launches+4)
	begin(p, parent)
	begin(p, sender)
	for i := 0; i < launches; i++ {
		p.accept(wireEvent{Trace: traceID, Span: sender.Span, Start: int64(i + 3), Dispatch: fmt.Sprintf("%016x", uint64(i+1)|1<<63)})
		if p.pending > maxPendingSpans {
			t.Fatalf("queued %d unresolved events", p.pending)
		}
	}
	p.accept(sender)
	p.accept(parent)
	if p.pending != 0 || len(p.lanes) != 2 {
		t.Fatalf("handoffs left %d pending, %d lanes", p.pending, len(p.lanes))
	}
	verifyLayout(t, &data, file, fmt.Sprintf(`select count(*)=%d as correct from slice marker
	join slice sender on sender.id=marker.parent_id where marker.name='dispatch' and sender.name='sender'`, launches))
}
