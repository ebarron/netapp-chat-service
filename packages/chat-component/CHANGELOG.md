# Changelog

All notable changes to `@edjbarron/netapp-chat-component` are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the package adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.7.0] - 2026-12-15

### Added
- Confirmation dialogs can show the resolved action and target or warn that
  an unidentified action may be destructive. Cancel receives initial focus;
  Escape and outside clicks no longer make a decision.
- With a compatible backend, the transcript displays server-confirmed
  approvals and denials separately from tool results. The UI can reconcile a
  lost decision response without recording the same receipt twice.
- `historyStorageKey` on `ChatPanel`, `ChatAppShell`, and `useChatPanel` opts
  into restoring recent messages and receipts on reload in the same tab.

### Compatibility
- Legacy backends still support approve and deny without receipts. Hosts
  that omit `historyStorageKey` retain the existing reload behavior.

## [0.6.2] - 2026-12-14

### Compatibility
- Rebuilt for chat-service v0.4.0 with no component source or API changes.
  The backend can add `server_id` and `tool_call_id` to tool events without
  changing the existing SSE fields used by the component.

## [0.6.1] - 2026-11-03

### Added
- Successful terminal Canvas events can carry renderer-owned, bounded
  plain-text handoff metadata. The transcript displays the exact heading and
  action label without model prose or another provider call.
- Handoff actions reveal the existing destination in wide or mobile layouts,
  select its existing tab, and focus the first relevant control. Read-only
  results fall back to focusing the destination panel.
- Readiness is announced through a polite live region. Replayed updates reuse
  one transcript item per destination, while close/non-handoff events remove
  stale items.

### Compatibility
- Handoffs are absent by default. Existing consumers and unclassified Canvas
  events retain their prior behavior.
- Metadata is rendered as plain text only and is accepted only on validated
  terminal events with `form` or `results` classification.

## [0.6.0] - 2026-11-03

### Added
- `queueInteractiveSubmissions` on `ChatPanel` and `ChatAppShell` enables an
  opt-in one-slot queue for Canvas action forms and host panel extensions.
  Actions clicked during an active SSE turn capture an immutable message
  snapshot and dispatch exactly once after that request settles and its stream
  closes; successful `done` processing commits the session before dispatch.
- Interactive renderers receive an `idle`, `queued`, or `continuing` submission
  state. Built-in action forms display queued progress and reject duplicate
  clicks while preserving their existing read-only and validation gates.

### Compatibility
- Queueing defaults off. Ordinary typed chat and hosts that omit the new prop
  retain the existing drop-while-streaming behavior.
- Queued work is discarded on Stop, unmount, or conversation clear, never
  overlaps a same-session turn, and proceeds after a failed prior request.

## [0.5.0] - 2026-10-27

### Added
- A generic, opt-in `ChatRenderExtensionProvider` and immutable
  `createPanelExtensionRegistry` let hosts register build-time panel renderers by
  exact `kind` + integer `schemaVersion`.
- Built-in callouts can carry optional fallback-first
  `extension: { kind, schemaVersion, data }` metadata. Every registration must
  normalize/validate opaque data before rendering; renderers receive only the
  normalized value plus `readOnly` and the existing controlled message action.

### Security
- Missing providers or registrations, version mismatch, malformed/rejected
  data, normalizer errors, and renderer exceptions all render the validated
  built-in fallback. Per-extension error boundaries isolate host renderers.
- Extension metadata is never passed to the Markdown fallback renderer. The
  protocol adds no raw HTML, remote module loading, or server-supplied code.
  Existing panels, chart types, strict streamed-canvas validation, and 0.4.x
  fallback rendering remain compatible.

## [0.4.4] - 2026-10-27

### Added
- `action-form` select options can now declare `dependsOn` constraints on
  earlier fields. The renderer filters those options as upstream values change,
  clears invalid downstream selections, and supports `autoSelect` for
  recommendation-first cascades such as cluster → SVM → aggregate. Existing
  string options remain fully backward compatible.

