package host

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/NeosphereInc/agentplane/internal/chatapi"
	"github.com/NeosphereInc/agentplane/profile"
	"github.com/NeosphereInc/agentplane/profile/export"
)

// TraceOutput selects a Perfetto Unix socket or OTLP HTTP collector.
type TraceOutput struct {
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
}

// Each capture owns its exporter until all admitted scopes finish, even when
// a new capture has already connected to a different listener at the same path.
type captureControl struct {
	output        TraceOutput
	token         string
	profiler      *profile.Profiler
	mu            sync.Mutex
	drains        sync.WaitGroup
	firstDrainErr error
	browserSends  int
	closed        bool
}

func (c Config) capture(ctx context.Context) (*captureControl, error) {
	if c.TraceOutput == nil {
		if c.ProfilerEnabled || c.ProfilingTokenEnv != "" {
			return nil, errors.New("profiling requires trace_output")
		}
		return nil, nil
	}
	output := *c.TraceOutput
	switch output.Kind {
	case "perfetto":
		if !filepath.IsAbs(output.Endpoint) {
			return nil, errors.New("Perfetto trace_output.endpoint must be an absolute Unix socket path")
		}
	case "otlp_http":
		if !httpURL(output.Endpoint) || strings.Contains(output.Endpoint, "?") {
			return nil, errors.New("OTLP trace_output.endpoint must be an absolute HTTP(S) URL without user info, query or fragment")
		}
	default:
		return nil, errors.New("trace_output.kind must be perfetto or otlp_http")
	}
	token, err := envValue(c.ProfilingTokenEnv)
	if err != nil {
		return nil, err
	}
	control := &captureControl{output: output, token: token}
	control.profiler = profile.New(nil)
	if err := control.set(ctx, c.ProfilerEnabled); err != nil {
		return nil, err
	}
	return control, nil
}

var errCaptureConflict = errors.New("browser and operator profiling cannot record the same send")

func (c *captureControl) admitBrowserSend() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.profiler.Enabled() {
		return false
	}
	c.browserSends++
	return true
}

func (c *captureControl) endBrowserSend() {
	if c != nil {
		c.mu.Lock()
		c.browserSends--
		c.mu.Unlock()
	}
}

func (c *captureControl) set(ctx context.Context, enabled bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("profiler is closed")
	}
	if c.profiler.Enabled() == enabled {
		return nil
	}
	if !enabled {
		c.profiler.SetEnabled(false)
		return nil
	}
	if c.browserSends > 0 {
		return errCaptureConflict
	}
	target, err := export.Open(ctx, c.output.Kind, c.output.Endpoint)
	if err != nil {
		return err
	}
	c.drains.Add(1)
	c.profiler.Start(target, func() {
		// Keep network draining off the last caller's return path.
		go func() {
			defer c.drains.Done()
			if err := target.Close(); err != nil {
				c.mu.Lock()
				if c.firstDrainErr == nil {
					c.firstDrainErr = err
				}
				c.mu.Unlock()
			}
		}()
	})
	return nil
}

func (c *captureControl) close() error {
	c.mu.Lock()
	c.closed = true
	c.profiler.SetEnabled(false)
	c.mu.Unlock()
	done := make(chan struct{})
	go func() { c.drains.Wait(); close(done) }()
	select {
	case <-done:
		return c.firstDrainErr
	case <-time.After(5 * time.Second):
		return errors.New("timed out draining profile captures")
	}
}

func (c *captureControl) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/profiling" {
			c.admin(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
			id := profile.NewTraceID()
			ctx := profile.WithTraceID(profile.WithProfiler(r.Context(), c.profiler), id)
			w.Header().Set("X-Trace-ID", id)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

func (c *captureControl) admin(w http.ResponseWriter, r *http.Request) {
	if c.token == "" {
		http.NotFound(w, r)
		return
	}
	if !chatapi.LoopbackHost(r.Host) {
		http.Error(w, "Use a loopback host.", http.StatusForbidden)
		return
	}
	if len(r.Header.Values("Origin")) != 0 || r.Header.Get("Sec-Fetch-Mode") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		http.Error(w, "Browser access is forbidden.", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		http.Error(w, "Use PUT.", http.StatusMethodNotAllowed)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+c.token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "Operator credential required.", http.StatusUnauthorized)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || body.Enabled == nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		http.Error(w, "Expected one boolean enabled field.", http.StatusBadRequest)
		return
	}
	if err := c.set(r.Context(), *body.Enabled); err != nil {
		if errors.Is(err, errCaptureConflict) {
			http.Error(w, "A browser send is recording.", http.StatusConflict)
			return
		}
		http.Error(w, "Trace output unavailable.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
