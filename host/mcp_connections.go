package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/host/internal/mcpoauth"
)

// Each connection is owned by one runtime. Runtime.mu protects status,
// the active attempt, the installed session, and tool ownership.
type mcpConnection struct {
	name       string
	server     MCPServer
	status     string
	challenge  http.Header
	attempt    *connectAttempt
	generation uint64
	names      map[string]bool
	close      func()
}

type connectAttempt struct {
	done chan struct{}
	err  error
}

const (
	needsAuth  = "needs_auth"
	connecting = "connecting"
	connected  = "connected"
)

var (
	errMCPAuthRequired = errors.New("MCP authorization required; select Connect for this server in the local console")
	errUnknownMCP      = errors.New("unknown MCP connection")
	errNoOpener        = errors.New("this host has no authorization URL opener")
)

// challengeTransport observes only the configured resource. It preserves the
// challenge for an explicit Connect and keeps response bodies out of errors.
type challengeTransport struct {
	endpoint string
	base     http.RoundTripper
	notify   func(http.Header)
}

func (t challengeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if r.URL.String() != t.endpoint {
		return resp, err
	}
	if errors.Is(err, mcpoauth.ErrReconnect) {
		t.notify(nil)
		return nil, errMCPAuthRequired
	}
	if err == nil && resp.StatusCode == http.StatusUnauthorized && mcpoauth.BearerChallenge(resp.Header) {
		h := http.Header{"Www-Authenticate": slices.Clone(resp.Header.Values("WWW-Authenticate"))}
		resp.Body.Close()
		t.notify(h)
		return nil, errMCPAuthRequired
	}
	return resp, err
}

func (rt *Runtime) authRequired(c *mcpConnection, generation uint64, h http.Header) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if c.generation == generation && c.attempt == nil {
		c.status = needsAuth
		c.challenge = h
	}
}

// ConnectMCP authorizes one configured MCP server and installs its tools for
// the next HTTP or embedded turn. The name defaults to server-1, server-2,
// etc. Concurrent calls for the same server share the first caller's attempt.
// Every group and runner on this root Runtime shares the grant. Use a separate
// Runtime for each independent user's credentials.
func (rt *Runtime) ConnectMCP(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rt.mu.Lock()
	if err := rt.life.Err(); err != nil {
		rt.mu.Unlock()
		return err
	}
	var c *mcpConnection
	for _, item := range rt.mcp {
		if item.name == name && item.status != "" {
			c = item
			break
		}
	}
	if c == nil {
		rt.mu.Unlock()
		return errUnknownMCP
	}
	if c.status == connected {
		rt.mu.Unlock()
		return nil
	}
	if rt.openURL == nil {
		rt.mu.Unlock()
		return errNoOpener
	}
	if a := c.attempt; a != nil {
		rt.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.done:
			return a.err
		}
	}
	a := &connectAttempt{done: make(chan struct{})}
	c.attempt = a
	c.status = connecting
	challenge := c.challenge
	generation := c.generation + 1
	rt.connecting.Add(1)
	rt.mu.Unlock()
	defer rt.connecting.Done()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(rt.life, cancel)
	defer stop()
	defer cancel()
	tools, closeSession, err := rt.authorize(ctx, c, generation, challenge)
	rt.mu.Lock()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = rt.life.Err()
	}
	if err == nil {
		err = rt.install(c, tools)
	}
	if err == nil {
		c.status = connected
		c.generation = generation
		// The superseded authorized session already requested fresh authorization.
		closeSession, c.close = c.close, closeSession
	} else {
		c.status = needsAuth
	}
	c.attempt = nil
	a.err = err
	close(a.done)
	rt.mu.Unlock()
	if closeSession != nil {
		closeSession()
	}
	return err
}

