package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func jsonResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// Gmail allows anonymous listing and requires consent at tools/call. This
// fixture additionally grants one new tool after consent to expose stale views.
func TestConnectGmailChangesOpenRuntime(t *testing.T) {
	const labels = "https://www.googleapis.com/auth/gmail.labels.readonly"
	mux := http.NewServeMux()
	external := httptest.NewServer(mux)
	defer external.Close()
	urlMCP := external.URL + "/mcp/v1self"
	public := server.NewMCPServer("gmail", "1")
	private := server.NewMCPServer("gmail", "1")
	var calls, opens, requests atomic.Int32
	for _, rpc := range []*server.MCPServer{public, private} {
		rpc.AddTool(mcp.NewTool("list_labels"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			return mcp.NewToolResultText("fixture labels"), nil
		})
	}
	private.AddTool(mcp.NewTool("get_label"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("one"), nil
	})
	anonymous := server.NewStreamableHTTPServer(public)
	authorized := server.NewStreamableHTTPServer(private)
	mux.HandleFunc("/mcp/v1self", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") == "Bearer fixture" {
			authorized.ServeHTTP(w, r)
			return
		}
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			var req struct{ Method string }
			json.Unmarshal(b, &req)
			if req.Method == "tools/call" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer scope=%q", labels))
				http.Error(w, "MUST NOT LEAK", http.StatusUnauthorized)
				return
			}
			r.Body = io.NopCloser(strings.NewReader(string(b)))
		}
		anonymous.ServeHTTP(w, r)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp/v1self", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, map[string]any{"resource": urlMCP, "authorization_servers": []string{external.URL}, "scopes_supported": []string{labels}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, map[string]any{"issuer": external.URL, "authorization_endpoint": external.URL + "/auth", "token_endpoint": external.URL + "/token", "registration_endpoint": external.URL + "/register", "code_challenge_methods_supported": []string{"S256"}})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, map[string]string{"client_id": "fixture", "token_endpoint_auth_method": "none"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, map[string]string{"access_token": "fixture", "token_type": "Bearer"})
	})
	var callDefs atomic.Int32
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct{ Role string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if !slices.ContainsFunc(body.Tools, func(t struct{ Function struct{ Name string } }) bool { return t.Function.Name == "get_label" }) {
			t.Error("newly installed Gmail definition missing")
		}
		if body.Messages[len(body.Messages)-1].Role == "tool" {
			jsonResponse(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": "stop"}}})
			return
		}
		callDefs.Add(1)
		jsonResponse(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "test", "type": "function", "function": map[string]string{"name": "list_labels", "arguments": "{}"}}}}, "finish_reason": "tool_calls"}}})
	})
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			serverCfg := MCPServer{Name: "gmail", URL: urlMCP}
			if explicit {
				serverCfg.OAuth = &MCPOAuthConfig{ClientID: "configured", Issuer: external.URL, Scopes: []string{labels}}
			}
			entered := make(chan struct{})
			proceed := make(chan struct{})
			before, beforeCalls, beforeHTTP, beforeDefs := opens.Load(), calls.Load(), requests.Load(), callDefs.Load()
			cfg := Config{Name: "agent", Model: "fixture", BaseURL: external.URL, MCPServers: []MCPServer{serverCfg}, SpawnEnabled: true}
			rt, err := Open(t.Context(), cfg, WithWorkerExecutable(os.Args[0]), WithOpenURL(func(ctx context.Context, raw string) error {
				opens.Add(1)
				u, err := url.Parse(raw)
				if err != nil {
					return err
				}
				if q := u.Query(); q.Get("scope") != labels || (explicit && q.Get("client_id") != "configured") {
					return errors.New("wrong authorization request")
				}
				close(entered)
				select {
				case <-proceed:
				case <-ctx.Done():
					return ctx.Err()
				}
				redirect := u.Query().Get("redirect_uri") + "?" + url.Values{"state": {u.Query().Get("state")}, "code": {"ok"}}.Encode()
				response, err := http.Get(redirect)
				if err != nil {
					return err
				}
				response.Body.Close()
				if response.StatusCode != 200 {
					return fmt.Errorf("callback HTTP %d", response.StatusCode)
				}
				return nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			if opens.Load() != before {
				t.Fatal("startup opened browser")
			}
			if explicit {
				if requests.Load() != beforeHTTP {
					t.Fatal("explicit server contacted before consent")
				}
				serverCfg.OAuth.ClientID = "changed"
				serverCfg.OAuth.Scopes[0] = "changed"
			} else {
				if rt.mcp[0].status != "" {
					t.Fatal("anonymous discovery required consent")
				}
				_, err := rt.tools[0].Call(t.Context(), json.RawMessage("{}"))
				if err == nil || strings.Contains(err.Error(), "MUST NOT LEAK") {
					t.Fatal("expected sanitized authorization error")
				}
			}
			if opens.Load() != before || rt.mcp[0].status != needsAuth {
				t.Fatal("server did not await explicit Connect")
			}
			local := engine.NewLocalClient()
			runner, err := rt.AddTo(local)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- rt.ConnectMCP(t.Context(), "gmail") }()
			}
			<-entered
			if rt.mcp[0].status != connecting {
				t.Fatal("no pending connection")
			}
			close(proceed)
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if opens.Load() != before+1 || rt.mcp[0].status != connected {
				t.Fatal("connection was not shared")
			}
			if len(rt.workerTools) != 0 {
				t.Fatal("authorized server leaked into new worker grants")
			}
			if err := rt.ConnectMCP(t.Context(), "gmail"); err != nil || opens.Load() != before+1 {
				t.Fatal("duplicate Connect reopened consent")
			}
			if err := local.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, Conversation: "group", To: string(runner.AgentID()), Text: "List labels"}); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "http://localhost/v1/chat/completions", strings.NewReader(`{"model":"agent","messages":[{"role":"user","content":"labels"}]}`))
			req.RemoteAddr = "127.0.0.1:5010"
			resp := httptest.NewRecorder()
			rt.Handler().ServeHTTP(resp, req)
			if resp.Code != 200 || !strings.Contains(resp.Body.String(), "done") {
				t.Fatalf("chat returned HTTP %d: %s", resp.Code, resp.Body.String())
			}
			if calls.Load() != beforeCalls+2 || callDefs.Load() != beforeDefs+2 {
				t.Fatalf("model and tool calls did not run via both clients: %d, %d", calls.Load()-beforeCalls, callDefs.Load()-beforeDefs)
			}
		})
	}
}

