package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/NeosphereInc/agentplane/host"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestVersion(t *testing.T) {
	var versionOut bytes.Buffer
	if err := run(t.Context(), []string{"-version"}, &versionOut, io.Discard); err != nil || strings.TrimSpace(versionOut.String()) != host.Version {
		t.Fatalf("version = %s, %v", &versionOut, err)
	}
}

// The helper goes through main's normal signal and flag handling in a separate OS process.
func TestCommandProcess(t *testing.T) {
	if os.Getenv("TEST_AGENT_ENGINE_CHILD") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"agent-engine"}, os.Args[i+1:]...)
			main()
			os.Exit(0)
		}
	}
	os.Exit(2)
}

func TestCommandSurvivesStdinAndCancelsInflight(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		name   string
		signal os.Signal
		active bool
	}{
		{"terminate with active chat", syscall.SIGTERM, true},
		{"interrupt", os.Interrupt, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			source := fmt.Sprintf(`{"name":"Sample Agent","model":"local","provider":"openai-compatible","base_url":%q}`, upstream.URL)
			if !tc.active {
				source = `{"model":"local","spawn_agent_tools_enabled":true}`
			}
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCommandProcess$", "--", "-config", source, "-port", "0")
			cmd.Env = append(os.Environ(), "TEST_AGENT_ENGINE_CHILD=1")
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Process.Kill()
			fmt.Fprintln(stdin)
			stdin.Close()
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				t.Fatalf("startup output %q: %v", line, err)
			}
			var alias, base string
			if _, err := fmt.Sscanf(line, "Serving model %q at %s", &alias, &base); err != nil || alias == "" {
				t.Fatalf("startup: %q", line)
			}
			if tc.active && alias != "Sample Agent" {
				t.Fatalf("configured alias changed to %q", alias)
			}
			if !strings.HasPrefix(base, "http://127.0.0.1:") || !strings.HasSuffix(base, "/v1") {
				t.Fatalf("address = %s", base)
			}
			req, err := http.NewRequestWithContext(ctx, "GET", base+"/models", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var models struct{ Data []struct{ ID string } }
			err = json.NewDecoder(resp.Body).Decode(&models)
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || len(models.Data) != 1 || models.Data[0].ID != alias {
				t.Fatalf("models = %+v, %v", models, err)
			}
			if tc.active {
				done := make(chan struct{})
				go func() {
					defer close(done)
					chat, _ := http.NewRequestWithContext(ctx, "POST", base+"/chat/completions", strings.NewReader(`{"model":"Sample Agent","messages":[{"role":"user","content":"stay active"}]}`))
					chat.Header.Set("Content-Type", "application/json")
					response, _ := http.DefaultClient.Do(chat)
					if response != nil {
						response.Body.Close()
					}
				}()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("upstream request did not start")
				}
				defer func() { cancel(); <-done }()
			}
			if err := cmd.Process.Signal(tc.signal); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("shutdown: %v: %s", err, &stderr)
			}
			if tc.active {
				select {
				case <-canceled:
				case <-ctx.Done():
					t.Fatal("upstream request survived shutdown")
				}
			}
		})
	}
}

func TestConfiguredRemoteMCPTools(t *testing.T) {
	t.Setenv("TEST_MCP_BEARER", "example")
	srv := server.NewMCPServer("fixture", "1")
	srv.AddTool(mcp.NewTool("echo", mcp.WithString("value", mcp.Required())), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(req.GetString("value", "")), nil
	})
	handler := server.NewStreamableHTTPServer(srv)
	var closed atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer example" {
			http.Error(w, "missing bearer", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			closed.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct {
				Role, Content string
				ID            string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "upstream-model" || len(req.Tools) != 1 || req.Tools[0].Function.Name != "echo" {
			http.Error(w, "missing configured tools or upstream model", 400)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == "user":
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"echo-42","type":"function","function":{"name":"echo","arguments":"{\"value\":\"hello\"}"}}]}}]}`)
		case last.Role == "tool" && last.Content == "hello" && last.ID == "echo-42":
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Received hello"}}]}`)
		default:
			http.Error(w, "unmatched tool result", 400)
		}
	}))
	defer upstream.Close()
	cfg := host.Config{Name: "sample", Model: "upstream-model", Provider: "openai-compatible", BaseURL: upstream.URL,
		MCPServers: []host.MCPServer{{URL: endpoint.URL, BearerTokenEnv: "TEST_MCP_BEARER"}}}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "agent.json")
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"-config", path, "-port", "0"}, writer, io.Discard)
		writer.CloseWithError(err)
		done <- err
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	startup := bufio.NewReader(reader)
	line, err := startup.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	_, base, ok := strings.Cut(strings.TrimSpace(line), " at ")
	if !ok {
		t.Fatal("missing startup address")
	}
	chatLine, err := startup.ReadString('\n')
	if err != nil || strings.TrimSpace(chatLine) != "Chat: "+strings.TrimSuffix(base, "/v1")+"/" {
		t.Fatalf("chat startup address = %q, error = %v", chatLine, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sample","messages":[{"role":"user","content":"echo"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var completion struct {
		Model   string
		Choices []struct{ Message struct{ Content string } }
	}
	if err := json.NewDecoder(resp.Body).Decode(&completion); err != nil || resp.StatusCode != 200 || completion.Model != "sample" || len(completion.Choices) != 1 || completion.Choices[0].Message.Content != "Received hello" {
		t.Fatalf("completion = %+v, HTTP %d, %v", completion, resp.StatusCode, err)
	}
	t.Cleanup(func() {
		if closed.Load() != 3 {
			t.Errorf("expected all three authenticated sessions closed, got %d", closed.Load())
		}
	})
	cfg.MCPServers = append(cfg.MCPServers, cfg.MCPServers[0])
	_, err = host.Open(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "duplicate MCP tool") {
		t.Fatalf("duplicate tools: %v", err)
	}
}

func TestOpenURLReportsDesktopLauncherFailure(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 31\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	if err := openURL(t.Context(), "https://example.invalid/consent"); err == nil || !strings.Contains(err.Error(), "31") {
		t.Fatalf("opener error=%v, want launch failure", err)
	}
}
