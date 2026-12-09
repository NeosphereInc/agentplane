package host

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/NeosphereInc/agentplane"
	"github.com/NeosphereInc/agentplane/mcptools"
)

func TestWorkerNamePolicy(t *testing.T) {
	base := `{"name":"host","model":"m"`
	load := func(extra string) Config {
		t.Helper()
		cfg, err := readConfig(base + extra + "}")
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	defaults := load("")
	for _, name := range []string{"internet_search", "generate_image", "edit_image", "describe_image", "download_image_from_url"} {
		if !defaults.allowedWorkerTool(name) {
			t.Fatalf("missing default %s", name)
		}
	}
	for _, name := range []string{"x_internet_search", "sandbox_read_file", "sandbox_write_file"} {
		if defaults.allowedWorkerTool(name) {
			t.Errorf("unexpected default capability %s", name)
		}
	}
	replace := load(`,"allowed_worker_tools":["edit|edit_text","review_.*"]`)
	for _, name := range []string{"edit", "edit_text", "review_long"} {
		if !replace.allowedWorkerTool(name) {
			t.Fatalf("expected full-name match for %s", name)
		}
	}
	for _, name := range []string{"generate_image", "xedit_text", "edit_extra", "xreview_ok"} {
		if replace.allowedWorkerTool(name) {
			t.Fatalf("unexpected match for %s", name)
		}
	}
	deny := load(`,"allowed_worker_tools":[]`)
	child, err := (boundTools{}).child(deny, mcptools.AgentSpec{Prompt: "edit"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var plan workerPlan
	if err := json.Unmarshal(child.Config, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Agent.AllowedWorkerTools == nil || plan.Agent.allowedWorkerTool("internet_search") {
		t.Fatal("empty policy changed across worker IPC")
	}
	for _, extra := range []string{`,"allowed_worker_tools":null`, `,"allowed_worker_tools":[null]`, `,"allowed_worker_tools":[7]`, `,"allowed_worker_tools":["x)|y("]`} {
		if _, err := readConfig(base + extra + "}"); err == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
}

func TestWorkerToolPolicyFollowsImmediateParent(t *testing.T) {
	root, err := readConfig(`{"name":"root","model":"m","allowed_worker_tools":["reference_(lookup|search)"]}`)
	if err != nil {
		t.Fatal(err)
	}
	source := MCPServer{URL: "https://fixture.invalid/reference"}
	lookup := boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "reference_lookup"}}, server: source}
	search := boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "reference_search"}}, server: source}
	other := boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "reference_lookup_extra"}}, server: source}
	grant := func(cfg Config, tools boundTools, want ...string) Config {
		t.Helper()
		child, err := tools.child(cfg, mcptools.AgentSpec{Prompt: "Review"}, "")
		if err != nil {
			t.Fatal(err)
		}
		var plan workerPlan
		if err := json.Unmarshal(child.Config, &plan); err != nil {
			t.Fatal(err)
		}
		if len(plan.Grants) != 1 || plan.Grants[0].Server != source || !slices.Equal(plan.Grants[0].Names, want) {
			t.Fatalf("unexpected worker grants %+v", plan.Grants)
		}
		return plan.Agent
	}
	parent := grant(root, boundTools{lookup, search, other}, lookup.Name, search.Name)
	grant(parent, boundTools{search}, search.Name)
}

func TestPolicyCannotHandDownBroaderWorkspaceCredential(t *testing.T) {
	root, err := readConfig(`{"name":"root","model":"m","allowed_worker_tools":["sandbox_read_file"]}`)
	if err != nil {
		t.Fatal(err)
	}
	readOrigin := MCPServer{URL: "https://fixture.invalid/read", BearerTokenEnv: "TEST_POLICY_READ"}
	writeOrigin := MCPServer{URL: "https://fixture.invalid/write", BearerTokenEnv: "TEST_POLICY_WRITE"}
	t.Setenv(readOrigin.BearerTokenEnv, "shared-fixture")
	t.Setenv(writeOrigin.BearerTokenEnv, "shared-fixture")
	read := boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "sandbox_read_file"}}, server: readOrigin}
	write := boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "sandbox_write_file"}}, server: writeOrigin}
	search := boundTool{Tool: engine.Tool{ToolDefinition: engine.ToolDefinition{Name: "internet_search"}}, server: readOrigin}
	spec := mcptools.AgentSpec{Prompt: "Read the draft"}
	// Separate endpoints backed by one shared credential and a single mixed
	// endpoint both retain the upstream write capability.
	for _, origin := range []MCPServer{writeOrigin, readOrigin} {
		write.server = origin
		if _, err := (boundTools{read, write}).child(root, spec, ""); !errors.Is(err, mcptools.ErrSandboxToolGrant) {
			t.Fatal("accepted or misdiagnosed broader workspace access", err)
		}
		if _, err := (boundTools{search, write}).child(Config{}, spec, ""); !errors.Is(err, mcptools.ErrSandboxToolGrant) {
			t.Fatalf("default search grant sharing workspace access returned %v, want ErrSandboxToolGrant", err)
		}
	}
	write.server = writeOrigin
	t.Setenv(writeOrigin.BearerTokenEnv, "write-only-fixture")
	child, err := (boundTools{read, write}).child(root, spec, "")
	if err != nil || !slices.Equal(child.Env, []string{readOrigin.BearerTokenEnv + "=shared-fixture"}) {
		t.Fatal("separately scoped read grant failed", err)
	}
}
