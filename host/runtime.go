// Package host assembles AgentPlane's configured model, tools and profiling
// for embedding in Go or serving the same backend over HTTP.
package host

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/internal/browserui"
	"github.com/NeosphereInc/agentplane/internal/chatapi"
	"github.com/NeosphereInc/agentplane/internal/compliance"
	"github.com/NeosphereInc/agentplane/spawn"
)

// Version identifies the distribution in MCP client metadata and CLI output.
var Version = "dev"

type options struct {
	executable string
	traceLoss  func()
	openURL    func(context.Context, string) error
}

// Option configures process integration outside the agent's JSON configuration.
type Option func(*options)

// WithWorkerExecutable selects the trusted absolute agent-engine executable
// for subprocesses, built from the same engine version as the host. Open
// requires it when spawning is enabled.
func WithWorkerExecutable(path string) Option { return func(o *options) { o.executable = path } }

// WithTraceLossHandler receives a worker's incomplete trace notification.
func WithTraceLossHandler(fn func()) Option { return func(o *options) { o.traceLoss = fn } }

// WithOpenURL supplies the host's interactive browser opener. It is invoked
// only by ConnectMCP or the local console's Connect button.
func WithOpenURL(open func(context.Context, string) error) Option {
	return func(o *options) { o.openURL = open }
}

// Runtime owns the configured backends and the runners registered through AddTo.
type Runtime struct {
	agent       engine.Config
	name        string
	handler     http.Handler
	cancel      context.CancelFunc
	release     []func() error
	life        context.Context
	mcp         []*mcpConnection
	openURL     func(context.Context, string) error
	connecting  sync.WaitGroup
	chat        http.Handler
	buildChat   func([]engine.Tool) (http.Handler, error)
	tools       []engine.Tool
	workerTools boundTools
	stopParent  func() bool

	mu        sync.Mutex
	runners   map[*engine.Runner]struct{}
	closeOnce sync.Once
	closeErr  error
}

// Open binds the configured tools and prepares both entry points without
// listening on a port. The caller owns the returned Runtime.
func Open(parent context.Context, cfg Config, opts ...Option) (_ *Runtime, err error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if _, err := compliance.Check(); err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	model, err := cfg.model()
	if err != nil {
		return nil, err
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	ctx, cancel := context.WithCancel(parent)
	rt := &Runtime{cancel: cancel, life: ctx, openURL: o.openURL}
	for i, server := range cfg.MCPServers {
		if server.OAuth != nil {
			oauth := *server.OAuth
			oauth.Scopes = slices.Clone(oauth.Scopes)
			server.OAuth = &oauth
		}
		rt.mcp = append(rt.mcp, &mcpConnection{name: server.name(i), server: server})
	}
	defer func() {
		if err != nil {
			rt.Close()
		}
	}()
	external, release, err := cfg.tools(ctx, cfg.SpawnEnabled, func(i int, h http.Header) { rt.authRequired(rt.mcp[i], 0, h) })
	rt.onClose(release)
	if err != nil {
		return nil, err
	}
	capture, err := cfg.capture(ctx)
	if err != nil {
		return nil, err
	}
	if capture != nil {
		rt.release = append(rt.release, capture.close)
	}
	for _, tool := range external {
		conn := rt.mcp[tool.index]
		if conn.names == nil {
			conn.names = make(map[string]bool)
		}
		conn.names[tool.Name] = true
	}
	tools := external.engineTools()
	if cfg.Sandbox != nil {
		tools, release, err = cfg.Sandbox.bind(ctx, tools)
		if err != nil {
			return nil, err
		}
		rt.onClose(release)
	}
	if cfg.SpawnEnabled {
		cfg.AllowedWorkerTools = slices.Clone(cfg.AllowedWorkerTools)
		for i, re := range cfg.AllowedWorkerTools {
			if re == nil {
				return nil, errors.New("nil worker tool pattern")
			}
			// Isolate the running grant policy from the caller's configuration.
			cfg.AllowedWorkerTools[i] = re.Copy()
			cfg.AllowedWorkerTools[i].Longest()
		}
		if o.executable == "" {
			return nil, errors.New("spawning requires host.WithWorkerExecutable with the absolute path of a trusted agent-engine executable")
		}
		if !filepath.IsAbs(o.executable) {
			return nil, errors.New("worker executable must be an absolute path")
		}
		exe, err := exec.LookPath(o.executable)
		if err != nil {
			return nil, fmt.Errorf("locate agent-engine worker executable: %w", err)
		}
		tree, err := spawn.NewRoot(ctx, cfg.SpawnLifetime, o.traceLoss)
		if err != nil {
			return nil, err
		}
		rt.onClose(tree.Close)
		rt.workerTools = external
		available := func() boundTools { rt.mu.Lock(); defer rt.mu.Unlock(); return rt.workerTools }
		delegate, release, err := spawnTools(ctx, tree, cfg, available, capture, exe)
		rt.onClose(release)
		if err != nil {
			return nil, err
		}
		tools = append(tools, delegate...)
		rt.agent = tree.AgentConfig()
	} else {
		rt.agent.AgentID = engine.NewAgentID()
	}
	rt.name = cfg.Name
	if rt.name == "" {
		rt.name = string(rt.agent.AgentID)
	}
	rt.agent.Name = cfg.Name
	rt.agent.System = cfg.System
	rt.agent.Model = model
	rt.agent.ToolSet = new(engine.ToolSet)
	if err := rt.agent.ToolSet.Replace(tools); err != nil {
		return nil, err
	}
	rt.tools = tools
	if capture != nil {
		rt.agent.Profiler = capture.profiler
	}
	rt.buildChat = func(tools []engine.Tool) (http.Handler, error) {
		return chatapi.New(rt.name, model, cfg.System, tools, cfg.AllowedOrigins)
	}
	rt.chat, err = rt.buildChat(tools)
	if err != nil {
		return nil, err
	}
	traces := newBrowserTraces(capture)
	rt.onClose(traces.close)
	h := traces.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt.mu.Lock()
		chat := rt.chat
		rt.mu.Unlock()
		if chat == nil {
			http.Error(w, "Runtime closed.", http.StatusServiceUnavailable)
			return
		}
		chat.ServeHTTP(w, r)
	}))
	if capture != nil {
		h = capture.wrap(h)
	}
	h = browserui.Wrap(rt.mcpControls(h))
	rt.handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !chatapi.LoopbackRequest(req) {
			http.Error(w, "Use a loopback address.", http.StatusForbidden)
			return
		}
		if ctx.Err() != nil {
			http.Error(w, "Runtime closed.", http.StatusServiceUnavailable)
			return
		}
		requestCtx, cancelRequest := context.WithCancel(req.Context())
		stop := context.AfterFunc(ctx, cancelRequest)
		defer stop()
		defer cancelRequest()
		h.ServeHTTP(w, req.WithContext(requestCtx))
	})
	rt.mu.Lock()
	rt.stopParent = context.AfterFunc(parent, func() { rt.Close() })
	rt.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return rt, nil
}

