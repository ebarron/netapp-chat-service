# netapp-chat-service

A standalone, host-agnostic chat service that provides an agentic tool-use loop
powered by LLMs and MCP (Model Context Protocol) tool servers. It ships no
product-specific behavior and is not aware of the application that embeds it — a
host application injects the LLM provider, MCP servers, capabilities, system-prompt
text, interests, and any custom render tools via config (standalone) or
`server.ChatDeps` (embedded library).

## Features

- **Multi-provider LLM support** — OpenAI, Anthropic, AWS Bedrock, and any
  OpenAI-compatible custom/proxy endpoint, all behind a single streaming `Provider`
  interface.
- **MCP tool routing** — connect to multiple MCP servers (static list or dynamic
  Docker discovery); tools with the same name on different servers remain
  independently selectable.
- **Capability gating** — per-capability `off` / `ask` / `allow` states; ask-mode
  tools pause for explicit user approval before executing.
- **Read-only / read-write modes** — write-capable tools are filtered out in
  read-only mode (using MCP `ReadOnlyHint` annotations or a per-server
  `read_only_tools` allowlist).
- **High tool-count scaling (tool routing supervisor)** — optional in-band
  supervisor keeps the per-turn tool list under the provider's 128-tool cap
  as MCP servers grow: the model self-selects capability groups via an internal
  `load_tools` tool (no extra LLM round trip). Oversized servers can be offered
  tool-by-tool (`group_expand_threshold`). Off by default and byte-for-byte
  identical to legacy behavior when unset. See
  [docs/high-tool-count-scaling.md](docs/high-tool-count-scaling.md).
- **Interest system** — host-supplied, pattern-matched response templates that scope
  tools to relevant capabilities and teach the LLM to produce rich layouts. Users
  can create/update/delete their own interests via chat.
- **Declarative rendering** — the LLM emits typed JSON in fenced code blocks
  (`chart`, `dashboard`, `object-detail`) that the UI renders as React components;
  no executable code crosses the wire.
- **Bespoke render tools** — hosts can register Go `InternalTool`s (built on the
  `render/` toolkit) that deterministically build `object-detail` output instead of
  relying on the LLM to assemble JSON.
- **Canvas rendering** — `canvas-object-detail` / `canvas-dashboard` fences are
  converted to `canvas_open` SSE events so content opens in a pinned side panel.
- **Terminal renders (opt-in)** — renderer-owned metadata explicitly declares
  whether a self-contained result is presented inline or in a separate Canvas
  destination. Valid inline dashboards/details render once in the transcript;
  Canvas destinations carry renderer-owned handoff copy. Both commit history
  and skip the redundant follow-on provider round. Informational/error,
  invalid, and close payloads keep the normal recovery path.
- **Agentic-forward UI seams (opt-in, additive)** — a set of generic seams for
  building a docked assistant + canvas workspace: host-rendered content in a
  canvas tab (portal slot), a canvas **context provider** (`CanvasTabSummary`
  incl. a free-text `digest`) that keeps the LLM aware of on-screen content, and
  an **open-nav-view** seam (`agent.NewOpenNavTool()` + `open_nav` SSE event) for
  navigation-by-prompt. All default to today's behavior. See
  [docs/agentic-forward-seams.md](docs/agentic-forward-seams.md).
- **SSE streaming** — real-time token/tool-call/tool-result streaming for chat
  responses.
- **Embeddable** — run as a standalone binary or embed as a Go library
  (`server.New(deps).Handler()`); optionally serve a built-in chat UI.

## Quick Start (standalone)

```bash
# Build
go build -o chat-service ./cmd/chat-service

# Configure
cp config.example.yaml config.yaml
# Edit config.yaml with your LLM provider and MCP server details

# Run
./chat-service -config config.yaml
```

By default the service listens on `:8090` and exposes the JSON/SSE API only. The
chat UI is a separate React package (`@edjbarron/netapp-chat-component`) that a host
application embeds; the standalone binary does not bundle a UI.

## Embedding as a Go library

Hosts that embed the service construct `server.ChatDeps` directly instead of loading
a config file, then mount the returned `http.Handler`:

