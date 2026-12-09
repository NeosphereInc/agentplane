package mcptools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
	"github.com/NeosphereInc/agentplane/spawn"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestSpawnServerArgumentsAndContent(t *testing.T) {
	want := []engine.Block{
		{Type: "text", Text: "Opening caption"},
		{Type: "image", URI: "urn:fixture:original%2Fimage"},
		{Type: "text", Text: "Sound"},
		{Type: "audio", Data: []byte("sound"), MIMEType: "audio/wav"},
		{Type: "text", Text: "Closing clip"},
		{Type: "video", Data: []byte("clip"), MIMEType: "video/mp4"},
	}
	for _, mode := range []string{"enabled", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			var calls []mcptools.AgentSpec
			run := func(_ context.Context, agent mcptools.AgentSpec, task string) ([]engine.Block, error) {
				calls = append(calls, agent)
				if task != " review " {
					return nil, errors.New("incorrect task")
				}
				return want, nil
			}
			if mode == "disabled" {
				run = nil
			}
			server := mcptools.NewSpawnServer(run)
			session, err := client.NewInProcessClient(server)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { session.Close() })
			if err := session.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			r := mcp.InitializeRequest{}
			r.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
			r.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
			if _, err := session.Initialize(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			tools, err := mcptools.Discover(t.Context(), session)
			if err != nil {
				t.Fatal(err)
			}
			call := func(raw string) (*mcp.CallToolResult, error) {
				return session.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "spawn_agent", Arguments: json.RawMessage(raw)}})
			}
			const basic = `{"agent":{"prompt":" Exact.\n "},"task":" review "}`
			if mode == "disabled" {
				if len(tools) != 0 {
					t.Fatal("leaf advertised spawn")
				}
				result, err := call(basic)
				if err == nil && !result.IsError {
					t.Fatal("leaf accepted direct call")
				}
				return
			}
			if len(tools) != 1 || tools[0].Name != "spawn_agent" {
				t.Fatal(tools)
			}
			checkSpawnSchema(t, server.GetTool("spawn_agent").Tool.RawInputSchema)
			for _, raw := range []string{
				`{"agent_id":"editor","task":"review"}`,
				`{"agent":{"group_id":"other","prompt":"p"},"task":"t"}`,
				`{"agent":{"agent_id":"fixed","prompt":"p"},"task":"t"}`,
				`{"prompt":"p","task":"review"}`,
				`{"agent":{"name":"a","prompt":"p"},"task":"t"}`,
				`{"agent":{"prompt":"p"},"task":"t","depth":0}`,
				`{"agent":{"prompt":"p","api_key_env":"KEY"},"task":"t"}`,
				`{"agent":{"prompt":"p","base_url":"http://other"},"task":"t"}`,
				`{"agent":{"prompt":"p","tools":[]},"task":"t"}`,
				`{"agent":{"prompt":"p","tools":["read_note"]},"task":"t"}`,
				`{"agent":{"prompt":"p","tools":null},"task":"t"}`,
				`{"agent":{"prompt":"p","mcp_servers":[]},"task":"t"}`,
				`{"agent":{"prompt":"p","permissions":{}},"task":"t"}`,
				`{"agent":{"prompt":"p"},"task":"t","tools":[]}`,
				`{"agent":{"prompt":" "},"task":"t"}`,
				`{"agent":{"prompt":12},"task":"t"}`,
				`{"agent":{},"task":"t"}`,
				`{"agent":{"prompt":"p"},"task":" "}`,
				`{"agent":{"prompt":"p"}}`,
			} {
				result, err := call(raw)
				if err == nil && !result.IsError {
					t.Fatalf("accepted invalid input %s", raw)
				}
			}
			if len(calls) != 0 {
				t.Fatal("invalid request reached callback")
			}
			got, err := tools[0].CallContent(t.Context(), json.RawMessage(basic))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, []mcptools.AgentSpec{{Prompt: " Exact.\n "}}) {
				t.Fatalf("changed agent or wrong launch count: %#v", calls)
			}
			if !reflect.DeepEqual(got.Output, want) || !reflect.DeepEqual(got.Content, []engine.Block{want[0], want[2], want[4]}) {
				t.Fatalf("child result: %#v", got)
			}
		})
	}
}

func checkSpawnSchema(t *testing.T, raw json.RawMessage) {
	t.Helper()
	type schema struct {
		AdditionalProperties *bool
		Type                 string
		Required             []string
		Properties           map[string]json.RawMessage
	}
	var outer, agent schema
	if json.Unmarshal(raw, &outer) != nil || json.Unmarshal(outer.Properties["agent"], &agent) != nil {
		t.Fatalf("invalid schema %s", raw)
	}
	for _, check := range []struct {
		node     schema
		fields   []string
		required []string
	}{{outer, []string{"agent", "task"}, []string{"agent", "task"}}, {agent, []string{"prompt"}, []string{"prompt"}}} {
		n := check.node
		if n.Type != "object" || n.AdditionalProperties == nil || *n.AdditionalProperties ||
			len(n.Properties) != len(check.fields) || !slices.Equal(n.Required, check.required) {
			t.Fatalf("unexpected object schema: %s", raw)
		}
		for _, field := range check.fields {
			if field == "agent" {
				continue
			}
			var spec struct {
				Type      string
				MinLength int
				Pattern   string
			}
			if json.Unmarshal(n.Properties[field], &spec) != nil || spec.Type != "string" || spec.MinLength != 1 || spec.Pattern != `\S` {
				t.Fatalf("unexpected %s schema: %s", field, raw)
			}
		}
	}
}

func TestSpawnErrorDisclosure(t *testing.T) {
	const private = "private provider detail"
	for _, test := range []struct {
		err     error
		message string
	}{
		{errors.New(private), "The delegated agent could not complete its task."},
		{fmt.Errorf("%w: %s", mcptools.ErrSandboxToolGrant, private), mcptools.ErrSandboxToolGrant.Error()},
		{spawn.ErrWorkerProtocol, spawn.ErrWorkerProtocol.Error()},
	} {
		s := mcptools.NewSpawnServer(func(context.Context, mcptools.AgentSpec, string) ([]engine.Block, error) {
			return nil, test.err
		})
		tool := discoverOne(t, s)
		_, err := tool.CallContent(t.Context(), json.RawMessage(`{"agent":{"prompt":"p"},"task":"t"}`))
		if err == nil || !strings.Contains(err.Error(), test.message) || strings.Contains(err.Error(), private) {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	}
}
