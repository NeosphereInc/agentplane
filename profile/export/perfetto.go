package export

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Only the Perfetto fields used by this writer are encoded here. Trace.packet
// streams independently; no whole-capture buffer or generated SDK is required.
// Schema: https://perfetto.dev/docs/reference/trace-packet-proto
type proto []byte

func (p proto) num(field int, v uint64) proto {
	p = binary.AppendUvarint(p, uint64(field<<3))
	return binary.AppendUvarint(p, v)
}
func (p proto) blob(field int, b []byte) proto {
	p = binary.AppendUvarint(p, uint64(field<<3|2))
	p = binary.AppendUvarint(p, uint64(len(b)))
	return append(p, b...)
}
func (p proto) str(field int, s string) proto { return p.blob(field, []byte(s)) }
func (p proto) fixed(field int, v uint64) proto {
	p = binary.AppendUvarint(p, uint64(field<<3|1))
	return binary.LittleEndian.AppendUint64(p, v)
}
func (p proto) annotation(key string, value proto) proto {
	return p.blob(4, append(proto(nil).str(10, key), value...))
}

type traceFile struct {
	mu        sync.Mutex
	w         *bufio.Writer
	err       error
	issues    uint64
	lastIssue string
	started   time.Time
}

const realtimeClock = 1
const traceFileClock = 11

func newTrace(w io.Writer) *traceFile {
	t := &traceFile{w: bufio.NewWriterSize(w, 64<<10), started: time.Now()}
	// One listener epoch sampled once. Producer clocks are synchronized at
	// connection setup and advance by Go monotonic elapsed time thereafter.
	clock := proto(nil).num(1, realtimeClock).num(2, uint64(t.started.UnixNano()))
	fileClock := proto(nil).num(1, traceFileClock).num(2, uint64(t.started.UnixNano()))
	snapshot := proto(nil).blob(1, clock).blob(1, fileClock).num(2, traceFileClock)
	t.packet(proto(nil).blob(6, snapshot))
	return t
}
func (t *traceFile) now() int64 { return t.started.UnixNano() + int64(time.Since(t.started)) }
func (t *traceFile) flush() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = t.w.Flush()
	}
	return t.err
}
func (t *traceFile) status() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err != nil {
		return t.err
	}
	if t.issues != 0 {
		return fmt.Errorf("trace incomplete (%d issues): %s", t.issues, t.lastIssue)
	}
	return nil
}
func (t *traceFile) packet(p proto) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		_, t.err = t.w.Write(proto(t.w.AvailableBuffer()).blob(1, p))
	}
}
func header(seq uint32) proto { return proto(nil).num(10, uint64(seq)) }
func (t *traceFile) descriptor(seq uint32, id, parent uint64, name string) {
	data := proto(nil).num(1, id).str(2, name).num(15, 2) // Keep overlapping same-name siblings separate.
	if parent != 0 {
		data = data.num(5, parent)
	}
	t.packet(header(seq).blob(60, data))
}
func (t *traceFile) event(seq uint32, at int64, data proto) {
	t.packet(header(seq).num(8, uint64(at)).num(58, traceFileClock).blob(11, data))
}
func trackID(trace, span string) uint64 {
	h := sha256.Sum256([]byte(trace + span))
	// Keep invocation tracks disjoint from the small integer producer tracks.
	return binary.LittleEndian.Uint64(h[:8]) | 1<<63
}

// Historical worker flows used high-bit IDs derived from the worker span.
// Keep the sender-based fallback disjoint from explicit and replayed handoffs.
func legacyFlowID(trace, span string) uint64 { return trackID(trace, span) &^ (uint64(1) << 63) }

func (t *traceFile) issue(message string) {
	t.mu.Lock()
	t.issues++
	t.lastIssue = message
	first := t.issues == 1
	t.mu.Unlock()
	const diagnostics = uint64(1) << 62
	if first {
		t.descriptor(0, diagnostics, 0, "Capture diagnostics")
	}
	t.event(0, t.now(), proto(nil).num(9, 3).num(11, diagnostics).str(23, "capture.incomplete").annotation("reason", proto(nil).str(6, message)))
}

func validID(s string, size int) bool {
	if len(s) != size || strings.Trim(s, "0") == "" {
		return false
	}
	for _, v := range s {
		if !(v >= '0' && v <= '9' || v >= 'a' && v <= 'f') {
			return false
		}
	}
	return true
}
func validEvent(e wireEvent) bool {
	if e.Dispatch != "" {
		return validID(e.Trace, 32) && validID(e.Span, 16) && validID(e.Dispatch, 16) && e.Start > 0
	}
	return (e.Flow == "" || validID(e.Flow, 16)) && validID(e.Trace, 32) && validID(e.Span, 16) && (e.Parent == "" || validID(e.Parent, 16)) &&
		e.Name != "" && len(e.Name) <= 256 && e.Start > 0 && (e.Begin || e.End >= e.Start) &&
		(e.In == nil || *e.In >= 0) && (e.Out == nil || *e.Out >= 0)
}
func flowID(id string) uint64 {
	n, _ := strconv.ParseUint(id, 16, 64)
	return n
}

func (t *traceFile) start(seq uint32, lane uint64, e wireEvent, remote bool) {
	begin := proto(nil).num(9, 1).num(11, lane).str(23, e.Name).
		annotation("trace_id", proto(nil).str(6, e.Trace)).
		annotation("span_id", proto(nil).str(6, e.Span))
	for k, v := range e.Attributes {
		begin = begin.annotation(k, proto(nil).str(6, v))
	}
	if e.Parent != "" {
		begin = begin.annotation("parent_span_id", proto(nil).str(6, e.Parent))
	}
	if e.Flow != "" {
		begin = begin.fixed(48, flowID(e.Flow))
	} else if remote {
		// Legacy FLOW_IN leaves the sender available for another worker
		// launched with the same snapshot. A terminating flow consumes it.
		incoming := proto(nil).num(8, legacyFlowID(e.Trace, e.Parent)).num(13, 1)
		begin = begin.blob(6, incoming)
	}
	// Older producers carried only the parent span ID. A legacy worker can
	// still link to its spawn's entry. An unmatched flow creates no UI arrow.
	begin = begin.fixed(47, legacyFlowID(e.Trace, e.Span))
	t.event(seq, e.Start, begin)
}
func (t *traceFile) end(seq uint32, lane uint64, e wireEvent) {
	event := proto(nil).num(9, 2).num(11, lane)
	// A worker begin may sort just before its sending marker when their clock
	// values tie. Both endpoints select this same slice. A consumed flow ID
	// has no effect the second time.
	if e.Flow != "" {
		event = event.fixed(48, flowID(e.Flow))
	}
	if e.In != nil {
		event = event.annotation("tokens_in", proto(nil).num(4, uint64(*e.In)))
	}
	if e.Out != nil {
		event = event.annotation("tokens_out", proto(nil).num(4, uint64(*e.Out)))
	}
	if e.Failed {
		event = event.annotation("failed", proto(nil).num(2, 1))
	}
	t.event(seq, e.End, event)
}
