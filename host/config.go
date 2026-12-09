package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/provider/together"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// Config is the agent configuration shared by embedded and CLI runtimes.
type Config struct {
	AllowedWorkerTools WorkerPatterns `json:"allowed_worker_tools,omitzero"`

	SpawnEnabled      bool                `json:"spawn_agent_tools_enabled,omitempty"`
	SpawnLifetime     string              `json:"spawn_lifetime,omitempty"`
	Sandbox           *LocalSandboxConfig `json:"sandbox,omitempty"`
	Name              string              `json:"name"`
	System            string              `json:"system"`
	Provider          string              `json:"provider,omitempty"`
	Model             string              `json:"model"`
	BaseURL           string              `json:"base_url,omitempty"`
	APIKeyEnv         string              `json:"api_key_env"`
	MCPServers        []MCPServer         `json:"mcp_servers"`
	ProfilerEnabled   bool                `json:"profiler_enabled"`
	TraceOutput       *TraceOutput        `json:"trace_output"`
	ProfilingTokenEnv string              `json:"profiling_token_env"`
	AllowedOrigins    []string            `json:"allowed_origins,omitempty"`
}

// MCPServer identifies a Streamable HTTP tool endpoint and its host credential reference.
type MCPServer struct {
	Name           string          `json:"name,omitempty"`
	URL            string          `json:"url"`
	OAuth          *MCPOAuthConfig `json:"oauth,omitempty"`
	BearerTokenEnv string          `json:"bearer_token_env"`
}

