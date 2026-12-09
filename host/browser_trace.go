package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/NeosphereInc/agentplane/internal/chatapi"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/profile/export"
)

const (
	browserCaptureHeader = "X-AgentPlane-Capture"
	browserCaptureLimit  = 8
	browserTraceBytes    = 8 << 20
	browserTraceTTL      = 10 * time.Minute
)

type browserTraceOutputKey struct{}

type traceBuffer struct {
	data  bytes.Buffer
	limit int
}

func (b *traceBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.data.Len() {
		return 0, errors.New("browser trace exceeded its size limit")
	}
	return b.data.Write(p)
}

// Each handle owns one producer, one Unix socket shared with that send's workers,
// and a bounded in-memory trace. Only its opaque handle can claim or fetch it.
type browserTrace struct {
	origin   string
	output   TraceOutput
	profiler *profile.Profiler
	buffer   traceBuffer
	err      error // Published by closing done.
	done     chan struct{}
	stop     context.CancelFunc // Finish recording, keeping bytes available.
	release  context.CancelFunc // Also retire the handle and release its storage.
	life     context.Context

	// Protected by the registry mutex.
	claimed, fetching bool
}

type browserTraces struct {
	operator *captureControl
	mu       sync.Mutex
	entries  map[string]*browserTrace
	ttl      time.Duration
	closed   bool
	workers  sync.WaitGroup
}

func newBrowserTraces(operator *captureControl) *browserTraces {
	return &browserTraces{operator: operator, ttl: browserTraceTTL, entries: make(map[string]*browserTrace)}
}

func (b *browserTraces) close() {
	b.mu.Lock()
	b.closed = true
	for _, t := range b.entries {
		t.release()
	}
	b.mu.Unlock()
	b.workers.Wait()
}

func (b *browserTraces) create(ctx context.Context, origin string) (string, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "", http.StatusServiceUnavailable, errors.New("trace service is closed")
	}
	if b.operator != nil && b.operator.profiler.Enabled() {
		return "", http.StatusConflict, errCaptureConflict
	}
	if len(b.entries) >= browserCaptureLimit {
		return "", http.StatusTooManyRequests, errors.New("too many pending browser traces")
	}
	// macOS limits the entire Unix socket address to 104 bytes. Only the socket
	// goes on disk. MkdirTemp creates its containing directory with mode 0700.
	dir, err := os.MkdirTemp("/tmp", "agentplane-")
	if err != nil {
		return "", http.StatusServiceUnavailable, errors.New("could not create the trace socket directory")
	}
	path := filepath.Join(dir, "trace.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		os.Remove(dir)
		return "", http.StatusServiceUnavailable, errors.New("could not open the trace socket")
	}
	t := &browserTrace{origin: origin, output: TraceOutput{Kind: "perfetto", Endpoint: path}, done: make(chan struct{}), buffer: traceBuffer{limit: browserTraceBytes}}
	// Stop the listener after the root producer has drained. Accepted worker
	// producers drain before their result reaches the root.
	listenCtx, stopListener := context.WithCancel(context.Background())
	listened := make(chan error, 1)
	go func() { listened <- export.ServePerfetto(listenCtx, listener, &t.buffer) }()
	producer, err := export.Open(ctx, t.output.Kind, t.output.Endpoint)
	if err != nil {
		stopListener()
		<-listened
		listener.Close()
		os.Remove(dir)
		return "", http.StatusServiceUnavailable, errors.New("could not connect the trace producer")
	}
	t.life, t.release = context.WithTimeout(context.Background(), b.ttl)
	record, stop := context.WithCancel(t.life)
	t.stop = stop
	t.profiler = profile.New(producer)
	t.profiler.SetEnabled(true)
	id := rand.Text()
	b.entries[id] = t
	b.workers.Go(func() {
		<-record.Done()
		t.profiler.SetEnabled(false)
		sendErr := producer.Close()
		stopListener()
		t.err = errors.Join(sendErr, <-listened)
		listener.Close()
		os.Remove(dir)
		close(t.done)
		<-t.life.Done()
		b.mu.Lock()
		delete(b.entries, id)
		b.mu.Unlock()
	})
	return id, 0, nil
}

