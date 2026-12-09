# Subagent processes and sandbox workspaces

The CLI launches a separate process for each delegated task on Linux and macOS. The process library, bundled spawn tool, lifetime policies and cross-process trace links are available. Go hosts can embed read and write MCP tools for a local directory or an existing Runtime, E2B or Vercel workspace. The CLI can attach its file tools to an existing local directory. [Spawning an agent](#spawning-an-agent)

## Local sandbox configuration

Set `sandbox.root` to an existing directory and grant the file operations the agent needs. This configuration permits reading files under `~/agentplane-demo`.

```json
{
  "sandbox": {"root": "~/agentplane-demo", "permissions": ["read"]}
}
```

Add `"write"` to permit changes within that directory. Omit `sandbox` to leave local file tools disabled. Spawning and profiling are configured independently. The CLI and embedded host use the same local configuration. Cloud attachment is available through the Go driver. Copying a local working directory to a remote sandbox is a proposed feature.

By default, the CLI, `host.Open` and the local sandbox driver require a non-root effective user ID, and the driver encrypts local workspace file contents with a separate AES-256-GCM key for each workspace. A library that embeds `engine.NewRunner` or `spawn.NewRoot` directly may run as root. Start with an empty directory. On reopen, the driver authenticates every file against its relative path and matching workspace key. It rejects plaintext, tampered files and links. File and directory names remain visible.

The default key directory is `agentplane/keys` beneath the engine account’s OS configuration directory. Set `sandbox.key_directory` to override it. Keep it outside all granted workspaces, owned by the engine account, with mode `0700`. Key files use mode `0600`. Back up the keys separately. For recovery, restore the workspace at its original physical path and restore its matching key in the key directory. Anyone who can run code as the engine account can access its keys.

The host process can set `AGENTPLANE_COMPLIANCE=true` or `on` to explicitly select the default. Set it to `false` or `off` to allow root execution and use plaintext local file I/O. An unrecognized setting stops startup. Workers inherit the root process’s mode.

## Embed the sandbox MCP server

Call `sandboxdriver.Open(ctx, credentialRef, workspaceID, root)` from the host. For a local directory, pass empty strings for both the credential reference and ID and a clean absolute directory path for `root`. To choose a private key location explicitly, use `sandboxdriver.OpenLocal(ctx, root, keyDirectory)`. The local `os.Root` confines the two file calls to that directory, and a process spawned on the host retains its operating-system permissions.

The host assigns one dedicated cloud sandbox to each workspace. Pass that sandbox’s existing ID or name and set `root` to `"/"` to authorize its entire guest. The agent stays in its current process. File calls use the provider file service’s guest identity. The cloud guest isolates workloads that run inside it. For example, `sandbox_read_file({"path":"workspace/draft.txt"})` reads `/workspace/draft.txt` inside that guest. A narrower cloud root, unknown credential reference, or missing required credential fails before any provider call. [Go driver](../mcptools/sandboxdriver/workspace.go)

| Credential reference | Existing workspace and required host configuration |
| --- | --- |
| `RUNTIME_API_KEY` | Runtime workspace ID and API key. [Workspace API](https://withruntime.com/docs/reference/workspaces) |
| `E2B_API_KEY` | Secure E2B sandbox ID and API key. [E2B quickstart](https://docs.e2b.dev/quickstart) |
| `VERCEL_OIDC_TOKEN` | Persistent sandbox name and project OIDC token. [Vercel Sandbox authentication](https://vercel.com/docs/sandbox/concepts/authentication) |
| `VERCEL_TOKEN` | Persistent sandbox name, access token, `VERCEL_TEAM_ID` and `VERCEL_PROJECT_ID`. [Vercel Sandbox authentication](https://vercel.com/docs/sandbox/concepts/authentication) |

For hosted Runtime, E2B and Vercel, admission relies on the provider’s documented storage encryption. Runtime describes encrypted disk layers, E2B describes its managed cloud storage defaults, and Vercel describes AES-256 for data on disk. The driver attaches through official service endpoints. These APIs provide no per-sandbox encryption attestation or customer-key selection. [Runtime trust](https://withruntime.com/docs/trust.md) · [E2B managed sandbox security](https://e2b.dev/security) · [Vercel encryption](https://vercel.com/docs/security/compliance)

Use each Vercel name for a single workspace lifetime. Reusing a deleted name can attach a later host to the replacement sandbox. Vercel file writes submit a regular file with mode `0600`.

To share files, the host passes the same open workspace to both MCP servers. Both bindings see the same files, and the host sets each binding’s read and write permissions independently of agent roles. To isolate two workspaces, open distinct guest IDs and bind each agent to its own handle.

```go
workspace, err := sandboxdriver.Open(ctx, "RUNTIME_API_KEY", workspaceID, "/")
if err != nil {
    return err
}
defer workspace.Close()

readWriteServer := mcptools.NewSandboxServer(workspace, mcptools.SandboxPermissions{Read: true, Write: true})
readOnlyServer := mcptools.NewSandboxServer(workspace, mcptools.SandboxPermissions{Read: true})
```

For in-process agents, create a separate MCP client for each server with `client.NewInProcessClient`, start and initialize it, and give each agent only the tools from its own client. For CLI agents, serve each binding on its own authenticated Streamable HTTP endpoint. Configure each agent’s `mcp_servers` with its endpoint `url` and its own `bearer_token_env`. The provider credential stays with the host. During shutdown, finish outstanding calls and close the clients and servers before closing the shared workspace once. [Host connection setup](../host/config.go)

An in-process host can give one runner a different workspace in each group. Create a shared server and discover its tools for the runner. Bind each host-opened handle using the runner's agent ID.

```go
var bindings mcptools.SandboxBindings
readWrite := mcptools.SandboxPermissions{Read: true, Write: true}
sandboxServer := mcptools.NewSandboxServer(&bindings, readWrite)
// Connect an in-process client to sandboxServer and give its tools to writer.
releaseDrafts, err := bindings.Bind(engine.GroupAgentKey{GroupID: "drafts", AgentID: writer.AgentID()}, draftsWorkspace, readWrite)
if err != nil {
    return err
}
defer releaseDrafts()
releaseReview, err := bindings.Bind(engine.GroupAgentKey{GroupID: "review", AgentID: writer.AgentID()}, reviewWorkspace, mcptools.SandboxPermissions{Read: true})
if err != nil {
    return err
}
defer releaseReview()
```

The shared server advertises the operations configured on it. Each file call checks the receiving runner's group and agent ID from its Go context and enforces that binding's permissions. An unbound child has no access. To share a workspace, bind its handle to each authorized key. Bindings live in memory. On restart, the host reopens its saved workspace IDs and binds the resulting handles. HTTP clients use the fixed, authenticated bindings above because a runner's Go context stays in its own process.

A read accepts `{"path":"draft.txt"}` and returns one text part containing the file. A write accepts `{"path":"draft.txt","content":"Ready"}` and returns one text part containing `File written.`. Supply canonical relative paths. The server rejects extra arguments and direct calls to ungranted tools. Backend failures return a generic error and discard partial file contents. An enabled profiler in the MCP handler’s Go context records `sandbox.read` and `sandbox.write` with the validated workspace-relative `path` as an event attribute. An HTTP MCP server supplies that context locally.

CLI workers can use configured MCP endpoints today. With `survive_root`, keep the host and each required binding available until accepted work finishes. Opening a cloud workspace can resume an existing guest.

### Control plane and data plane

The engine’s root and child processes form the **control plane**. They decide which agent acts next, invoke tools and send inference requests. The sandbox is the **data plane** for workspace operations. For example, the host grants Writer a read-only workspace and Writer asks Editor to review an existing draft. When Editor calls `sandbox_read_file`, its MCP server checks the grant and the driver reads the file using the backend identity. If Editor then sends that text to its configured LLM provider’s inference endpoint, that request is engine egress.

A network request initiated inside the sandbox is sandbox egress. If the engine calls an independent remote MCP tool, the engine owns the outbound call to that tool. Any onward requests from the tool are governed where it runs. The proposed deployment design treats each of these egress policies separately. A workspace read grant alone establishes no network restriction.

The Go spawn package imports the engine. Each worker runs a new copy of the trusted `agent-engine` executable, rejects a parent that speaks a different IPC protocol version before preparing, accepts one task over private IPC and returns its result to the live parent.

```text
Root agent process          depth 0
└── Editor process          depth 1
    └── Reviewer process    depth 2 (leaf)
```

## Spawning an agent

The root enables the bundled MCP tool with `spawn_agent_tools_enabled`. Each call takes a system prompt and a task, for example `{"agent":{"prompt":"Review the draft."},"task":"Read draft.txt."}`. The CLI configuration’s `name` is the model name chat clients select. The engine generates a separate, flat `AgentID` for each root. Each worker appends a fresh random segment to its launching agent’s ID. The private bootstrap carries the new ID and the immediate parent’s ID separately. The engine rejects tool lists, permission requests and MCP settings in these arguments. It launches a fresh process with the parent’s model and inference endpoint. A Go host can start each runner with `tree.AgentConfig()` and deliver its task in `tree.GroupID()` when a group is supplied. A tool calling `tree.Spawn(ctx, ...)` from a grouped runner passes the trusted group and streams worker messages back into the host’s group history, including nested workers. The root assigns observation order as messages arrive. If one encoded observation exceeds the 64 MiB IPC limit, its history entry keeps the agent, role and position with an `observation_omitted` block. The worker continues with the original message. Each worker keeps its own model conversation. The standalone HTTP client continues to supply its transcript with each request. The caller receives the result under its original tool-call ID. A disconnected caller cannot retrieve it later.

The root config sets the tool policy for the whole tree. By default, children inherit the parent’s available `internet_search`, `generate_image`, `edit_image`, `describe_image` and `download_image_from_url` tools. To delegate sandbox file access, opt in through `allowed_worker_tools`. For example, `["sandbox_read_file"]` passes only workspace reads from a read-only MCP connection. The list of Go regular expressions replaces the defaults. A tool passes if it belongs to the immediate parent and any expression matches its whole name. An empty list passes no external tools. The bundled `spawn_agent` is available at depths zero and one.

Workers reconnect to the original endpoints for their inherited tools and bind only the authorized names. To pass workspace read access while withholding write access, configure a separately scoped read endpoint and credential. The CLI rejects a grant that would still give the worker the excluded workspace operation through a shared endpoint or bearer.

## Process lifetime

Only process entry creates a fresh root `context.Context`. Pass it or a derived context explicitly down every handler, tool and goroutine call chain. A request context governs the caller’s wait. Once a child accepts a task, its own process context governs that work. Binding its lifetime to the initiating request with `exec.CommandContext` would kill it on an ordinary disconnect.

The root selects the policy. Every generation inherits it unchanged.

| Root policy | On root exit |
| --- | --- |
| `stop_with_root` (default) | The root holds the only pipe writer, marked close-on-exec. Descendants inherit and pass on only the read end. Graceful shutdown closes the writer. The OS closes it on abrupt root death. Every reader sees EOF and cancels its local process context. |
| `survive_root` (opt-in) | Descendants keep their own process contexts after the root exits. A child can finish accepted work after losing its caller. On Linux and macOS, detach it from the root’s foreground process group and controlling terminal. Give it independent standard streams so Ctrl-C, SIGHUP or a broken output pipe cannot end the work. |

Each process closes its listeners, MCP connections and descriptors at shutdown. A live parent calls `Wait` once per child to reap it.

For the shared Perfetto listener, OTLP export and planned causal icicle viewer, see the [agent tracing PRD](agent-tracing-prd.md).

## Acceptance checks

- For the CLI integration, exercise spawning, sandbox presence and profiling independently. With the sandbox omitted or null, check that populated credential variables cause zero provisioning calls and expose no sandbox tools.
- Run the same MCP client against each driver. Verify read-only discovery and direct write denial, then write and read the same draft with both permissions. Verify that local paths stay inside the opened directory and that a narrower cloud root fails before attachment.
- With cloud credentials present, confirm an empty reference still opens the local directory. For each named reference, check that only its provider is contacted and that missing credentials fail before attachment.
- Start the three-process tree under each policy. Shut down the root gracefully, then repeat with a hard kill. Check both descendants exit in the default mode or finish their accepted work in survival mode. Repeat with Ctrl-C at the root’s foreground terminal and verify live parents reap children.
- Cancel a request after child acceptance. Check the wait ends, the child follows its process policy, and the grandchild cannot spawn or change the inherited policy, even through direct MCP dispatch.
- Bind a read/write server and a read-only server to the same handle. Write a file through the first, then verify the second can read it and rejects a direct write. Open a different dedicated guest and verify the same relative path reads that guest’s own file.
