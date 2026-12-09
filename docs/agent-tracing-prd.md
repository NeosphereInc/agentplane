# Proposed PRD — agent tracing

**Goal.** An operator can open one capture, follow Writer’s request into a separately running Editor, find a slow sandbox read, and see token usage across both agents. The proposed boolean `profiler_enabled` sets each agent runtime’s initial profiling state and defaults to false. Spawning and the optional sandbox configuration are independent of profiling. The default output is one Perfetto `.pftrace` file at an operator-chosen path. Normal execution requires no listener.

**First implementation.** The Go runtime records named operations. The loopback CLI supports per-process live toggling, model-attempt usage, a Unix-socket Perfetto listener and direct OTLP/HTTP JSON export. Configured completions return `X-Trace-ID` for lookup. Dynamically spawned workers inherit the trace ID and eligible spawning span over private IPC. A captured child task links to its parent’s `agent.spawn` in Perfetto and OTLP. Embedded sandbox file tools record calls when their MCP handler has a profiling context. Cloud provisioning and the causal icicle viewer remain design work. [Profiling controls](#turn-profiling-on-or-off-while-running)

The built-in browser chat can capture one turn. Enable **Profile this turn** before sending a message, then download its **Agent Trace** to open in Perfetto. Each download is available in the current tab.

## Turn profiling on or off while running

Each agent runtime owns its profiler and exposes `SetProfiling(ctx, enabled bool) error`. Inject that profiler into the CLI’s `chatapi.New` model path and into embedded runner calls. Each `RecordedFunction` reads its agent’s instance. The standalone CLI runs one agent per process. Its proposed operator route, `PUT /admin/profiling` on the existing loopback port, accepts `{"enabled":true}` or `{"enabled":false}`. It requires a dedicated operator credential, rejects browser-origin requests and is unavailable through chat or model tools. The CLI calls the runtime directly. Control needs no polling or additional listener.

Serialize changes on the owning runtime. Enabling connects to the trace sink before publishing the active capture. A failed connection returns an error and leaves profiling off. On success, return HTTP 200 with the applied state, e.g. `{"enabled":true}`. Repeating the same PUT succeeds without starting another capture. Disabling takes effect for new calls before the reply. Existing scopes retain their capture until they end and their queued events can drain. In file mode, only an explicit stop of the shared listener finalizes the trace file.

Each PUT affects its addressed process. An operator can target other live agents on their own ports. New processes start with their configured launch setting. An operator can open the tap mid-loop to see what the agent does next. Turn it on after a model call and the next steps might appear as `sandbox.read` then `model.attempt`. Earlier work stays outside the capture. Close the tap during that attempt and its end still pairs with its begin.

## Every recordable function shares one call path

Every function designated recordable anywhere in the program is composed from the same generic `RecordedFunction[In, Out]`. Bind its private typed body and a static operation name once at construction. Choose a name that tells the operator what step is running, such as `sandbox.read` or `model.attempt`. Keep paths, prompts and arguments out of names. Its sole public invocation method, `Call`, runs that body. New operations need neither a change to a central dispatcher nor instrumentation in the business method. The named durations follow PyTorch’s profiling model. [PyTorch record_function](https://docs.pytorch.org/docs/stable/generated/torch.autograd.profiler.record_function.html) · [Kineto](https://github.com/pytorch/kineto)

Go design sketch, with the recording logic shown once:

```go
type RecordedFunction[I, O any] struct {
    name string
    profiler *Profiler // shared by this agent’s operations
    body func(context.Context, I) (O, error)
}

func (f RecordedFunction[I, O]) Call(ctx context.Context, in I) (out O, err error) {
    capture := f.profiler.activeCapture()
    if capture == nil { return f.body(ctx, in) }
    ctx, call := capture.beginInvocation(ctx, f.name)
    returned := false
    defer func() { call.end(returned, err) }()
    out, err = f.body(ctx, in)
    returned = true
    return
}

// Construct once, then use this operation from any caller.
editor.ReadDraft = NewRecordedFunction(agentProfiler, "sandbox.read", store.readDraft)
draft, err := editor.ReadDraft.Call(ctx, ref)
```

Every invocation that starts during capture emits a begin and matching end with its own ID and the function’s name. Each entry reads the runtime’s current state, even in an already-running request. A nested call takes its parent from the Go context when that parent belongs to the same capture. A newly enabled call with no recorded parent starts a visible branch. Repeated and concurrent calls have distinct IDs. The wrapper preserves the original result and error. During panic unwinding the defer records an interrupted call and the panic continues. An invocation keeps the capture decision made at entry. A hard process kill can leave its begin without an end.

For a model call, the wrapped body covers one actual provider attempt through completion, including the last streaming usage report. The adapter attaches reported counts to that invocation using its context. Retries enter `Call` again and receive fresh IDs.

Model attempts record the provider’s reported `tokens_in` and `tokens_out`. Sum reported counts once per attempt that began during capture, including attempts from participating descendants. An attempt that finishes after disable still contributes its final reported usage. An omitted count stays unknown even on success. Lost or unfinished events can make that observed subtotal partial. Work before or after the window, or in an unprofiled process, contributes no observations. Operation names, cancellation, failure and event loss are profiler bookkeeping. For `sandbox.read` and `sandbox.write`, the `path` event attribute contains the validated workspace-relative path, including when the backend operation fails. The profiler omits invalid paths and paths that exceed its 8 KiB key-and-value budget. Prompts, file contents, resolved host paths, commands, raw outputs, access tokens and grants are excluded.

### Engine signature changes

In `RunTurn`, today’s `next func(context.Context, []R) ([]B, error)` would become `next RecordedFunction[[]R, []B]`, invoked as `next.Call(ctx, results)`. Migrate `callTool` and `emit` likewise. For each designated operation, including model generation, tool execution and group/query handling, update its declaration, constructors, default handlers and callers together. Preserve domain results, errors and context cancellation. Acceptance requires migrating the CLI, optional adapters, embedding Go applications and their tests, and rebuilding affected external binaries. Trace each entry point to verify every designated invocation goes through `Call`, with no direct path to the private body.

## Default file output — one listener, many processes

An operator-owned listener runs independently of the root. On Linux and macOS, each process connects to its Unix-domain socket in a user-private directory. The root assigns a family ID to the process tree and a run ID to each incoming task. Trusted launch state passes both IDs, the capture endpoint and spawn flow to each child. The child attaches that trace identity to its own process context. Tool-call and query IDs retain their protocol roles.

Each producer timestamps scope start/end against the same host monotonic clock and sends length-prefixed batches over its own connection. A bounded queue keeps socket writes off the execution path. The listener reads complete frames from concurrent producers and serializes their packets to one file using a sequence per producer. Describe the clock in the trace and supply a clock snapshot for conversion where needed. Emit Perfetto track descriptors and properly nested slices on each logical execution track. Overlapping Go work uses separate tracks. A trace-wide flow connects a spawn or fork to the new track’s first scope. Arrival order does not determine timing. [Track events and flows](https://perfetto.dev/docs/instrumentation/track-events) · [Trace packet format](https://perfetto.dev/docs/reference/trace-packet-proto) · [Clock synchronization](https://perfetto.dev/docs/concepts/clock-sync)

On normal exit, a producer briefly drains its queue. A canceled caller ends its wait. A surviving child continues recording to the listener. Keep listening until the operator explicitly stops capture, including gaps with no connections while a launched child starts. On stop, drain complete frames and finalize. Sequence gaps, truncated frames and open scopes flag incomplete data. Hard kills can lose buffered events, including evidence that a scope started.

## Optional external trace destination

An operator with an on-premises OTLP/HTTP receiver could select it at launch. Choosing a destination leaves the `profiler_enabled` setting unchanged.

```json
{
  "trace_output": {
    "kind": "otlp_http",
    "endpoint": "https://otel.example.internal:4318/v1/traces"
  }
}
```

An optional adapter outside the engine core would export completed invocation spans directly from each engine process. Sending a span labeled `sandbox.read` to a remote collector is control-plane egress. The label describes the workspace operation observed in the sandbox data plane. Trusted child launch state carries the task’s trace ID and the spawning invocation’s span ID, so the collector can follow work across processes. A model span includes each available token count. This mode uses only the configured receiver and never starts or falls back to the file listener. Enabling confirms the exporter is ready to send. The receiver acknowledges individual export batches and can report partial rejection. A hard kill can lose unfinished or queued spans. [OTLP specification](https://opentelemetry.io/docs/specs/otlp/)

Perfetto’s native `traced` and `traced_relay` use Perfetto producer IPC. Sending the file listener’s custom frames to a different URL cannot speak that protocol. Native relay support would be a separate design decision. [Perfetto multi-machine architecture](https://perfetto.dev/docs/deployment/multi-machine-architecture)

## Viewer and acceptance

The interactive icicle must reconstruct causal depth from nested slices and spawn flows. Show **Writer request → spawn Editor → Editor task → sandbox read**. Editor’s two model calls bracket the read. Writer’s two calls bracket the spawn and produce the answer. Horizontal position and width show start time and elapsed duration. Concurrent siblings use distinct rows. Selecting a scope zooms to it and shows duration, completion outcome and any token counts. Stock Perfetto provides the track timeline and flow arrows. Delivery includes the causal icicle view. [Perfetto UI](https://perfetto.dev/docs/visualization/perfetto-ui)

- With only a test OTLP receiver running, complete a parent and child task. Check their trace ID, parent span ID and reported token counts at the receiver. Reject one export batch and verify it is reported as undelivered without creating a trace file.
- Start a model/tool loop with profiling off. Enable twice before the sandbox read. Assert that the next two invocations are labeled `sandbox.read` and `model.attempt`, in order. Disable twice during that attempt. Both invocations must have matched begin/end pairs, with no events for the earlier round or subsequent calls. Only the recorded attempt contributes reported tokens. Verify an unreachable sink leaves a disabled runtime off, browser and model callers cannot toggle it, and a second process keeps its own state.
- Bind a new, non-model `RecordedFunction` and call it twice. Expect two distinct invocation IDs, each pairing one begin and one end under the same function name. Repeat with nested and concurrent calls and check parentage. Verify the original error returns unchanged and a panic reaches its caller after the scope ends. With capture disabled, expect the same results and zero events.
- Delay the read by 900 ms. In the icicle, find that read under Editor. Repeat with a denied read and distinguish failure from cancellation. Four model attempts reporting 10 input and 2 output tokens each must total 40 and 8. Overlapping child durations must leave the parent’s measured wall time unchanged.
- Kill the root during a child task in survival mode. Verify the listener accepts the child’s final scope. Interrupt a producer mid-frame and verify the remaining trace opens with partial usage.
- Benchmark an empty scope against an uninstrumented call with Go’s allocation reporting. The disabled target is zero additional allocations, clock reads or IPC. Compare capture off/on for the same eight-process loopback workload across repeated runs on Linux and macOS. The enabled target is at most 5% additional p95 request latency with zero dropped batches.

### Measured request overhead

A predeclared comparison on macOS arm64 used eight loopback processes with zero simulated model delay and 11,520 requests per build per capture setting. At commit `9cfe525`, median trial p95 rose from **1.2592085 ms** with capture off to **1.4105215 ms** with capture on (**+12.02%**). The release candidate used 8 ms local batches, a 32 KiB read buffer and the existing packet writer’s buffer. Its median trial p95 rose from **1.257667 ms** to **1.321021 ms** (**+5.04%**). An independent holdout measured **+4.87%** with 23,040 requests per setting. Every enabled trace file contained 4,160 complete `agent.request` scopes and 4,160 complete `model.attempt` scopes, with exact expected token totals and no observed loss. The candidate results straddle the 5% target. Linux remains unmeasured.

A live scope start can spend up to 8 ms waiting for a producer batch. The producer sends sooner when it reaches 64 events or closes. A crash can lose the buffered tail.