## [0.4.3] - 2026-09-12

### Fixed
- **Malformed streamed canvases can no longer replace valid UI state or crash a
  renderer.** `canvas_open` content is now strictly validated and normalized
  before state updates. A later invalid payload for an existing tab is rejected,
  preserving the last valid dashboard; partial SSE frames are also rejected.
  Diagnostics contain only stable reason codes and schema paths, never payload
  values, titles, tab IDs, or tool parameters.
- Dashboard, chart, and object-detail parsing now normalizes collection fields,
  and collection-based renderers retain local array guards as defense in depth.
  `action-button.buttons` remains required by the producer contract: strict
  canvas ingestion rejects an omitted/non-array value, while defensive rendering
  treats it as `[]` so externally supplied malformed data cannot throw.
- Exact optional collections currently include chart `annotations` and select
  field `options`; absent values normalize to empty arrays. Existing dashboards
  with no actions remain valid (omit the action-button panel or use
  `"buttons":[]`).

## [0.4.2] - 2026-08-08

### Fixed
- **`<ChatPanel fullPage>` scrolls again; the composer stays pinned.** The
  `.fullPageBody` rule was accidentally dropped from `ChatPanel.module.css` in
  `0.4.0` (the mobile-layout block was pasted over it; its surviving
  `display/flex-direction` lines were absorbed into `.mobileBottomTab`), and
  `0.4.1` did not touch the CSS. CSS modules return `undefined` for a missing
  key without erroring, so React omitted the class and the wrapper rendered
  unstyled — an unstyled flex item keeps `min-height: auto` and cannot shrink
  below its content, which broke the full-page height chain: the transcript
  (`.messages { flex: 1; overflow-y: auto }`) stopped scrolling and a long
  response pushed the composer past the `100vh` boundary where `overflow: hidden`
  clipped it. Restored the rule (`flex: 1; min-height: 0; display: flex;
  flex-direction: column`) verbatim; `.mobileBottomTab` is left as-is. The
  `docked` and `drawer` variants were never affected (`.dockedBody` still exists;
  the drawer sets the same constraint inline). Adds a regression test that guards
  the `.fullPageBody` rule in the stylesheet source (the DOM-only variant test
  missed it, and Vitest's identity-proxy CSS-module resolution cannot catch a
  missing rule).

## [0.4.1] - 2026-07-28

### Fixed
- **`ChatAppShell` tracks `navMode` changes without a remount.** Previously the
  nav-open state was derived from `navMode` only at mount, so a host that flipped
  `navMode` (`overlay`↔`docked`) at runtime had to force a full remount (changing
  React `key`) to get the nav chrome to match — which destroyed all client-side
  state living inside the shell (chat `messages`, `sessionId`, and every open
  canvas / host-portal tab). The shell now (a) auto-re-syncs nav-open on an actual
  `navMode` transition (open for `docked`, closed for `overlay`), firing only on a
  real change so a user's manual collapse/expand within a mode is never stomped,
  and (b) renders the overlay and docked desktop layouts from **one structure** so
  the assistant + reserved-nav portal keep a stable tree position — React
  preserves the `ChatPanel` instance across the layout switch. Hosts can now drop
  the remount `key` and change `navMode` as a normal live prop.

### Added
- **Controlled nav-open API.** Optional `navOpen?: boolean` +
  `onNavOpenChange?: (open: boolean) => void` on `ChatAppShell`. When `navOpen` is
  supplied the host owns the open/closed state (and the auto-sync in the fix above
  is bypassed); when omitted the shell manages it internally as before plus the
  new `navMode` auto-sync. Fully backward compatible.

> Note: to keep the assistant mounted across a `navMode` switch, the desktop
> **overlay** body now shares the docked layout's wrapper (an extra flex
> `row`/column nesting around the assistant). Visual result is unchanged; only the
> intermediate DOM nesting differs from `0.4.0`.

## [0.4.0] - 2026-07-28

