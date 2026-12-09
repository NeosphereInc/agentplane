// Package profile records named operations without retaining their arguments or results.
package profile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NeosphereInc/agentplane/profile/internal/attributes"
)

// Event describes one invocation. A nil count means the provider omitted it.
type Event struct {
	TraceID      string
	SpanID       string
	ParentSpanID string
	ParentFlowID string // Optional Perfetto handoff from a remote producer.
	Enclosed     bool   // The local parent covered this completed interval.
	Name         string
	Start        time.Time
	End          time.Time
	TokensIn     *int64
	TokensOut    *int64
	Attributes   map[string]string // Optional string metadata. Sinks must treat this snapshot as read-only.
	Failed       bool
}

// Sink receives completed invocations and must support concurrent calls.
// An optional Begin(Event) receives starts before their bodies run.
type Sink interface{ Record(Event) }

// A fresh capture on each enable prevents linking a child into a stopped capture.
type capture struct {
	sink Sink
	// One reference belongs to the active profiler, plus one per admitted call.
	refs      atomic.Int64
	onDrained func()
}

func newCapture(s Sink, onDrained func()) *capture {
	c := &capture{sink: s, onDrained: onDrained}
	c.refs.Store(1)
	return c
}

// Never reopen a drained capture when admission races a disable.
func (c *capture) retain() bool {
	for refs := c.refs.Load(); refs > 0; refs = c.refs.Load() {
		if c.refs.CompareAndSwap(refs, refs+1) {
			return true
		}
	}
	return false
}

func (c *capture) release() {
	if c != nil && c.refs.Add(-1) == 0 && c.onDrained != nil {
		c.onDrained()
	}
}

type Profiler struct {
	sink   Sink
	active atomic.Pointer[capture]
}

// New returns a profiler with capture initially off.
func New(s Sink) *Profiler { return &Profiler{sink: s} }

func (p *Profiler) SetEnabled(enabled bool) {
	if p == nil {
		return
	}
	if !enabled {
		p.active.Swap(nil).release()
		return
	}
	if p.sink != nil && p.active.Load() == nil {
		p.active.CompareAndSwap(nil, newCapture(p.sink, nil))
	}
}

// Start opens a fresh capture with its own sink, retiring any previous capture.
// On retirement, onDrained runs once after the last admitted call finishes
// recording. Queue slow cleanup in the callback so callers can return promptly.
// The sink must be non-nil.
func (p *Profiler) Start(s Sink, onDrained func()) {
	if s == nil {
		panic("profile: missing capture sink")
	}
	p.active.Swap(newCapture(s, onDrained)).release()
}

func (p *Profiler) Enabled() bool { return p != nil && p.active.Load() != nil }

type profilerKey struct{}
type traceKey struct{}
type invocationKey struct{}

func WithProfiler(ctx context.Context, p *Profiler) context.Context {
	if FromContext(ctx) == p {
		return ctx
	}
	if current(ctx) != nil {
		ctx = context.WithValue(ctx, invocationKey{}, (*invocation)(nil))
	}
	return context.WithValue(ctx, profilerKey{}, p)
}

func FromContext(ctx context.Context) *Profiler {
	p, _ := ctx.Value(profilerKey{}).(*Profiler)
	return p
}

func newID(size int) string {
	var data [16]byte
	for {
		rand.Read(data[:size])
		if data != [16]byte{} {
			return hex.EncodeToString(data[:size])
		}
	}
}

func NewTraceID() string { return newID(16) }

// WithTraceID associates a task with its 32-character lowercase hex trace ID.
// Replace malformed IDs with a fresh ID to keep arbitrary caller data out of traces.
func WithTraceID(ctx context.Context, id string) context.Context {
	if !validID(id, 32) {
		id = NewTraceID()
	}
	return context.WithValue(ctx, traceKey{}, id)
}

func validID(id string, size int) bool {
	valid, nonzero := len(id) == size, false
	for i := 0; valid && i < len(id); i++ {
		c := id[i]
		valid = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		nonzero = nonzero || c != '0'
	}
	return valid && nonzero
}

// TraceParent is the correlation metadata carried by trusted spawn IPC.
// SpanID is empty when there was no eligible recorded invocation.
type TraceParent struct {
	TraceID string `json:"trace_id,omitempty"`
	SpanID  string `json:"span_id,omitempty"`
	FlowID  string `json:"flow_id,omitempty"`
}

// TraceParentFrom snapshots the task ID and any live invoking span.
func TraceParentFrom(ctx context.Context) TraceParent {
	trace, _ := ctx.Value(traceKey{}).(string)
	link := TraceParent{TraceID: trace}
	i, p := current(ctx), FromContext(ctx)
	if i != nil && p != nil && p.active.Load() == i.capture && trace == i.event.TraceID {
		i.mu.Lock()
		if i.event.End.IsZero() {
			link.SpanID = i.event.SpanID
		}
		i.mu.Unlock()
	}
	return link
}

