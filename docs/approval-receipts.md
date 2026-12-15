# Tool confirmation and decision receipts

The approval dialog describes the operation and target when a host can identify
them from the bound MCP tool and its arguments. For example, a destructive
`modify_volume` call may show **Delete volume fixture-volume-1 on fixture-array-1** and a
**Delete volume** button. An unfamiliar tool marked with `DestructiveHint`
instead shows a potential-destructiveness warning; it is not assumed to be a
delete. Cancel gets initial focus. Opening the dialog, clicking outside it, or
pressing Escape does not approve or deny anything.

The user's decision is recorded separately from execution. **Approval recorded**
means consent was accepted by the server, not that the tool ran or succeeded.
**Denial recorded** means the proposed call was declined. Neither the hint nor
the describer changes what Off, Ask, Ask-on-write, Allow, read-only, or
read-write modes do. In particular, Allow does not prompt just because a tool
has a destructive hint.

## HTTP and SSE

- Opt in by sending `"approval_protocol":"receipts-v1"` on `POST /chat/message`.
  The existing `tool_approval_required` event echoes that marker when negotiated
  and adds `session_id`, `original_tool`, and optional `details` (`action`,
  `target`, `destructive_hint`). It carries the exact `tool_call_id` and the
  configured `server_id` where available. `tool`, `params`, `description`,
  `capability`, and `approval_id` retain their existing meaning. Do not infer the
  server from the spelling of `tool`.
- For a negotiated proposal, send `approval_id`, `session_id`, `tool_call_id`,
  and `approval_protocol` to `POST /chat/approve` or `/chat/deny`. A matching
  decision returns `200` with the old `message` and a `receipt`; retries for the
  same decision return the same receipt. A conflicting decision returns `409`
  with the original receipt. A mismatch, expired request with no recorded
  decision, or missing/evicted receipt returns `404`. The original request
  cannot be executed again by retrying a decision.
- The stream emits `approval_decision` with the marker and the same `receipt`
  before that call's execution events. The receipt contains `approval_id`,
  `tool_call_id`, `session_id`, `server_id` (if known), `capability`, `tool`
  (original name), optional display `details`, `decision` (`approved` or
  `denied`), UTC `decided_at`, and optional authenticated `actor`. It contains no
  raw arguments. Independent `tool_call` and `tool_result` messages still
  report actual execution and are associated with the bound server/call tuple.
- `GET /chat/approval-receipts?session_id=…` (no-store) returns the marker and a
  chronological `receipts` array. Use it to reconcile a lost decision response
  or restore an existing transcript. Merge by `approval_id`, not tool name.
  The newest 128 receipts are kept in the in-memory session, independently of
  the model history window. Clear session and process restart remove this
  server-side history. An expired or stopped prompt with no accepted decision
  does not create a receipt. This is not a durable audit log.
- For a legacy proposal with no echoed marker, send just `approval_id`. The
  existing `{"message":"approved"}` / `{"message":"denied"}` success response,
  repeat `404`, and SSE event names/fields are unchanged. No receipt is
  synthesized. A negotiated proposal requires negotiated decision fields.

Browsers can retry a failed submission or use Cancel to explicitly deny.
**Stop this turn** stops waiting and cancels the stream; it does not claim
denial or undo a decision the server already accepted. A transport timeout is
not evidence of acceptance or denial. Clients should use an authoritative
receipt from the POST, SSE, or lookup and not infer from a tool result.

`ChatPanel`, `ChatAppShell`, and `useChatPanel` accept an optional
`historyStorageKey`. Use a stable key scoped to the signed-in user and API and
remount the component when switching accounts. It restores the recent visible
text and receipts in the same browser tab over a reload and merges any missing
server receipts. Pending requests, raw tool parameters, tool traces, and live
Canvas state are not restored. Without the option, the stock transcript still
resets on reload as before. Hosts with a separate transcript store can persist
and reconcile their receipts using the endpoint above; a receipt already copied
into a host transcript may outlive the backend's in-memory window.

## Optional Go embedding

