# AgentPlane

<img src="assets/agentplane-logo.png" width="512" alt="AgentPlane">

## Product vision

AgentPlane is the first sandbox agent manager that is built from first principles to be light, fast and debuggable for the enterprise.

The control plane is the state AgentPlane maintains in the engine process. It tracks the agent mesh, conversation history, and which tools each agent can call. It also holds any generated workspace encryption keys, in memory only. The LLM provider is the brain for hire. It uses the context the engine supplies to decide how to respond and which tools to call.

AgentPlane is designed to coordinate thousands of data plane nodes per user session. Each data plane node, such as an MCP server or a sandbox, exposes tools an agent can call. A compute sandbox exposes file tools. A Gmail MCP server exposes mail tools.

Using a fully composable, bottom-up, first-principles-based design for an agent runtime, we are able to achieve the following qualities in our agent runtime:

1) **Sandbox.** Isolate each agent’s workspace. The operator decides which resources an agent can access and what it can do with them.
2) **Spawn.** Let agents work as named peers. Any agent can start another and message any agent in its group by name, with no more authority than the host grants. The host runs every agent’s tool calls, so agents hold no credential but the model key.
3) **Tracing.** Make each run explainable. Operators should be able to follow work across agents, diagnose failures, evaluate results and account for cost without exposing private content.
4) **Compliance Ready.** Shorten the path to production for teams and enterprises running mission-critical workloads in compliance-heavy regulated environments. AgentPlane provides workspace permissions, encryption at rest, scoped tool access, and execution traces. These give your teams controls and evidence they can reuse when addressing FedRAMP, GDPR, or PCI DSS requirements.

Today you can embed the standard-library Go core to build agents that call tools, exchange messages and return text or media. The native CLI serves an OpenAI-compatible Chat Completions endpoint, so you can keep your existing eval cases and grader.