func (rt *Runtime) authorize(ctx context.Context, c *mcpConnection, generation uint64, challenge http.Header) ([]engine.Tool, func(), error) {
	var cfg mcpoauth.Config
	if o := c.server.OAuth; o != nil {
		secret, err := envValue(o.ClientSecretEnv)
		if err != nil {
			return nil, nil, err
		}
		cfg = mcpoauth.Config{Issuer: o.Issuer, ClientID: o.ClientID, ClientSecret: secret, Scopes: o.Scopes}
	}
	client, err := mcpoauth.Connect(ctx, c.server.URL, challenge, cfg, rt.openURL)
	if err != nil {
		return nil, nil, err
	}
	client.Transport = challengeTransport{endpoint: c.server.URL, base: client.Transport, notify: func(h http.Header) { rt.authRequired(c, generation, h) }}
	tools, closeSession, err := openMCP(ctx, c.server.URL, client)
	if err != nil {
		return nil, nil, errors.New("could not initialize and list tools on the authorized MCP server")
	}
	session := &authorizedSession{close: closeSession}
	for i := range tools {
		call := tools[i].CallContent // MCP discovery binds a content callback for every tool.
		tools[i].CallContent = func(ctx context.Context, args json.RawMessage) (engine.ToolResult, error) {
			session.mu.Lock()
			if session.retired {
				session.mu.Unlock()
				return engine.ToolResult{}, errors.New("MCP authorization changed; start a new turn")
			}
			session.active++
			session.mu.Unlock()
			defer session.release(false)
			return call(ctx, args)
		}
	}
	return tools, func() { session.release(true) }, nil
}

// A renewed grant can supersede a session while another turn is using it.
// The last active call closes a retired session. No idle sessions accumulate.
type authorizedSession struct {
	mu      sync.Mutex
	active  int
	retired bool
	close   func()
}

func (s *authorizedSession) release(retire bool) {
	s.mu.Lock()
	if retire {
		s.retired = true
	} else {
		s.active--
	}
	var closeSession func()
	if s.retired && s.active == 0 {
		closeSession, s.close = s.close, nil
	}
	s.mu.Unlock()
	if closeSession != nil {
		closeSession()
	}
}

// install runs with Runtime.mu held. The HTTP request and embedded turn each
// retain one complete snapshot. New workers receive only the remaining
// noninteractive endpoints. Previously issued worker plans have no OAuth tokens.
func (rt *Runtime) install(c *mcpConnection, found []engine.Tool) error {
	next := make([]engine.Tool, 0, len(rt.tools)+len(found))
	for _, tool := range rt.tools {
		if !c.names[tool.Name] {
			next = append(next, tool)
		}
	}
	next = append(next, found...)
	h, err := rt.buildChat(next)
	if err != nil {
		return err
	}
	if err := rt.agent.ToolSet.Replace(next); err != nil {
		return err
	}
	c.names = make(map[string]bool, len(found))
	for _, tool := range found {
		c.names[tool.Name] = true
	}
	rt.workerTools = slices.DeleteFunc(slices.Clone(rt.workerTools), func(t boundTool) bool { return rt.mcp[t.index] == c })
	rt.tools = next
	rt.chat = h
	return nil
}

type connectionStatus struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	CanConnect bool   `json:"can_connect"`
}

// MCP control requests are scoped to the same loopback console as trace
// controls. Same-origin GETs may omit Origin; every request needs the UI header.
func (rt *Runtime) mcpControls(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listing := r.URL.Path == "/api/mcp/servers"
		if !listing && r.URL.Path != "/api/mcp/connect" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		headers := r.Header.Values("X-AgentPlane-UI")
		if len(headers) != 1 || headers[0] != "1" || !(browserSameOrigin(r) || listing && r.Method == http.MethodGet && len(r.Header.Values("Origin")) == 0) {
			http.Error(w, "Use the same-origin local console.", http.StatusForbidden)
			return
		}
		if listing {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET")
				http.Error(w, "Use GET.", http.StatusMethodNotAllowed)
				return
			}
			states := []connectionStatus{}
			rt.mu.Lock()
			for _, c := range rt.mcp {
				if c.status != "" {
					states = append(states, connectionStatus{Name: c.name, Status: c.status, CanConnect: rt.openURL != nil})
				}
			}
			rt.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(states)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "Use POST.", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || body.Name == "" || decoder.Decode(new(json.RawMessage)) != io.EOF {
			http.Error(w, "A configured server name is required.", http.StatusBadRequest)
			return
		}
		if err := rt.ConnectMCP(r.Context(), body.Name); err != nil {
			code := http.StatusBadGateway
			msg := "Connection failed. Check the server’s OAuth client configuration and try again."
			switch {
			case errors.Is(err, errUnknownMCP):
				code = http.StatusNotFound
				msg = err.Error()
			case errors.Is(err, mcpoauth.ErrClientRegistrationRequired):
				code = http.StatusUnprocessableEntity
				msg = "This server requires a registered OAuth client. Configure oauth.client_id and oauth.issuer, then restart the host."
			case errors.Is(err, errNoOpener):
				code = http.StatusConflict
				msg = err.Error()
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": msg}})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