func (rt *Runtime) onClose(fn func()) {
	rt.release = append(rt.release, func() error { fn(); return nil })
}

// Name is the model alias advertised by Handler.
func (rt *Runtime) Name() string { return rt.name }

// Handler serves chat completions, the browser UI, and profiling endpoints.
func (rt *Runtime) Handler() http.Handler { return rt.handler }

// AddTo registers the configured agent directly with an in-process client.
// The registered runner uses the same model and tools as Handler.
func (rt *Runtime) AddTo(client *engine.LocalClient) (*engine.Runner, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	select {
	case <-rt.life.Done():
		return nil, context.Canceled
	default:
	}
	if client == nil {
		return nil, errors.New("a local client is required")
	}
	cfg := rt.agent
	cfg.OnClose = func(r *engine.Runner) {
		rt.mu.Lock()
		delete(rt.runners, r)
		rt.mu.Unlock()
	}
	runner, err := client.AddAgent(cfg)
	if err == nil {
		if rt.runners == nil {
			rt.runners = make(map[*engine.Runner]struct{})
		}
		rt.runners[runner] = struct{}{}
	}
	return runner, err
}

// Close cancels active work, unregisters attached runners, and releases the
// runtime's tools and trace outputs. Callers should finish outstanding calls first.
func (rt *Runtime) Close() error {
	rt.closeOnce.Do(func() {
		rt.cancel()
		rt.mu.Lock()
		if rt.stopParent != nil {
			rt.stopParent()
		}
		runners := rt.runners
		rt.runners = nil
		rt.mu.Unlock()
		for runner := range runners {
			runner.Close()
		}
		rt.connecting.Wait()
		for _, conn := range rt.mcp {
			if conn.close != nil {
				conn.close()
			}
		}
		rt.mu.Lock()
		rt.chat = nil
		rt.tools = nil
		rt.workerTools = nil
		if rt.agent.ToolSet != nil {
			rt.agent.ToolSet.Replace(nil)
		}
		for _, c := range rt.mcp {
			c.close = nil
			c.challenge = nil
		}
		rt.mu.Unlock()
		for i := len(rt.release) - 1; i >= 0; i-- {
			rt.closeErr = errors.Join(rt.closeErr, rt.release[i]())
		}
		rt.release = nil
	})
	return rt.closeErr
}