An existing `server.New(deps)`, `RunChat`, `RunChatWithOptions`,
`agent.WithApprovalFunc`, or `agent.WithServerApprovalFunc` caller does not need
a code or configuration change. HTTP negotiation works without host callbacks;
missing display metadata and missing actors are omitted. An HTTP embedder may
opt in to precise labels and authenticated actors:

```go
srv := server.NewWithOptions(deps,
    server.WithApprovalDescriber(func(_ context.Context, req agent.ApprovalRequest) (string, string) {
        if req.ServerID != "eseries" || req.OriginalName != "modify_volume" {
            return "", ""
        }
        // Match the exact schema of this configured server. Do not guess
        // operations or copy credentials, arbitrary JSON, or model prose.
        var args struct{ Operation, Volume, Array string }
        if json.Unmarshal(req.Call.Input, &args) != nil || args.Volume == "" || args.Array == "" {
            return "", ""
        }
        switch args.Operation {
        case "delete":
            return "Delete volume", args.Volume + " on " + args.Array
        case "update":
            return "Update volume", args.Volume + " on " + args.Array
        default:
            return "", ""
        }
    }),
    server.WithApprovalActor(func(r *http.Request) string {
        return verifiedPrincipalFromMiddleware(r.Context()) // host-defined
    }),
)
```

Resolve the actor from trusted authentication on the **decision** request,
not the session opener, model, or a request-provided actor field or header.
The host is responsible for authenticating and authorizing session access on
the stream, control endpoints, and receipt lookup. If mounting individual
handlers or allowlisting paths in a proxy, expose `Server.GetChatApprovalReceipts`
for reload/recovery. The standard `Server.Handler()` already serves it.

Custom Go transports can use `server.RunChatWithApproval` and pass
`server.ApprovalIntegration{Describe: describe, Decide: decide}`. `Decide`
receives the exact `ApprovalProposal` and should wait for an explicit decision,
honoring the context. Return `server.ApprovalResolution{Decision:
session.ApprovalApproved /* or ApprovalDenied */, Actor: verifiedActor}` or
an empty resolution if no decision was made. This route uses the supplied
emitter and session manager; it does not depend on the HTTP decision endpoints.
Agent-only hosts can use `agent.WithBoundApprovalFunc` to receive the bound
data and run their own transport. The bound callback, when configured, takes
precedence over the server-aware callback, which takes precedence over the
legacy callback.

## Local compatibility matrix

- Released component **0.6.1** (actual npm artifact) + new HTTP server: the old
  dialog and decision endpoints work without negotiation.
- New component + released server **v0.4.0** (source at `11b4895` in a detached
  worktree): explicit approve/deny remain usable, without fabricated receipts.
- New component + new HTTP server: structured confirmation, server receipts,
  recovery, and a distinct tool execution result.
- Go embedding: legacy and server-aware approval callbacks, qualified routes,
  and the optional bound proposal/decision integration.

The browser matrix uses a local fake provider and isolated MCP server. The
fixture can report execution failure after consent, without contacting any
upstream MCP or storage endpoint. Use these commands from the repository root:

```sh
repo="$PWD"
prefix=/tmp/netapp-approval-browser
git worktree add --detach /tmp/netapp-approval-v040 v0.4.0
npm install --prefix "$prefix" --no-audit --no-fund playwright@1.66.0 @edjbarron/netapp-chat-component@0.6.1
"$prefix/node_modules/.bin/playwright" install chromium
go build -o "$prefix/backend-current" ./internal/approvalfixture
(cd /tmp/netapp-approval-v040 && go build -o "$prefix/backend-v040" \
  "$repo/internal/approvalfixture/main.go" "$repo/internal/approvalfixture/released.go")
(cd packages/chat-component && npm ci && npm run build && node --test browser/approvals.mjs)
go test ./...
go test -race ./agent ./server ./session ./mcpclient -run 'Approval|Capability|Qualified|ReadOnly|Session|Stop|Bound|Legacy'
```

The browser script accepts `APPROVAL_BROWSER_PREFIX` and `APPROVAL_CHROMIUM`
to select an alternate test prefix or an already-installed Chromium binary.