Opt-in mobile layout for `ChatAppShell`. Component-only — no engine, `/chat/*`,
or binary changes. With none of the new props supplied, behavior is
**byte-for-byte `0.3.1`** (including today's remove-the-canvas-when-narrow gate
and the engine inline-canvas-in-chat fallback). See
[docs/mobile-layout.md](https://github.com/ebarron/netapp-chat-service/blob/main/docs/mobile-layout.md).

### Added
- **`mobileLayout` mode.** Opt-in single-column layout below a configurable
  breakpoint (`mobileBreakpoint`, default `1024`). Keeps the host-portal canvas
  mount **mounted at all widths** (hide inactive region via CSS — never
  unmount), forces burger→overlay nav, and switches Page ↔ Assistant via a
  2-item **"Page · Assistant" bottom-tab bar** (or `'toggle'`). Default region
  is `'canvas'` (`mobileDefaultRegion`). Controlled/uncontrolled
  `mobileRegion` / `defaultMobileRegion` / `onMobileRegionChange` plus
  `persistMobileRegionKey` mirror the C8b collapse convention.
- **Reactive breakpoint** (only when `mobileLayout` is on) via an internal
  `useViewportWide` `matchMedia`/resize hook. SSR-safe: defaults wide when
  `window`/`matchMedia` is unavailable. The legacy one-shot `innerWidth < 1024`
  gate is **left unchanged** for non-adopters.
- Minimal responsive pass on assistant header controls (wrapping) so the
  full-width mobile assistant is usable standalone.

## [0.3.1] - 2026-07-24

### Fixed
- **Ordinary fenced code blocks render as real code boxes.** `MessageBubble`'s
  markdown `code` handler previously stripped `<pre>` and fell through to inline
  `<code>` for every fence that wasn't a dashboard/object-detail/chart/JSON
  auto-detect, which collapsed newlines in CLI/how-to content (e.g. ` ```bash `).
  Non-special fences (and any multi-line code) now render via a new `CodeBlock`
  (Mantine `Code` block + `CopyButton`). Special-case chart/dashboard/JSON
  handling and the `pre` pass-through are unchanged.

## [0.3.0] - 2026-07-24

Docked/full-page shell layout polish. Component-only — no engine, `/chat/*`, or
binary changes. See
[docs/agentic-forward-layout-modes.md](https://github.com/ebarron/netapp-chat-service/blob/main/docs/agentic-forward-layout-modes.md).

### Changed
- **Optional assistant header title (no default).** `ChatPanel` / `ChatAppShell`
  `title` no longer defaults to `"AI Assistant"`. In the docked and full-page
  variants the `fullPageHeader` bar (icon + title + optional subtitle) renders
  **only** when `title` and/or `subtitle` is provided; when neither is set the
  assistant+canvas region fills the full height with nothing spanning above the
  canvas. Drawer variant omits the title/icon group when unset but keeps the
  close button. Hosts that relied on the implicit default must pass `title`
  explicitly.

### Added
- **`hideSingleTab`.** Opt-in boolean (default `false`) on `CanvasPanel`,
  `ChatPanel`, and `ChatAppShell`. When true, the canvas tab strip (`Tabs.List`)
  is hidden while exactly one tab is open — the tab's panel content still
  renders — and shown again once there are two or more tabs. Omitting the prop
  preserves today's always-visible strip.

## [0.2.2] - 2026-07-23

Agentic-forward layout modes (C7–C8). All additive and **opt-in**: with none of
the new props used, `ChatAppShell` renders byte-for-byte as `0.2.1`. Component-only
— no engine, `/chat/*`, or binary changes. See
[docs/agentic-forward-layout-modes.md](https://github.com/ebarron/netapp-chat-service/blob/main/docs/agentic-forward-layout-modes.md).

### Added
- **Docked navigation (C7).** `ChatAppShell` gains `navMode?: 'overlay' | 'docked'`
  (default `'overlay'`) and `navDockedWidth?: number` (default = `navOverlayWidth`,
  260). In `'docked'`, `renderNavMenu` renders as a persistent left column and no
  `Drawer` is mounted; the header hamburger's `toggleNav` collapses/expands the
  column and `navOpened` reflects its expanded/collapsed state. The
  `ChatAppShellHeaderApi` is unchanged, and in docked mode `openNav` no longer
  force-closes the column.
- **Assistant placement (C8a).** `assistantPlacement?: 'start' | 'end'`
  (default `'start'`) flips the assistant↔canvas flex order. Width, min/max,
  resize, and persistence are placement-agnostic; the drag separator inverts its
  direction so it stays natural on either side.
- **Collapsible assistant (C8b).** `assistantCollapsed` (controlled),
  `defaultAssistantCollapsed` (uncontrolled), `onAssistantCollapsedChange`, and
  `persistAssistantCollapsedKey`. Collapsing hides the assistant column via CSS
  (it does **not** unmount `ChatPanel`, so conversation, mode, and in-flight
  streams are preserved) and shows a focusable reveal rail
  (`aria-label="Show assistant"`, `aria-expanded={false}`) on the assistant's
  side; expanded mode shows a "Hide assistant" affordance.

## [0.2.1] - 2026-07-22

### Added
- **`ChatAppShell` / docked split sizing.** Opt-in props to control the assistant/canvas
  column split in the docked shell: `assistantWidth`, `defaultAssistantWidth`,
  `assistantMinWidth` (default `320`), `assistantMaxWidth`, `resizableAssistant`,
  `onAssistantWidthChange`, and `persistAssistantWidthKey`. Width is applied via
  the `--chat-assistant-width` CSS custom property; the canvas takes the remainder
  (`flex: 1 1 auto`). When `resizableAssistant` is true, a focusable vertical
  separator supports pointer drag, arrow-key nudging (±16px, Shift for ±64px),
  and double-click reset. `onAssistantWidthChange` receives the clamped pixel
  width during resize and again on release. All additive: omitting the new props
  preserves the legacy fixed `40%` / `60%` split with no handle.
- Hosts may also set the inherited `--chat-assistant-width` custom property
  directly, avoiding overrides against generated CSS-module class names.

## [0.1.20] - 2026-07-20

Agentic-forward UI seams (C1, C2–C4, C5, C6). All additive and **opt-in**: with
none of the new APIs used, the component behaves byte-for-byte as 0.1.18. See
[docs/agentic-forward-seams.md](https://github.com/ebarron/netapp-chat-service/blob/main/docs/agentic-forward-seams.md).

### Added
- **`<ChatPanel variant="docked">` (C1).** A persistent, full-height layout
  (assistant + canvas) that fills its parent, for a full-width-header shell. The
  default `variant="drawer"` is today's slide-over, unchanged. In docked mode the
  panel is always present (not gated by `opened`).
- **Host content in a canvas tab via portal (C2–C4).** A new imperative
  `ChatPanelHandle` (via `ref`) exposes `openHostCanvasTab` / `updateHostCanvasTab`
  / `setCanvasTabSummary` / `closeCanvasTab` / `focusCanvasTab`. The component
  renders an empty mount node for a host tab and reports it via the new
  `onHostTabPortal(tabId, el)` prop; the host portals its own React tree in. The
  component never imports host pages. Host tabs support a reserved,
  **eviction-exempt-but-user-closable** tab via `evictable: false` (e.g. the
  single reused `nav` tab); the canvas still hides at zero tabs.
- **Canvas context provider (C5).** A per-tab `CanvasTabSummary`
  (`kind`/`name`/`qualifier`/`status`/`key_properties` plus a new free-text
  `digest`) can be attached to any canvas tab; it is forwarded in the existing
  `canvas_tabs` field of `/chat/message`. Empty fields are omitted cleanly.
  Legacy declarative tabs keep their exact prior wire shape.
- **Open-nav handling (C6).** The new `open_nav` SSE event is parsed and surfaced
  to the new `onOpenNav(destination)` prop; with no handler it is a safe no-op.
- New exported types: `CanvasTabSummary`, `HostCanvasTabInput`, `ChatPanelHandle`,
  `CanvasEventInfo`.

## [0.1.18] - 2026-07-18

### Fixed
- **Fence-fragmented dashboards/charts now render correctly.** When an LLM
  emitted a large `dashboard`/`chart` object with an interior ` ```json ` fence
  wrapped around its `rows`/`data` array, the object was split across the
  fence: the skeleton showed as raw JSON text and the fragmented rows rendered
  as stray standalone cards, so no panel appeared. `wrapInlineChartJson` now
  runs a fence-aware reassembly pre-pass (`reassembleFencedJson`) that stitches
  such an object back together — but only when the fence-stripped text actually
  parses as JSON and classifies as structured, so ordinary prose and legitimate
  code blocks are untouched. As defense-in-depth, the bare-JSON scanner no
  longer wraps the nested child objects (table rows, series points) of an
  unbalanced chart/dashboard fragment as separate cards; it emits the remainder
  verbatim instead.

### Added
- `<ChatPanel>` gains an optional `onCanvasEvent` callback, fired whenever a
  canvas tab opens/updates or closes (`{ action: 'open' | 'close', tabId, title,
  kind }`). Lets a host react to a specific canvas — e.g. refresh a page when a
  matching canvas changes — instead of polling on every turn.
- A canvas payload whose `content.close` is truthy now **closes** the matching
  canvas tab (by `tab_id`) instead of opening one, and is reported via
  `onCanvasEvent` with `action: 'close'`. A bespoke render tool can use this to
  tear down a tab after its underlying object is deleted, in the same
  re-render-after-action flow it already uses.

## [0.1.16] - 2026-06-15

### Fixed
- Canvas renderers now **remount when a tab's content is replaced** (keyed by
  the serialized content). This resets transient form state on an in-place
  re-render: `action-form` text inputs return to their defaults instead of
  retaining the previous render's typed text, and index-keyed panel reuse can no
  longer bleed one form's input into another (e.g. a clone form's text leaking
  into an edit form after the canvas re-renders). Re-rendering with identical
  content does not remount.

## [0.1.15] - 2026-06-15

### Added
- `<ChatPanel>` gains three optional props for **host-driven prompt injection**,
  letting an embedding app open the panel and auto-send a prompt (e.g. an
  "Explain this" button elsewhere in the product):
  - `pendingPrompt?: string` — a prompt to auto-send once when the panel is
    `opened` and idle; sent as a normal user message exactly once.
  - `onPromptConsumed?: () => void` — called after the pending prompt is sent so
    the host can clear its own state.
  - `onBusyChange?: (busy: boolean) => void` — surfaces the assistant's streaming
    state so the host can disable its trigger control while a turn is in flight.
  All three are optional and additive; existing embeds are unaffected. The
  injected prompt is subject to the same mode and action-approval gating as any
  typed message. See `docs/host-prompt-injection.md`.

## [0.1.13] - 2026-05-13

### Changed
- `ActionFormBlock` now renders checkbox/switch fields inline with text and select inputs in the same responsive grid (was: switches forced onto their own row). Reclaims another row of vertical space in the canvas.

## [0.1.12] - 2026-05-13

### Changed
- `ActionFormBlock` now lays out input fields in up to 3 columns on `sm`+ viewports (was capped at 2). Reclaims vertical space in dense provisioning forms while still collapsing to 2/1 columns at `xs`/`base`.

## [0.1.8] - 2026-04-25

### Added
- `<ChatPanel>` now surfaces `capabilityError` (e.g. tool-budget rejection from `setMode` or a `POST /chat/capabilities` 409) as a dismissible red `Alert` immediately below the mode toggle, in addition to passing it down to `CapabilityControls`. Previously the error was only visible inside the capabilities popover, so users hit by the `setMode` budget block had no visible feedback in the main panel.

### Changed
- Clarified the read-write budget-block error message: `"Cannot switch to read-write: N tools would be sent (max 128). Open Capabilities and disable an MCP to free up budget."` (was `"Switching to read-write would enable N tools (max 128). Disable an MCP capability before switching mode."`).

## [0.1.7] - 2026-04-25

### Added
- New optional `defaultMode` prop on `<ChatPanel>` (and matching `useChatPanel({ defaultMode })` option) for setting the initial chat mode (`'read-only'` or `'read-write'`). Users can still toggle at runtime via the existing ModeToggle UI.

### Changed
- **Default initial mode is now `'read-write'`** (was `'read-only'`). This restores backward compatibility with deployments whose MCP servers don't yet emit `ToolAnnotations` — in `'read-only'` mode the backend filters out unannotated tools, which can result in zero tools reaching the LLM. Consumers who want the previous behavior can pass `<ChatPanel defaultMode="read-only" />`.

## [0.1.6] - 2026-04-25

### Fixed
- **`sendMessage` now honors `headers` and `credentials` configured via `createChatAPI`.** Previously the streaming `POST /chat/message` request hand-rolled its own `fetch()` and silently dropped any custom headers (e.g. `Authorization: Bearer ...`, `X-Tenant`) and forced `credentials: 'include'`. Auth-gated and multi-tenant deployments could not use `<ChatPanel>` out of the box — `GET` requests authenticated, but every message send returned 401/403. Reported externally; see commit `c584782`.

### Added
- New `ChatAPI.stream(path, body, signal?): Promise<Response>` method. The default `createChatAPI` implementation routes the streaming POST through this method using the same configured `headers`/`credentials` as `get`/`post`/`delete`.

### Breaking (type-only, pre-1.0)
- Custom implementations of the `ChatAPI` interface must add a `stream()` method. Consumers using `createChatAPI` are unaffected.

## [0.1.5] - 2026-04-24

### Added
- Bookmark prompts with MCP-aware filtering: capability-gated prompt suggestions surfaced in `ChatPanel` based on which MCP tools are currently allowed.

## [0.1.4] - 2026-04-22

### Changed
- Widened Mantine peer dependency ranges from `^8.0.0` to `^8.0.0 || ^9.0.0` (`@mantine/core`, `@mantine/charts`, `@mantine/hooks`) so consumers on Mantine 9 can install without `ERESOLVE` errors. No code changes — Mantine 9 is API-compatible for the components used.

## [0.1.3] - 2026-04-22

### Fixed
- `ResourceTableBlock` object-column fix (republish of the 0.1.2 fix; see commit `bb69bdd`).

## [0.1.2] - 2026-04-22

### Added
- First release published via GitHub Actions using npm trusted publisher (OIDC).

### Fixed
- `ResourceTableBlock`: tolerate object-shaped column entries from LLM output (`{key, label}`, `{name}`, `{field}`, `{header}`, `{title}`, `{id}` are all normalized; previously a non-string column could crash React rendering).

## [0.1.0] - 2026-04-22
8]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.8
[0.1.
### Added
- Initial public release of the React chat UI component for the [`netapp-chat-service`](https://github.com/ebarron/netapp-chat-service) backend.
- Components: `ChatPanel`, `CanvasPanel`, `ModeToggle`, `CapabilityControls`, `ActionConfirmation`, `ToolStatusCard`.
- Charts: `ChartBlock`, `DashboardBlock`, `ObjectDetailBlock`, `AutoJsonBlock`.
- Hook: `useChatPanel`.
- API: `createChatAPI`, `ChatAPIProvider`, `useChatAPI`.

[0.1.7]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.7
[0.1.6]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.6
[0.1.5]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.5
[0.1.4]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.4
[0.1.3]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.3
[0.1.2]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.2
[0.1.0]: https://github.com/ebarron/netapp-chat-service/releases/tag/chat-component-v0.1.0