[Sandbox and sub-agent design](docs/subagent-processes.md) · [Tracing PRD](docs/agent-tracing-prd.md) · [Federal deployment milestone](#next-design-milestone--us-federal-deployments)

## Quick start

Run the agent as a non-root user. Get the `agent-engine` binary in one of two ways.

**Download a release** for macOS from [Releases](https://github.com/NeosphereInc/agentplane/releases). On an Intel Mac, use `darwin-amd64` instead of `darwin-arm64`.

```sh
curl -fLO https://github.com/NeosphereInc/agentplane/releases/latest/download/agent-engine-darwin-arm64
curl -fLO https://github.com/NeosphereInc/agentplane/releases/latest/download/SHA256SUMS
shasum -a 256 --ignore-missing -c SHA256SUMS
mv agent-engine-darwin-arm64 agent-engine && chmod +x agent-engine
```

**Or build from source** with Go 1.25 or later.

```sh
git clone https://github.com/NeosphereInc/agentplane.git && cd agentplane
(cd cmd/agent-engine && go build -o ../../agent-engine .)
```

From the directory that holds `agent-engine`, start it and open the **Chat** link it prints, such as `http://127.0.0.1:8080/?token=…`. The token is new at each start and signs your browser in to the agent form with an HttpOnly cookie; other local programs can chat but cannot read or change the agent.

```sh
./agent-engine
```

The first visit shows the agent form. Choose a provider, enter the model, such as `Qwen/Qwen3.5-9B` on Together AI, and paste your API key; secret fields stay masked until you select the eye. Add MCP servers such as `https://learn.microsoft.com/api/mcp`, pick a workspace and switch on **Spawn agents**, then select **Create agent**. The engine saves the configuration, keys included, sealed in `./agentplane-config/` and brings the agent back at the next start without the form. The gear beside **New chat** reopens the form; saving restarts the agent and keeps every session.

A local workspace without a workdir lives in the system temp directory, encrypted with a key held only in memory, and is deleted when the agent stops. With a workdir it stays across restarts, and **Copy from local folder** starts each new session’s workspace with that folder’s text files. [Sandbox configuration](docs/subagent-processes.md#sandbox-configuration)

Turn on **Profile this turn** before sending a message, then click **Agent Trace** to open that turn in a new Perfetto tab or use the arrow to download its trace. The trace covers the work the message starts in every agent and is ready once the session is idle.

![Profile this turn is on. The agent spawned a fact-checker, which read notes/brief.txt from the workspace; the open fold lists each agent message, and the turn's Agent Trace is ready on the right.](assets/agent-chat.png)

### Example: profile a fact-checker

Let's say you add a fact checker to your agent and want to see its overhead and track its performance. Just turn on **Profiling** and start chatting.

![Left: the chat with the turn's fold open, listing each agent message. Right: the same turn in Perfetto. The fact-checker track points to its message in the fold, and my-agent's second turn, woken by that reply, points to the final answer.](assets/profile-fact-checker.jpg)

## AgentPlane design

<img src="assets/agentplane-mark.png" width="72" alt="AgentPlane mesh above isolated sandboxes">

![Genesis Gateway is the control plane. It holds the MCP connection to external services, sends spans to the telemetry hub, owns each group's workspace and the optional audit files, and routes every message in each group's mesh of agents. Each group appears as a chat session and can be replayed into a model eval that uses telemetry hub data.](assets/agentplane-planes.svg)

AgentPlane runs one Genesis Gateway as the control plane: it owns every MCP connection, file tool and message route, while each group's agents call the model API directly and talk to each other in their own mesh in the data plane, with a workspace kept apart in the storage plane. The same groups surface as chat sessions, and their replays plus telemetry hub data drive model evals.

### Sandbox

One `sandbox` configuration serves every session. With profiling on, a trace shows which workspace-relative path each file call used, how long it took and whether it succeeded. The trace omits file contents.

The agent form’s **Workspace** section sets the `sandbox` object: a `provider` (`local`, `e2b`, `vercel` or `runtime`), its `api_key` and existing sandbox `id` for a cloud provider, an `encryption_key` and `workdir` for kept local workspaces, a `copy_local_workdir` folder of starting text files (hidden files and folders skipped, 64 MiB at most) and the granted `permissions`. Each session gets its own local workspace, shared with the agents it spawns. A cloud sandbox serves every session, and the folder is copied into its `workdir` once. [Sandbox configuration](docs/subagent-processes.md#sandbox-configuration)

### Observability

With capture enabled, the session isolation layer records model calls, the MCP tool adapter records tool calls, and the sandbox isolation layer records file reads and writes.

To export traces, switch on **Profiling** in the agent form, or send these fields in the agent configuration, and point `endpoint` at your running collector’s OTLP/HTTP trace receiver.

```json
{
  "profiling": true,
  "trace_output": {
    "kind": "otlp_http",
    "endpoint": "http://127.0.0.1:4318/v1/traces"
  }
}
```

With `profiling_token` set, a script can switch profiling without the browser: `PUT /admin/profiling` with `Authorization: Bearer <profiling_token>` and the body `{"enabled":true}` or `{"enabled":false}`. The route refuses browser requests and answers `404` when no token is set.

### Inference

Each agent sends its own request to the model endpoint configured for its host and receives the reply directly. The examples use Together AI or endpoints compatible with the OpenAI Chat Completions API. When group history is enabled, it shows who said what across agents. With profiling enabled, each model call also reports its duration, outcome and any input or output token counts the provider returns.

To use OpenAI, choose **OpenAI** as the provider in the agent form and enter a model such as `gpt-4.1-mini` with your OpenAI key. For another OpenAI-compatible endpoint, choose **Custom endpoint** and enter its API base URL and key.

To send a request once to a second model when `model` is missing (HTTP 404) or fails with HTTP 429, 500, 502 or 503 or a network error, set `fallback_model`. Agents retry those failures first; the chat endpoint does not.

## Interfaces

**Agent configuration.** `POST /agent` creates the agent from an `AgentConfigRequest` JSON body and answers `201`, or `409` while an agent runs. `PUT /agent` creates or replaces it; the running agent stops, the new one starts with the same sessions, and an invalid body leaves the old one running. `GET /agent` returns the configuration, or `404` before one exists. Each request must carry `X-AgentPlane-UI: 1`, the cookie that opening the Chat link sets and, unless it is a `GET`, an `Origin` matching the engine’s own loopback address; `/agent/secrets`, `/api/mcp/` and `/ui/traces` need the same. The body allows no unknown fields.

| Field | Meaning |
| --- | --- |
| `provider` | `together` (the default), `openai` or `custom`. |
| `base_url` | With `custom` only: the OpenAI-compatible API base URL. |
| `model`, `fallback_model` | The model, and one tried once when it is missing or fails. |
| `api_key` | Secret: the provider key. |
| `system` | The system prompt. |
| `mcp_servers` | Rows of `url`, an optional `name` (`server-N` by default), and either `bearer_token` (secret) or `oauth` {`issuer`, `client_id`, `client_secret` (secret), `scopes`}. |
| `sandbox` | The workspace; see [Sandbox configuration](docs/subagent-processes.md#sandbox-configuration). |
| `spawn_agents` | Gives agents the spawn and message tools. |
| `allowed_worker_tools` | Regular expressions for the external tools spawned agents receive. |
| `profiling`, `trace_output`, `profiling_token` (secret) | Tracing; see Observability. |
| `allowed_origins` | Other browser origins allowed to call the chat routes: `/v1/models`, `/groups/{id}/v1/chat/completions`, `/groups` and `/groups/events`. |

Every field tagged `secret:"true"` in Go comes back from `GET` as a mask and never reaches a log. Send a mask back unchanged to keep the saved secret, unless where it goes changed: a new `provider` or `base_url` for `api_key`, a new server `url` or `issuer` for an MCP secret, or a new sandbox `provider` or `id` for its `api_key` needs the secret entered again. `GET /agent/secrets` lists their JSON paths, which the form masks.

**Chat endpoint.** Each chat is a session that the agent remembers. Send the model name `agent` and the new user message to `POST /groups/{id}/v1/chat/completions`, where `{id}` is the session’s ID of 1 to 64 letters, digits, hyphens or underscores. The agent answers the last user message and keeps the rest of the session itself. Your client can receive a complete reply or request a stream. `GET /groups` lists the sessions, latest message first. `GET /groups/events` streams every session’s messages, including its agents’ messages, as server-sent events and replays those after `Last-Event-ID`.

**Keeping sessions across restarts.** `agent-engine` keeps every session’s messages in `./agentplane-messages/` and the agent’s configuration, keys included, and its MCP grants in `./agentplane-config/`, and restores them at the next start; `-messages-audit-path DIR` and `-agent-config-audit-path DIR` move them, and an empty path keeps them in memory only, so the form appears at every start. Both are sealed with AES-256-GCM under a key from `AGENTPLANE_CONFIG_AUDIT_KEY` (32 bytes in standard base64) or else your macOS Keychain, created on first use, and a file that does not open with that key stops startup. Without a key store the files are plaintext, with mode `0600` in `0700` directories. Local workspaces last across restarts when the sandbox has a `workdir`.

**MCP tools.** An agent can call tools exposed by a connected Model Context Protocol (MCP) server. For workspace files, the host grants the agent permission to read, write, or both.

**Embedding in Go.** The `genesis` package is the control plane process that runs your agent. Build a `genesis.Config` and pass it to `genesis.Open(ctx, cfg)`, or serve `genesis.NewServer(ctx, opts...)` for the form and `/agent` routes. Call `runtime.AddTo(engine.NewLocalClient())` to run the configured agent in your process or serve `runtime.Handler()` over HTTP behind your own sign-in. When spawning is enabled, pass the absolute path of the trusted `agent-engine` executable built with your host using `genesis.WithWorkerExecutable(path)`. `Open` fails without it and never searches `PATH`. Close the runtime when your application finishes. [Go example](genesis/example_test.go)

### Connect Gmail tools

Add this server to `mcp_servers` to use Gmail’s `list_labels` tool. In the agent form, add a server with this URL and fill its **OAuth** fields with the client ID and client secret from your Google Desktop OAuth app.

```json
{
  "name": "gmail",
  "url": "https://gmailmcp.googleapis.com/mcp/v1self",
  "oauth": {
    "issuer": "https://accounts.google.com",
    "client_id": "<your-desktop-client-id>",
    "client_secret": "<your-desktop-client-secret>",
    "scopes": ["https://www.googleapis.com/auth/gmail.labels.readonly"]
  }
}
```

Open the Chat URL and select **Connect** beside the server, **gmail** when its `name` is set through the API and otherwise `server-N` by its row. After you authorize the app, the next turn can use the connected tools. `agent-engine` reconnects them at the next start unless `-agent-config-audit-path` is empty. In Go, pass `genesis.WithOpenURL(func(context.Context, string) error)` to `genesis.Open` and call `runtime.ConnectMCP(ctx, "gmail")` on the user’s request. Use a separate runtime for each Google user.

## Next design milestone — U.S. federal deployments

A downloadable open-source binary cannot earn a FedRAMP designation. For an in-scope cloud service, assessment covers the specific offering and its deployment boundary. An agency that operates the engine in its own system makes its own authorization decision. [Federal policy on FedRAMP scope](https://www.fedramp.gov/resources/documents/FedRAMP_Policy_Memo.pdf#page=5)

The next design will map LLM providers’ inference endpoints, sandbox providers, trace destinations and credential handling to the controls and evidence a deployment needs. Two concrete targets are restricting connections to approved destinations and shipping a software bill of materials with signed build provenance. [NIST SP 800-53 Rev. 5](https://csrc.nist.gov/pubs/sp/800/53/r5/upd1/final)

For the public repository, a separate goal is to publish the project’s self-assessment against the OpenSSF Best Practices passing criteria so anyone can inspect the evidence. [OpenSSF Best Practices](https://www.bestpractices.dev/en)

## Applications

Each engine is one agent behind an OpenAI-compatible endpoint, with its own config, tools, workspace and traces. That makes it a building block for these system designs.

- **Model evals.** Point an eval harness such as Inspect AI, promptfoo, OpenAI Evals or Braintrust at the engine’s `/groups/{id}/v1/chat/completions` URL, one session per case. You grade the whole agent, including its tool calls and sub-agents, not just the model, and every case leaves a trace.
- **Reinforcement learning environments.** Use the engine as the agent under training in an RL environment for agentic fine-tuning. Each rollout runs in its own sandbox, and the trace records the tool calls and token counts a reward function can score.
- **LLM gateway with tracing.** Put the engine between your apps and providers such as OpenAI, Together AI or any OpenAI-compatible endpoint, the way teams use LiteLLM or Portkey. Send OTLP traces to Langfuse, Arize Phoenix, Datadog, Honeycomb or Grafana Tempo.
- **Personal agent fleets.** Run one engine per employee or customer, each with its own agent config, OAuth connections such as Gmail, and encrypted workspace. This is the “AI assistant for every employee” or per-tenant agent in a multi-tenant SaaS product.
- **Agent swarms and multi-agent systems.** Run one engine per pod or VM behind a local proxy or sidecar, and run many on one host or a Kubernetes cluster. The engine accepts loopback connections only. Inside one engine, agents spawn named peers that message each other, similar to orchestrator-worker patterns in CrewAI, AutoGen, LangGraph or the OpenAI Agents SDK.
- **Background coding and research agents.** From a Go host, give an agent a cloud sandbox on E2B, Vercel or Runtime and let it read, write and delegate work without touching your machine, like Codex, Claude Code or Devin-style agents.
- **Private and on-premises AI.** Keep files in an encrypted local workspace, route inference to a self-hosted OpenAI-compatible server such as vLLM or Ollama, and keep traces in your own collector for regulated or air-gapped environments.
- **Chat front ends.** Any client that speaks the OpenAI API, such as Open WebUI or LibreChat, can select the agent as model `agent` and gain its MCP tools. Run the client on the same host, or reach the engine through a local proxy or sidecar.

## Contributing

[Run the tests and build release binaries](docs/contributing.md). To embed the source from another local module, add a Go `replace` for `github.com/NeosphereInc/agentplane` pointing to this directory. [Apache License 2.0](LICENSE)