// Dispatch marks the instant this invocation hands work to a worker. The
// launch configuration and its correlation share the same admission snapshot.
func (link TraceParent) Dispatch(ctx context.Context) TraceParent {
	i := current(ctx)
	if i == nil || link.SpanID == "" || link.SpanID != i.event.SpanID || link.TraceID != i.event.TraceID {
		return link
	}
	sink, ok := i.capture.sink.(interface {
		Dispatch(TraceParent, time.Time) string
	})
	if !ok {
		return link
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.event.End.IsZero() {
		link.FlowID = sink.Dispatch(link, time.Now())
	}
	return link
}

type remoteParentKey struct{}
type remoteParent struct {
	capture *capture
	TraceParent
}

// WithTraceParent binds trusted IPC metadata to the receiving process context.
// Attach the receiving agent's profiler first. Only its current capture can
// inherit the parent edge. Correlation alone never enables profiling.
func WithTraceParent(ctx context.Context, link TraceParent) context.Context {
	ctx = WithTraceID(ctx, link.TraceID)
	var parent remoteParent
	if p := FromContext(ctx); p != nil && validID(link.TraceID, 32) && validID(link.SpanID, 16) {
		if !validID(link.FlowID, 16) {
			link.FlowID = ""
		}
		parent = remoteParent{p.active.Load(), link}
	}
	return context.WithValue(ctx, remoteParentKey{}, parent)
}

type invocation struct {
	capture *capture
	event   Event
	mu      sync.Mutex // Protects reported usage through the final snapshot.
}

func current(ctx context.Context) *invocation {
	i, _ := ctx.Value(invocationKey{}).(*invocation)
	return i
}

// Recording is true inside a call admitted to capture, even after a live disable.
func Recording(ctx context.Context) bool { return current(ctx) != nil }

// SetUsage sets any reported, nonnegative counts on the current invocation.
func SetUsage(ctx context.Context, in, out *int64) {
	i := current(ctx)
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if in != nil && *in >= 0 {
		n := *in
		i.event.TokensIn = &n
	}
	if out != nil && *out >= 0 {
		n := *out
		i.event.TokensOut = &n
	}
}

type RecordedFunction[I, O any] struct {
	name       string
	body       func(context.Context, I) (O, error)
	attributes func(I) map[string]string
}

// NewRecordedFunction binds a static operation name and its typed body.
// To record an argument, bind f := NewRecordedFunction(name, body).WithAttributes(selector)
// and invoke f.Call(ctx, input). The selector takes the typed input and returns
// a map[string]string containing only the metadata you want in the trace.
func NewRecordedFunction[I, O any](name string, body func(context.Context, I) (O, error)) RecordedFunction[I, O] {
	return RecordedFunction[I, O]{name: name, body: body}
}

// WithAttributes returns a binding that selects string metadata when a call
// enters capture. The selector's map is copied before the body runs. At most
// 16 entries and 8 KiB of UTF-8 keys and values are accepted. Empty keys,
// invalid UTF-8, NULs or oversized sets omit metadata; built-in keys are ignored.
func (f RecordedFunction[I, O]) WithAttributes(selectAttributes func(I) map[string]string) RecordedFunction[I, O] {
	f.attributes = selectAttributes
	return f
}

func (f RecordedFunction[I, O]) Call(ctx context.Context, in I) (O, error) {
	p := FromContext(ctx)
	if p != nil {
		for c := p.active.Load(); c != nil; c = p.active.Load() {
			if c.retain() {
				return f.record(ctx, in, c)
			}
		}
	}
	// A parent admitted before disable may still be running. A disabled child
	// must not attribute its own provider usage to that parent.
	if current(ctx) != nil {
		ctx = context.WithValue(ctx, invocationKey{}, (*invocation)(nil))
	}
	return f.body(ctx, in)
}

func (f RecordedFunction[I, O]) record(ctx context.Context, in I, c *capture) (out O, err error) {
	defer c.release()
	trace, _ := ctx.Value(traceKey{}).(string)
	boundTrace := trace != ""
	parentID, flowID := "", ""
	parent := current(ctx)
	if parent != nil {
		if trace == "" {
			trace = parent.event.TraceID
		}
		if c == parent.capture && trace == parent.event.TraceID {
			parentID = parent.event.SpanID
		}
	} else if remote, ok := ctx.Value(remoteParentKey{}).(remoteParent); ok && remote.capture == c && remote.TraceID == trace {
		parentID = remote.SpanID
		flowID = remote.FlowID
	}
	if !boundTrace {
		if trace == "" {
			trace = NewTraceID()
		}
		ctx = context.WithValue(ctx, traceKey{}, trace)
	}
	e := Event{TraceID: trace, SpanID: newID(8), ParentSpanID: parentID, ParentFlowID: flowID, Name: f.name, Start: time.Now()}
	if f.attributes != nil {
		e.Attributes = attributes.Snapshot(f.attributes(in))
	}
	i := &invocation{capture: c, event: e}
	if sink, ok := c.sink.(interface{ Begin(Event) }); ok {
		sink.Begin(e)
	}
	returned := false
	defer func() {
		i.mu.Lock()
		i.event.End = time.Now()
		final := i.event
		i.mu.Unlock()
		if parent != nil && parentID != "" {
			// The listener may receive the parent's completion late. Certify
			// containment using the parent's actual end, under its clock lock.
			parent.mu.Lock()
			final.Enclosed = parent.event.End.IsZero() || !parent.event.End.Before(final.End)
			parent.mu.Unlock()
		}
		final.Failed = !returned || err != nil
		c.sink.Record(final)
	}()
	out, err = f.body(context.WithValue(ctx, invocationKey{}, i), in)
	returned = true
	return
}