```go
import "github.com/ebarron/netapp-chat-service/server"

srv := server.New(&server.ChatDeps{
    Sessions:     sessions,     // *session.Manager
    Provider:     provider,     // llm.Provider
    Router:       router,       // mcpclient.ToolRouter
    Capabilities: capabilities, // []capability.Capability
    Catalog:      catalog,      // *interest.Catalog (optional)
    ExtraTools:   extraTools,   // map[string]agent.InternalTool — bespoke render tools, etc.
    PromptConfig: promptConfig, // agent.SystemPromptConfig (ProductName/Description/Guidelines/Vocabulary)
    Logger:       logger,

    // Optional tool-routing supervisor (`group_expand_threshold`); zero value == off.
    ToolRoutingMode:            "in-band",
    ToolRoutingExpandThreshold: 40,
})

// srv.ServeUI(myUIDistFS) // optional: serve a prebuilt UI dist the host embeds
mux.Handle("/", srv.Handler())
```

Hosts should attach terminal behavior at the renderer. Inline results stay in
the transcript and never receive a Canvas handoff:

```go
tools["render_fleet_health"].Handler =
    agent.WithInlineRenderCompletion(tools["render_fleet_health"].Handler)
```

Renderers that open a separate Canvas destination attach interest-owned handoff
copy:

```go
tools["render_volume_detail"].Handler = agent.WithCanvasHandoff(
    tools["render_volume_detail"].Handler,
    agent.CanvasHandoff{
        Kind: agent.CanvasHandoffResults,
        Heading: "Volume details are ready.",
        ActionLabel: "View results.",
    },
)
```

Legacy hosts can still opt selected interactive Canvas renderers into
render→done completion by tool name without changing `ChatDeps`:

```go
srv := server.NewWithOptions(deps,
    server.WithTerminalToolPolicy(func(name string) bool {
        return terminalRenderers[name]
    }),
)
```

The lower-level equivalents are `agent.WithTerminalToolPolicy` and
`agent.WithTerminalTools`. That legacy policy accepts only successful results
containing exactly one valid Canvas open/update with a built-in form/button (or
a host extension marked `interactive: true`). All terminal paths settle sibling
tools first.

### Binding a workflow to a specific MCP server

Ordinary chat needs no config or client changes. `Router.Tools()` and
`Router.ToolMap()` keep bare names for unambiguous tools. When servers both
publish `create_volume`, each gets a stable provider-safe name such as
`mcp__ontap__create_volume__<digest>`: the configured server name and the
original tool name determine the ID, not the MCP server's display name.
Use the advertised names in `load_tools` tool-level selections. Each routed
tool counts once toward capability totals and budgets. The generated
name format is reserved; a raw MCP name in that format is qualified as well.
Built-in and host tool names take precedence in chat.

A direct `CallTool` with an ambiguous bare name returns an error listing
qualified IDs and contacts neither server. Embedded workflows that already
know the target should bind by configured server ID and original tool name
instead of searching the merged list or constructing provider IDs. For example:

```go
func provisionONTAP(ctx context.Context, router *mcpclient.Router,
    ontapServerID string, buildArgs func(json.RawMessage) (json.RawMessage, error),
) (string, error) {
    route, ok := router.LookupTool(ontapServerID, "create_volume")
    if !ok {
        return "", fmt.Errorf("create_volume unavailable on %q", ontapServerID)
    }
    args, err := buildArgs(route.Definition.Schema)
    if err != nil {
        return "", err
    }
    return route.CallTool(ctx, llm.ToolCall{Input: args})
}
```

`ontapServerID` is the configured `mcp_servers[].name` (or
`mcpclient.ServerConfig.Name`), not the capability ID. Keep the route from
schema lookup through invocation: if the target is replaced, the call fails
and the workflow can refresh its schema and start again. Like direct
`Router.CallTool`, this is a low-level API; the host applies its own
authorization. Before enabling E-Series writes in a host deployment, bind the
existing ONTAP provisioning paths explicitly and verify them with both write
catalogs loaded. This change does not enable writes or change any defaults.

## Configuration

See [config.example.yaml](config.example.yaml) for a complete, commented example.
Environment variables are expanded in the config file (e.g. `$ANTHROPIC_API_KEY`).

Top-level config blocks:

| Block | Purpose |
|-------|---------|
| `llm` | Provider, endpoint, API key, model |
| `mcp_servers` | MCP servers to connect to (name, url, capability, optional labels/headers/`read_only_tools`/`forward_headers`) |
| `mcp_discovery` | Dynamic MCP discovery (`static` default, or `docker`) |
| `capabilities.defaults` | Initial `off`/`ask`/`allow` state per capability |
| `interests.dirs` | Directories of interest `.md` files to load |
| `product` | System-prompt identity: `name`, `description`, `guidelines` |
| `server.addr` | Listen address (default `:8090`) |
| `ui.enabled` | Hint for hosts that bundle a UI dist via `Server.ServeUI` (not bundled by the standalone binary) |
| `tool_routing` | High-tool-count supervisor: `mode`, `max_tools`, `always_on`, `group_expand_threshold` |

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| POST | `/chat/message` | Send a message, receive an SSE event stream |
| DELETE | `/chat/session` | Clear session history |
| GET | `/chat/capabilities` | List capabilities and tool counts (`?mode=read-write` for write budget) |
| POST | `/chat/capabilities` | Update capability states |
| POST | `/chat/approve` | Approve a pending ask-mode tool call |
| POST | `/chat/deny` | Deny a pending ask-mode tool call |
| GET | `/chat/approval-receipts` | Recover negotiated decisions for an existing session |
| POST | `/chat/stop` | Cancel an in-progress chat |
| GET | `/health` | Health check |

`POST /chat/message` returns `text/event-stream`. Event names include `message`,
`tool_call`, `tool_result` (including `tool_error` payloads),
`tool_approval_required`, `canvas_open`, `open_nav` (opt-in via the
`open_nav_view` ExtraTool), `error`, and `done`.
Tool events retain the existing fields; when present, `tool_call_id` correlates
the approval, execution and result, and `server_id` identifies the configured
MCP server. Existing clients retain the `approval_id` endpoint contract.
Clients opting in to `receipts-v1` receive structured confirmation metadata
and an `approval_decision` event distinct from the tool result. See
[Tool confirmation and decision receipts](docs/approval-receipts.md) for the
wire contract, compatibility matrix, and optional Go integration.

The request body accepts an optional `canvas_tabs` array of `CanvasTabSummary`
(identity + optional `status` / `key_properties` / `digest`) so the assistant
stays aware of on-screen content.
The body is capped at 1 MiB (`413` when exceeded) and `canvas_tabs` at 64
entries, with per-field length limits and a 128 KiB budget for all canvas text
in one request (`400` when exceeded) — far above what a real canvas holds,
since the chat component keeps at most 5 tabs open.

## Docker

```bash
docker build -t chat-service .
docker run -p 8090:8090 -v ./config.yaml:/etc/chat-service/config.yaml chat-service
```

## Architecture

Go packages are top-level (module `github.com/ebarron/netapp-chat-service`):

```
cmd/chat-service/   Standalone entrypoint (config → ChatDeps → server)
agent/              Agentic tool-use loop, system prompt, tool routing, canvas interceptor
capability/         Capability state model (off/ask/allow) + tool-routing group registry
config/             YAML configuration loading and validation
eval/               Routing-eval harness (offline, opt-in)
interest/           Interest types, catalog, get/save/delete tools, example interests
llm/                LLM provider abstraction (OpenAI, Anthropic, Bedrock, custom)
mcpclient/          MCP server connections and tool routing
render/             Generic object-detail render toolkit (Go structs + fence marshalers)
server/             HTTP server, SSE chat handlers, ask-mode, embedding entrypoint
session/            In-memory conversation sessions
packages/chat-component/   Embeddable React chat UI (@edjbarron/netapp-chat-component)
```

## Documentation

- [docs/chatbot-architecture.md](docs/chatbot-architecture.md) — full architecture:
  agent loop, prompt, tool routing, interests, rendering, capabilities, security.
- [docs/agentic-forward-seams.md](docs/agentic-forward-seams.md) — opt-in seams
  for a docked assistant + canvas workspace: docked mode (C1), host content
  portal slot (C2–C4), canvas context provider incl. `digest` (C5), and the
  open-nav-view / navigation-by-prompt seam (C6).
