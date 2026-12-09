// Package export writes recorded operations to a local Perfetto capture or an
// OTLP/HTTP receiver. Open establishes readiness; Record never performs I/O.
package export

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/profile/internal/attributes"
)

const (
	queueSize    = 1024
	batchSize    = 64
	drainTimeout = 3 * time.Second
)

type item struct {
	event    profile.Event
	begin    bool
	dispatch string
}

type destination interface {
	send(context.Context, []item) error
	finish(context.Context, uint64) error
}

type Exporter struct {
	mu      sync.Mutex
	queue   chan item
	done    chan struct{}
	closed  bool
	dropped uint64
	err     error
	dest    destination
	cancel  context.CancelFunc
	begins  bool
}

// Open connects or probes before enabling profiling. The caller owns Close;
// cancellation of the enabling request does not cancel subsequent captures.
func Open(ctx context.Context, kind, endpoint string) (*Exporter, error) {
	// The operator owns this exporter past the enabling request. Retain context
	// values while giving Close its own cancellation and drain deadline.
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var dest destination
	var err error
	switch kind {
	case "perfetto":
		dest, err = openSocket(ctx, life, endpoint)
	case "otlp_http":
		dest, err = openOTLP(ctx, endpoint)
	default:
		cancel()
		return nil, errors.New("unknown trace output kind")
	}
	if err != nil {
		cancel()
		return nil, err
	}
	e := &Exporter{dest: dest, queue: make(chan item, queueSize), done: make(chan struct{}), cancel: cancel, begins: kind == "perfetto"}
	go e.run(life)
	return e, nil
}

// Dispatch records the sending side before the worker receives its parent.
func (e *Exporter) Dispatch(parent profile.TraceParent, at time.Time) string {
	if !e.begins {
		return ""
	}
	var id [8]byte
	rand.Read(id[:])
	id[0] |= 0x80 // Upper half is reserved for explicit handoffs.
	flow := hex.EncodeToString(id[:])
	event := profile.Event{TraceID: parent.TraceID, SpanID: parent.SpanID, Start: at}
	e.enqueue(item{event: event, dispatch: flow})
	return flow
}

func (e *Exporter) Begin(event profile.Event) {
	if e.begins {
		// Usage and outcome belong only to the completed event.
		event.TokensIn, event.TokensOut = nil, nil
		event.Failed = false
		e.enqueue(item{event: event, begin: true})
	}
}

func (e *Exporter) Record(event profile.Event) {
	if event.TokensIn != nil {
		n := *event.TokensIn
		event.TokensIn = &n
	}
	if event.TokensOut != nil {
		n := *event.TokensOut
		event.TokensOut = &n
	}
	e.enqueue(item{event: event})
}

func (e *Exporter) enqueue(i item) {
	if len(i.event.Attributes) != 0 {
		i.event.Attributes = attributes.Snapshot(i.event.Attributes)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	select {
	case e.queue <- i:
	default:
		e.dropped++
	}
}

func (e *Exporter) run(ctx context.Context) {
	defer close(e.done)
	var failed uint64
	var lastErr error
	delay := time.Millisecond
	if e.begins {
		// Bounded local batches amortize socket and listener writes across turns.
		delay = 8 * time.Millisecond
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	batch := make([]item, 0, batchSize)
	for first := range e.queue {
		timer.Reset(delay)
		batch = append(batch[:0], first)
	drain:
		for len(batch) < batchSize {
			select {
			case next, ok := <-e.queue:
				if !ok {
					break drain
				}
				batch = append(batch, next)
			case <-timer.C:
				break drain
			}
		}
		err := ctx.Err()
		if err == nil {
			err = e.dest.send(ctx, batch)
		}
		if err != nil {
			var partial *partialAck
			if errors.As(err, &partial) {
				failed += uint64(partial.rejected)
			} else {
				failed += uint64(len(batch))
			}
			lastErr = err
		}
	}
	e.mu.Lock()
	dropped := e.dropped
	e.mu.Unlock()
	err := e.dest.finish(ctx, dropped+failed)
	if dropped+failed > 0 || lastErr != nil {
		err = errors.Join(err, fmt.Errorf("trace incomplete: %d events dropped, %d unconfirmed or rejected", dropped, failed), lastErr)
	}
	e.err = err
}

// Close drains queued events for a bounded time and reports incomplete output.
func (e *Exporter) Close() error {
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.queue)
	}
	e.mu.Unlock()
	t := time.AfterFunc(drainTimeout, e.cancel)
	<-e.done
	t.Stop()
	e.cancel()
	return e.err
}