func TestMCPControlOriginAndStartupChallenge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer scope="read"`)
		http.Error(w, "test", http.StatusUnauthorized)
	}))
	defer srv.Close()
	rt, err := Open(t.Context(), Config{Model: "m", MCPServers: []MCPServer{{URL: srv.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if err := rt.ConnectMCP(t.Context(), "server-1"); !errors.Is(err, errNoOpener) {
		t.Fatalf("Connect without opener: %v", err)
	}
	t.Setenv("TEST_BEARER_FOR_MCP", "fixture")
	if other, err := Open(t.Context(), Config{Model: "m", MCPServers: []MCPServer{{URL: srv.URL, BearerTokenEnv: "TEST_BEARER_FOR_MCP"}}}); err == nil {
		other.Close()
		t.Fatal("invalid explicit bearer became interactive")
	}
	for _, tc := range []struct {
		method, path, origin, header, peer string
		status                             int
	}{
		{"GET", "servers", "", "1", "127.0.0.1:1", 200}, {"GET", "servers", "https://other.invalid", "1", "127.0.0.1:1", 403}, {"GET", "servers", "", "", "127.0.0.1:1", 403},
		{"POST", "connect", "", "1", "127.0.0.1:1", 403}, {"POST", "connect", "http://localhost", "1", "192.0.2.2:2", 403}, {"POST", "connect", "http://localhost", "1", "127.0.0.1:1", 409},
	} {
		req := httptest.NewRequest(tc.method, "http://localhost/api/mcp/"+tc.path, strings.NewReader(`{"name":"server-1"}`))
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		req.RemoteAddr = tc.peer
		req.Header.Set("X-AgentPlane-UI", tc.header)
		w := httptest.NewRecorder()
		rt.Handler().ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%+v: status=%d", tc, w.Code)
		}
	}
}