// MCPOAuthConfig selects interactive authorization for one MCP server.
// A pre-registered client pins its issuer. ClientSecretEnv names an optional
// environment variable; credentials and tokens stay in the host process.
type MCPOAuthConfig struct {
	Issuer          string   `json:"issuer,omitempty"`
	ClientID        string   `json:"client_id,omitempty"`
	ClientSecretEnv string   `json:"client_secret_env,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
}

func (s MCPServer) name(index int) string {
	if s.Name != "" {
		return s.Name
	}
	return fmt.Sprintf("server-%d", index+1)
}

// LoadConfig decodes one JSON object and validates the host configuration.
func LoadConfig(input io.Reader) (Config, error) {
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	var cfg Config
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("agent configuration: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return Config{}, fmt.Errorf("expected one JSON configuration")
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (cfg *Config) validate() error {
	if cfg.Name != "" && strings.TrimSpace(cfg.Name) == "" {
		return fmt.Errorf("configured name must contain a non-space character")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return fmt.Errorf("configuration requires model")
	}
	names := make(map[string]bool, len(cfg.MCPServers))
	for i, s := range cfg.MCPServers {
		name := s.name(i)
		if strings.TrimSpace(name) == "" || names[name] {
			return fmt.Errorf("invalid or duplicate mcp_servers[%d].name", i)
		}
		names[name] = true
		if !httpURL(s.URL) {
			return fmt.Errorf("mcp_servers[%d].url must be an absolute HTTP(S) URL without user info or fragment", i)
		}
		if s.OAuth != nil && s.BearerTokenEnv != "" {
			return fmt.Errorf("mcp_servers[%d]: choose oauth or bearer_token_env", i)
		}
	}
	if cfg.Sandbox != nil {
		sandbox := *cfg.Sandbox
		if err := sandbox.validate(); err != nil {
			return err
		}
		cfg.Sandbox = &sandbox
	}
	for i, origin := range cfg.AllowedOrigins {
		if u, err := url.Parse(origin); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || origin != u.Scheme+"://"+u.Host {
			return fmt.Errorf("allowed_origins[%d] must be an HTTP(S) origin without a path", i)
		}
	}
	if cfg.SpawnLifetime != "" && cfg.SpawnLifetime != "stop_with_root" && cfg.SpawnLifetime != "survive_root" {
		return fmt.Errorf("invalid spawn_lifetime")
	}
	return nil
}

func envValue(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("environment variable %s is empty or missing", name)
	}
	return v, nil
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func (c Config) model() (together.Model, error) {
	if c.BaseURL != "" && (!httpURL(c.BaseURL) || strings.Contains(c.BaseURL, "?")) {
		return together.Model{}, fmt.Errorf("base_url must be an absolute HTTP(S) API base without user info, query or fragment")
	}
	baseURL, err := together.ResolveBaseURL(c.Provider, c.BaseURL, c.APIKeyEnv)
	if err != nil {
		return together.Model{}, err
	}
	key, err := envValue(c.APIKeyEnv)
	return together.Model{Name: c.Model, BaseURL: baseURL, APIKey: key}, err
}

// Each callable keeps the exact operator-configured endpoint and authentication
// reference from which it was discovered. The model receives only its tool.
type boundTool struct {
	engine.Tool
	server MCPServer
	index  int
}

type boundTools []boundTool

func (tools boundTools) engineTools() []engine.Tool {
	out := make([]engine.Tool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool.Tool)
	}
	return out
}

type toolGrant struct {
	Server MCPServer
	Names  []string
}

func (c Config) tools(ctx context.Context, reserveSpawn bool, challenge func(int, http.Header)) (boundTools, func(), error) {
	grants := make([]toolGrant, 0, len(c.MCPServers))
	for _, s := range c.MCPServers {
		grants = append(grants, toolGrant{Server: s})
	}
	return discoverTools(ctx, grants, reserveSpawn, challenge)
}

// A nil Names list means full discovery at the trusted root. Worker bootstraps
// use nonempty lists scoped separately to each selected server.
func discoverTools(ctx context.Context, grants []toolGrant, reserveSpawn bool, challenge func(int, http.Header)) (boundTools, func(), error) {
	var sessions []func()
	closeAll := func() {
		for _, s := range sessions {
			s()
		}
	}
	var tools boundTools
	names := make(map[string]bool)
	for i, grant := range grants {
		server := grant.Server
		if !httpURL(server.URL) {
			return nil, closeAll, fmt.Errorf("mcp_servers[%d].url must be an absolute HTTP(S) URL without user info or fragment", i)
		}
		token, err := envValue(server.BearerTokenEnv)
		if err != nil {
			return nil, closeAll, err
		}
		if server.OAuth != nil {
			if challenge == nil {
				return nil, closeAll, errors.New("interactive credentials cannot be delegated")
			}
			challenge(i, nil)
			continue
		}
		httpClient := &http.Client{}
		if token != "" {
			origin, _ := url.Parse(server.URL)
			httpClient.Transport = bearerTransport{origin: origin, token: token}
		} else if challenge != nil {
			httpClient.Transport = challengeTransport{endpoint: server.URL, base: http.DefaultTransport, notify: func(h http.Header) { challenge(i, h) }}
		}
		if reserveSpawn {
			// Distinct endpoints on one origin may represent different roles.
			httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
		found, closeSession, err := openMCP(ctx, server.URL, httpClient)
		if err != nil {
			if errors.Is(err, errMCPAuthRequired) {
				continue
			}
			return nil, closeAll, fmt.Errorf("mcp_servers[%d]: %w", i, err)
		}
		sessions = append(sessions, closeSession)
		grantedNames := make(map[string]bool, len(grant.Names))
		for _, name := range grant.Names {
			grantedNames[name] = true
		}
		tools = slices.Grow(tools, min(len(grant.Names), len(found)))
		matched := 0
		for _, tool := range found {
			if reserveSpawn && tool.Name == "spawn_agent" {
				return nil, closeAll, fmt.Errorf("spawn_agent is reserved for the bundled agents MCP server")
			}
			if grant.Names != nil && !grantedNames[tool.Name] {
				if isSandboxFileTool(tool.Name) {
					return nil, closeAll, fmt.Errorf("mcp_servers[%d] now grants additional workspace permissions", i)
				}
				continue
			}
			if names[tool.Name] {
				return nil, closeAll, fmt.Errorf("duplicate MCP tool %q", tool.Name)
			}
			names[tool.Name] = true
			tools = append(tools, boundTool{Tool: tool, server: server, index: i})
			matched++
		}
		if grant.Names != nil && matched != len(grant.Names) {
			return nil, closeAll, fmt.Errorf("mcp_servers[%d] no longer provides every granted tool", i)
		}
	}
	return tools, closeAll, nil
}

func openMCP(ctx context.Context, endpoint string, httpClient *http.Client) ([]engine.Tool, func(), error) {
	session, err := client.NewStreamableHttpClient(endpoint, transport.WithHTTPBasicClient(httpClient))
	if err != nil {
		return nil, nil, err
	}
	if err := session.Start(ctx); err != nil {
		session.Close()
		return nil, nil, err
	}
	found, err := initializeTools(ctx, session)
	if err != nil {
		session.Close()
		return nil, nil, err
	}
	return found, func() { session.Close() }, nil
}

func initializeTools(ctx context.Context, s *client.Client) ([]engine.Tool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "agent-engine", Version: Version}
	if _, err := s.Initialize(ctx, req); err != nil {
		return nil, err
	}
	return mcptools.Discover(ctx, s)
}

// The SDK creates its session-close DELETE independently of its ordinary
// request headers. Authenticate both paths, including same-origin redirects.
type bearerTransport struct {
	origin *url.URL
	token  string
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme == b.origin.Scheme && r.URL.Host == b.origin.Host {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}
