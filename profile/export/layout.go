package export

import (
	"cmp"
	"fmt"
	"slices"
)

// A producer owns its lanes and open invocations on its socket reader goroutine.
// Bound the subtrees waiting to learn whether their parent outlives its caller.
// Under pressure, further branches use another reusable lane.
const maxPendingSpans = 1024

type executionLane struct {
	id   uint64
	busy bool
	end  int64
}

type pendingSpan struct {
	event     wireEvent
	parent    *pendingSpan
	lane      *executionLane
	child     *pendingSpan // the one open child eligible to share this invocation's lane
	completed []*pendingSpan
	through   int64 // end of the last admitted child on this stack
	markers   []wireEvent
	committed int64 // latest inline timestamp already written to this lane
}

type producer struct {
	file    *traceFile
	seq     uint32
	open    map[string]*pendingSpan
	lanes   []*executionLane
	pending int
}

func newProducer(file *traceFile, seq uint32) *producer {
	file.descriptor(seq, uint64(seq), 0, fmt.Sprintf("Producer %d", seq))
	return &producer{file: file, seq: seq, open: make(map[string]*pendingSpan), lanes: []*executionLane{{id: uint64(seq)}}}
}

func (p *producer) reserve(s *pendingSpan) *executionLane {
	for _, l := range p.lanes {
		if !l.busy && l.end <= s.event.Start {
			l.busy = true
			return l
		}
	}
	l := &executionLane{id: trackID(s.event.Trace, s.event.Span), busy: true}
	p.file.descriptor(p.seq, l.id, uint64(p.seq), "Additional stack")
	// Old intervals can arrive in reverse chronological order. Keep a bounded
	// pool for reuse. A lane outside the pool dies with its open branch.
	if len(p.lanes) < maxPendingSpans {
		p.lanes = append(p.lanes, l)
	}
	return l
}

func (p *producer) accept(e wireEvent) bool {
	key := e.Trace + e.Span
	s := p.open[key]
	if e.Dispatch != "" {
		if s == nil {
			return false
		}
		p.dispatch(s, e)
		return true
	}
	if s != nil && e.Begin {
		return false
	}
	if s == nil {
		parent := p.open[e.Trace+e.Parent]
		s = &pendingSpan{event: e, through: e.Start}
		if parent != nil && parent.child == nil && parent.through <= e.Start && p.pending < maxPendingSpans {
			parent.child = s
			s.parent = parent
			p.pending++
		} else {
			s.lane = p.reserve(s)
			p.file.start(p.seq, s.lane.id, e, e.Parent != "" && parent == nil)
		}
		p.open[key] = s
	}
	if e.Begin {
		return true
	}
	delete(p.open, key)
	s.event.End, s.event.In, s.event.Out, s.event.Failed = e.End, e.In, e.Out, e.Failed
	s.event.Enclosed = e.Enclosed

	// This child is still running as its caller returns. Keep its original
	// begin time, on a lane where it can finish independently.
	if child := s.child; child != nil {
		p.detach(child)
	}
	if parent := s.parent; parent != nil {
		parent.child = nil
		parent.through = e.End
		if parent.lane != nil && e.Enclosed && len(parent.completed) == 0 && len(parent.markers) == 0 {
			p.write(s, parent.lane)
			parent.committed = e.End
		} else {
			parent.completed = append(parent.completed, s)
		}
		return true
	}
	p.contents(s, s.lane)
	p.file.end(p.seq, s.lane.id, s.event)
	s.lane.busy, s.lane.end = false, e.End
	return true
}

func (p *producer) detach(s *pendingSpan) {
	s.parent.child = nil
	s.parent = nil
	p.pending--
	s.lane = p.reserve(s)
	p.file.start(p.seq, s.lane.id, s.event, false)
}

func (p *producer) dispatch(s *pendingSpan, e wireEvent) {
	if child := s.child; child != nil && child.event.Start <= e.Start {
		// The caller dispatched while this child was running. Putting both on
		// its stack would attach the flow to the child, including on disconnect.
		p.detach(child)
	}
	// If a backdated marker arrives inside already-written work its stack can
	// no longer be changed. Preserve its exact instant and logical sender.
	if s.lane != nil && e.Start < s.committed {
		marker := &pendingSpan{event: wireEvent{Trace: e.Trace, Span: e.Dispatch, Start: e.Start}}
		l := p.reserve(marker)
		p.marker(l, e)
		l.busy, l.end = false, e.Start
		return
	}
	if p.pending >= maxPendingSpans {
		if s.lane == nil {
			p.detach(s)
		}
		p.contents(s, s.lane)
	}
	if s.lane != nil && len(s.completed) == 0 && len(s.markers) == 0 {
		p.marker(s.lane, e)
		s.through = max(s.through, e.Start)
		return
	}
	s.markers = append(s.markers, e)
	p.pending++
}

func (p *producer) marker(l *executionLane, e wireEvent) {
	event := proto(nil).num(9, 3).num(11, l.id).str(23, "dispatch").fixed(47, flowID(e.Dispatch)).
		annotation("parent_span_id", proto(nil).str(6, e.Span))
	p.file.event(p.seq, e.Start, event)
}

func (p *producer) write(s *pendingSpan, l *executionLane) {
	p.pending--
	p.file.start(p.seq, l.id, s.event, false)
	p.contents(s, l)
	p.file.end(p.seq, l.id, s.event)
}

// Emit in stack order, including at equal timestamps. A dispatch belongs to
// its actual caller even when a concurrent child covers that instant.
func (p *producer) contents(s *pendingSpan, l *executionLane) {
	markers := s.markers
	p.pending -= len(markers)
	slices.SortStableFunc(markers, func(a, b wireEvent) int { return cmp.Compare(a.Start, b.Start) })
	for _, child := range s.completed {
		for len(markers) > 0 && markers[0].Start <= child.event.Start {
			p.marker(l, markers[0])
			markers = markers[1:]
		}
		overlapsMarker := len(markers) > 0 && markers[0].Start < child.event.End
		enclosed := child.event.Enclosed
		if s.event.End != 0 {
			enclosed = child.event.End <= s.event.End
		}
		if overlapsMarker || !enclosed {
			other := p.reserve(child)
			p.write(child, other)
			other.busy, other.end = false, child.event.End
		} else {
			p.write(child, l)
			s.committed = max(s.committed, child.event.End)
		}
	}
	for _, m := range markers {
		p.marker(l, m)
		s.through = max(s.through, m.Start)
	}
	s.markers = nil
	s.completed = nil
}

// On disconnect, emit the unresolved beginnings before reporting the
// pre-existing incomplete-capture diagnostic. Roots were already visible live.
func (p *producer) drainOpen() {
	for _, s := range p.open {
		if s.lane == nil {
			continue
		}
		p.contents(s, s.lane)
		for child := s.child; child != nil; child = child.child {
			p.file.start(p.seq, s.lane.id, child.event, false)
			p.contents(child, s.lane)
		}
	}
}