func browserSameOrigin(r *http.Request) bool {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	origins := r.Header.Values("Origin")
	return chatapi.LoopbackHost(r.Host) && len(origins) == 1 && origins[0] == scheme+"://"+r.Host
}

func (b *browserTraces) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/ui/traces"
		path := r.URL.Path
		control := path == base || strings.HasPrefix(path, base+"/")
		chat := path == "/v1/chat/completions"
		handles := r.Header.Values(browserCaptureHeader)
		if !control && !(chat && len(handles) > 0) {
			// No external origin may preflight a request using the capture handle.
			if chat && r.Method == http.MethodOptions {
				for _, header := range strings.Split(strings.Join(r.Header.Values("Access-Control-Request-Headers"), ","), ",") {
					if strings.EqualFold(strings.TrimSpace(header), browserCaptureHeader) {
						http.Error(w, "Use the same-origin console.", http.StatusForbidden)
						return
					}
				}
			}
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !browserSameOrigin(r) {
			http.Error(w, "Use the same-origin console.", http.StatusForbidden)
			return
		}
		if control {
			if values := r.Header.Values("X-AgentPlane-UI"); len(values) != 1 || values[0] != "1" {
				http.Error(w, "Console header required.", http.StatusForbidden)
				return
			}
			b.control(w, r)
			return
		}
		if r.Method != http.MethodPost || len(handles) != 1 || handles[0] == "" {
			http.Error(w, "Invalid capture request.", http.StatusBadRequest)
			return
		}
		b.record(w, r, handles[0], next)
	})
}

func (b *browserTraces) lookup(r *http.Request, id string) *browserTrace {
	t := b.entries[id]
	if t == nil || t.life.Err() != nil || t.origin != r.Header.Get("Origin") {
		return nil
	}
	return t
}

func (b *browserTraces) record(w http.ResponseWriter, r *http.Request, id string, next http.Handler) {
	b.mu.Lock()
	t := b.lookup(r, id)
	if t == nil {
		b.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if t.claimed || !b.operator.admitBrowserSend() {
		b.mu.Unlock()
		http.Error(w, "Capture already claimed or operator profiling is active.", http.StatusConflict)
		return
	}
	t.claimed = true
	b.mu.Unlock()
	defer b.operator.endBrowserSend()
	defer t.stop()
	defer func() {
		if r.Context().Err() != nil {
			t.release()
		}
	}()
	traceID := profile.NewTraceID()
	ctx := context.WithValue(r.Context(), browserTraceOutputKey{}, t.output)
	ctx = profile.WithTraceID(profile.WithProfiler(ctx, t.profiler), traceID)
	w.Header().Set("X-Trace-ID", traceID)
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (b *browserTraces) control(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/ui/traces")
	if path == "" && r.Method == http.MethodPost {
		id, status, err := b.create(r.Context(), r.Header.Get("Origin"))
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(map[string]string{"id": id}); err != nil {
			b.mu.Lock()
			if t := b.entries[id]; t != nil {
				t.release()
			}
			b.mu.Unlock()
		}
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	b.mu.Lock()
	t := b.lookup(r, id)
	switch {
	case t == nil:
		b.mu.Unlock()
		http.NotFound(w, r)
	case r.Method == http.MethodDelete && action == "":
		t.release()
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && action == "finish":
		if !t.claimed || t.fetching {
			b.mu.Unlock()
			http.Error(w, "Capture is unused or already requested.", http.StatusConflict)
			return
		}
		t.fetching = true
		b.mu.Unlock()
		defer t.release()
		select {
		case <-r.Context().Done():
			return
		case <-t.life.Done():
			http.Error(w, "Capture expired.", http.StatusGone)
		case <-t.done:
			if t.err != nil {
				http.Error(w, "Capture was incomplete.", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(20 * time.Second))
			_, _ = w.Write(t.buffer.data.Bytes())
		}
	default:
		b.mu.Unlock()
		http.NotFound(w, r)
	}
}
