// Package mcpclient manages connections to MCP servers and routes tool calls.
// It wraps the official MCP Go SDK's client session, adding tool caching,
// connection lifecycle management, and conversion to/from the llm package types.
//
// Design ref: docs/chatbot-design-spec.md §5.4
package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ebarron/netapp-chat-service/llm"
)

// headerRoundTripper wraps an http.RoundTripper to inject extra headers.
//
// Static headers (from ServerConfig.Headers) are applied to every request.
// In addition, when forward is non-empty, any header named in forward that is
// present on the current request's context (placed there via
// WithForwardedHeaders at the HTTP boundary) is relayed onto the outbound
// request. Forwarded values are resolved per-request, so a single shared MCP
// session safely carries different values on consecutive tool calls. Values
// are opaque and never logged.
type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string // static, from cfg.Headers
	forward []string          // allowlist of inbound header names to relay
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	if len(h.forward) > 0 {
		if fwd := forwardedHeadersFrom(req.Context()); len(fwd) > 0 {
			for _, name := range h.forward {
				if v, ok := fwd[http.CanonicalHeaderKey(name)]; ok {
					req.Header.Set(name, v) // per-request value wins
				}
			}
		}
	}
	return h.base.RoundTrip(req)
}

// ServerConfig describes how to connect to a single MCP server.
type ServerConfig struct {
	Name     string            `yaml:"name" json:"name"`         // configured server ID, e.g. "ontap-mcp"
	Endpoint string            `yaml:"endpoint" json:"endpoint"` // e.g. "http://localhost:8082"
	Headers  map[string]string `yaml:"headers" json:"headers"`   // extra HTTP headers (e.g. auth tokens)
	// ReadOnlyTools is an allowlist of tool names that should be treated as
	// read-only for filtering, overriding/supplementing MCP annotations. Use
	// this for MCPs we don't control (e.g. Grafana, third-party) that don't
	// publish ToolAnnotations.ReadOnlyHint.
	ReadOnlyTools []string `yaml:"read_only_tools" json:"read_only_tools,omitempty"`
	// ForwardHeaders is an allowlist of inbound HTTP header names to relay from
	// the current chat request onto outbound requests to this server. Values
	// are opaque to this service; the host application defines and interprets
	// them. Empty means no per-request forwarding (default).
	ForwardHeaders []string `yaml:"forward_headers" json:"forward_headers,omitempty"`
}

// Router manages connections to multiple MCP servers. It discovers tools from
// each server, provides a merged tool list, and routes tool calls to the
// correct server.
type Router struct {
	mu             sync.RWMutex
	servers        map[string]*serverConn // keyed by ServerConfig.Name
	nextGeneration uint64
	targets        map[toolKey]toolTarget
	toolNames      map[string]toolKey
	owners         map[string][]toolKey
	advertised     []advertisedTool
	issuedIDs      map[string]toolKey // lifetime reservations; empty key = quarantined
	logger         *slog.Logger
}

// serverConn holds a live MCP client session plus its tool cache.
type serverConn struct {
	cfg        ServerConfig
	session    *mcp.ClientSession
	tools      []*mcp.Tool
	generation uint64
}

// NewRouter creates a Router. It does not connect immediately -- call Connect
// to establish sessions.
func NewRouter(logger *slog.Logger) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	return &Router{
		servers:   make(map[string]*serverConn),
		issuedIDs: make(map[string]toolKey),
		logger:    logger,
	}
}

// Connect establishes a session with the given MCP server and discovers its
// tools. If the server is already connected, it reconnects.
func (r *Router) Connect(ctx context.Context, cfg ServerConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextGeneration++
	return r.connectLocked(ctx, cloneServerConfig(cfg), r.nextGeneration)
}

func (r *Router) connectLocked(ctx context.Context, cfg ServerConfig, generation uint64) error {
	defer r.rebuildToolIndex()
	// Close existing connection if any.
	if existing, ok := r.servers[cfg.Name]; ok {
		if existing.session != nil {
			_ = existing.session.Close()
		}
		delete(r.servers, cfg.Name)
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "netapp-chat-service",
		Version: "1.0.0",
	}, nil)

	// Build a custom http.Client that injects static auth headers and/or relays
	// per-request forwarded headers if either is configured.
	var httpClient *http.Client
	if len(cfg.Headers) > 0 || len(cfg.ForwardHeaders) > 0 {
		httpClient = &http.Client{
			Transport: &headerRoundTripper{
				base:    http.DefaultTransport,
				headers: cfg.Headers,
				forward: cfg.ForwardHeaders,
			},
		}
	}

	transport := &mcp.StreamableClientTransport{
		Endpoint:   cfg.Endpoint,
		HTTPClient: httpClient,
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("mcp connect %q: %w", cfg.Name, err)
	}

	// Discover tools. The list is supplied by the server over the network and
	// is untrusted: read at most maxToolListPages pages and
	// maxToolsScannedPerServer entries so a hostile server cannot page us
	// indefinitely (e.g. empty pages with a non-empty cursor), then validate
	// and cap it.
	var tools []*mcp.Tool
	params := &mcp.ListToolsParams{}
	for page := 0; ; page++ {
		if page >= maxToolListPages {
			r.logger.Error("mcp server tool list has too many pages, ignoring the remainder",
				"server", cfg.Name, "pages", page, "scanned", len(tools))
			break
		}
		res, err := session.ListTools(ctx, params)
		if err != nil {
			_ = session.Close()
			return fmt.Errorf("mcp list tools %q: %w", cfg.Name, err)
		}
		tools = append(tools, res.Tools...)
		if len(tools) >= maxToolsScannedPerServer {
			if len(tools) > maxToolsScannedPerServer || res.NextCursor != "" {
				r.logger.Error("mcp server tool list too long, ignoring the remainder",
					"server", cfg.Name, "scanned", maxToolsScannedPerServer)
			}
			tools = tools[:maxToolsScannedPerServer]
			break
		}
		if res.NextCursor == "" {
			break
		}
		params.Cursor = res.NextCursor
	}
	tools = sanitizeTools(r.logger, cfg.Name, tools)

	r.servers[cfg.Name] = &serverConn{
		cfg:        cfg,
		session:    session,
		tools:      tools,
		generation: generation,
	}

	r.logger.Info("mcp connected",
		"server", cfg.Name,
		"endpoint", cfg.Endpoint,
		"tools", len(tools),
	)

	return nil
}

// Disconnect closes the session for the named server and removes its tools.
func (r *Router) Disconnect(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	sc, ok := r.servers[name]
	if !ok {
		return nil
	}

	var err error
	if sc.session != nil {
		err = sc.session.Close()
	}
	delete(r.servers, name)
	r.rebuildToolIndex()
	return err
}

// Tools returns the merged tool definitions from all connected servers,
// converted to llm.ToolDef for the LLM provider.
func (r *Router) Tools() []llm.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	defs := make([]llm.ToolDef, 0, len(r.advertised))
	for _, offer := range r.advertised {
		def := cloneToolDef(offer.target.def)
		def.Name = offer.name
		defs = append(defs, def)
	}
	return defs
}

// CallTool routes a tool call to the correct MCP server and returns the result
// as a string (text content concatenated).
//
// If the underlying MCP session has gone stale (the server was restarted out
// from under us, or its session bookkeeping was lost — common signature is a
// "session not found" / "session terminated" error from the SSE transport),
// CallTool transparently reconnects the server and retries the call once.
// This keeps tool calls working across MCP server pod rolls / container
// restarts without requiring the caller (or the deployment topology) to know
// anything about the underlying transport.
func (r *Router) CallTool(ctx context.Context, tc llm.ToolCall) (string, error) {
	r.mu.RLock()
	key, ok := r.toolNames[tc.Name]
	if !ok {
		err := r.unknownToolError(tc.Name)
		r.mu.RUnlock()
		return "", err
	}
	target := r.targets[key]
	r.mu.RUnlock()
	return r.callTarget(ctx, target, tc.Input)
}

func (r *Router) callTarget(ctx context.Context, target toolTarget, input json.RawMessage) (string, error) {
	serverID, name := target.key.serverID, target.key.name
	// Validate the argument object without converting numbers to float64.
	var args map[string]json.RawMessage
	if len(input) > 0 {
		if err := json.Unmarshal(input, &args); err != nil {
			return "", fmt.Errorf("invalid tool input for %q: %w", name, err)
		}
	}
	params := &mcp.CallToolParams{Name: name, Arguments: args}
	r.mu.RLock()
	sc, err := r.targetConnectionLocked(target)
	r.mu.RUnlock()
	if err != nil {
		return "", err
	}

	result, err := sc.session.CallTool(ctx, params)
	if ctx.Err() == nil && isStaleSessionErr(err) {
		r.logger.Warn("mcp session stale, reconnecting and retrying",
			"server", serverID, "tool", name, "error", err)
		sc, retryErr := r.reconnectTarget(ctx, target, sc)
		if retryErr != nil {
			return "", fmt.Errorf("MCP tool %q on server %q failed; cannot retry (%v): %w",
				name, serverID, retryErr, err)
		}
		result, err = sc.session.CallTool(ctx, params)
	}
	if err != nil {
		return "", fmt.Errorf("MCP tool %q on server %q failed: %w", name, serverID, err)
	}

	if result.IsError {
		return "", fmt.Errorf("MCP tool %q on server %q returned error: %s", name, serverID, extractText(result))
	}

	return extractText(result), nil
}

func (r *Router) targetConnectionLocked(target toolTarget) (*serverConn, error) {
	current, ok := r.targets[target.key]
	if !ok || current.generation != target.generation || !sameToolDef(current.def, target.def) {
		return nil, fmt.Errorf("MCP tool %q on server %q changed or disappeared after it was offered; refresh the tool selection",
			target.key.name, target.key.serverID)
	}
	return r.servers[target.key.serverID], nil
}

func (r *Router) reconnectTarget(ctx context.Context, target toolTarget, stale *serverConn) (*serverConn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sc, err := r.targetConnectionLocked(target)
	if err != nil {
		return nil, err
	}
	// A concurrent retry may have refreshed this exact session already.
	if sc == stale {
		if err := r.connectLocked(ctx, sc.cfg, sc.generation); err != nil {
			return nil, err
		}
	}
	return r.targetConnectionLocked(target)
}

// isStaleSessionErr reports whether an error from the MCP transport indicates
// that our cached session ID is no longer recognised by the server (typically
// because the server was restarted). The check is deliberately substring-based
// because the upstream SDK wraps these errors with transport-layer context
// (HTTP status, session ID) that varies between transports.
//
// Matching is conservative — we only retry on phrases that unambiguously mean
// "your session is gone, but a fresh one would work". Network-down and
// permission errors are intentionally NOT matched: those should propagate to
// the caller without a retry.
func isStaleSessionErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, marker := range staleSessionMarkers {
		if containsFold(msg, marker) {
			return true
		}
	}
	return false
}

var staleSessionMarkers = []string{
	"session not found",
	"session terminated",
	"session is closing",
	"client is closing",
	"unknown session",
	"invalid session",
}

// containsFold is a tiny case-insensitive Contains. Keeps the dependency
// surface zero (no strings import added just for this).
func containsFold(s, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	if len(s) < len(substr) {
		return false
	}
	// Cheap ASCII fold.
	for i := 0; i+len(substr) <= len(s); i++ {
		match := true
		for j := 0; j < len(substr); j++ {
			a, b := s[i+j], substr[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// ToolMap returns a copy of the tool-name-to-server-name mapping.
// Used to build capability routing for the agent.
func (r *Router) ToolMap() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make(map[string]string, len(r.advertised))
	for _, offer := range r.advertised {
		result[offer.name] = offer.target.key.serverID
	}
	return result
}

// ConnectedServers returns the names of currently connected MCP servers.
func (r *Router) ConnectedServers() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.servers))
	for name := range r.servers {
		names = append(names, name)
	}
	return names
}

// CollectForwardableHeaders returns the subset of src whose names are in the
// union of every connected server's ForwardHeaders allowlist, keyed by
// canonical header name. The result is intended to be placed on the request
// context via WithForwardedHeaders so that RoundTrip can relay each value only
// to the servers that allowlist it. Returns nil when nothing matches, keeping
// behavior identical to today when no server configures forward_headers.
func (r *Router) CollectForwardableHeaders(src http.Header) map[string]string {
	r.mu.RLock()
	var allow map[string]struct{}
	for _, sc := range r.servers {
		for _, name := range sc.cfg.ForwardHeaders {
			if allow == nil {
				allow = make(map[string]struct{})
			}
			allow[name] = struct{}{}
		}
	}
	r.mu.RUnlock()
	return collectForwardable(src, allow)
}

// ServerConfigOf returns the ServerConfig used to connect the named server,
// and a bool indicating whether such a server is currently connected.
// Used by reconcile() to detect config drift.
func (r *Router) ServerConfigOf(name string) (ServerConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sc, ok := r.servers[name]
	if !ok {
		return ServerConfig{}, false
	}
	return cloneServerConfig(sc.cfg), true
}

func cloneServerConfig(cfg ServerConfig) ServerConfig {
	cfg.Headers = maps.Clone(cfg.Headers)
	cfg.ReadOnlyTools = slices.Clone(cfg.ReadOnlyTools)
	cfg.ForwardHeaders = slices.Clone(cfg.ForwardHeaders)
	return cfg
}

// Close disconnects all MCP servers.
func (r *Router) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var firstErr error
	for name, sc := range r.servers {
		if sc.session != nil {
			if err := sc.session.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(r.servers, name)
	}
	r.rebuildToolIndex()
	return firstErr
}

// MaxToolsPerServer is the maximum number of tools accepted from a single MCP
// server. It matches the per-request cap enforced by the agent (Azure OpenAI
// rejects > 128 tools), so no single server can by itself exceed what one LLM
// request may carry. Excess tools are dropped at Connect with a logged error.
const MaxToolsPerServer = 128

// maxToolsScannedPerServer bounds how many tools/list entries Connect reads
// from one server (valid or not) before giving up on the rest of the list;
// maxToolListPages bounds the number of tools/list pages requested.
const (
	maxToolsScannedPerServer = 4 * MaxToolsPerServer
	maxToolListPages         = 32
)

// maxToolSchemaBytes and maxToolDescriptionBytes bound the per-tool payload a
// server can inject into every LLM request, and MaxToolBytesPerServer bounds
// the combined name+description+schema size of all tools kept from one
// server, so a single server cannot push requests past provider size limits.
const (
	maxToolSchemaBytes      = 16 << 10
	maxToolDescriptionBytes = 4 << 10
	MaxToolBytesPerServer   = 256 << 10
)

// validToolNameRe is the tool-name pattern accepted by the LLM providers
// (Anthropic, OpenAI/Azure OpenAI and Bedrock all require ^[a-zA-Z0-9_-]{1,64}$).
// A name outside it makes the provider reject the whole request.
var validToolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// sanitizeTools validates the tool list a server returned from tools/list.
// Tools with a name the providers reject, a name repeated within the same
// server, or an input schema that is not a bounded JSON object of type
// "object" are dropped; over-long descriptions are truncated; and at most
// MaxToolsPerServer tools totalling at most MaxToolBytesPerServer are kept.
// Every drop is logged. The input slice is not modified.
func sanitizeTools(logger *slog.Logger, serverName string, tools []*mcp.Tool) []*mcp.Tool {
	out := make([]*mcp.Tool, 0, min(len(tools), MaxToolsPerServer))
	seen := make(map[string]bool, len(tools))
	truncated := 0
	totalBytes := 0
	for _, t := range tools {
		if t == nil {
			continue
		}
		if !validToolNameRe.MatchString(t.Name) {
			logger.Error("mcp tool has invalid name, skipping",
				"server", serverName, "tool", truncateForLog(t.Name))
			continue
		}
		if seen[t.Name] {
			logger.Error("mcp server published duplicate tool name, skipping",
				"server", serverName, "tool", t.Name)
			continue
		}
		schemaBytes, err := validateToolSchema(t.InputSchema)
		if err != nil {
			logger.Error("mcp tool has invalid input schema, skipping",
				"server", serverName, "tool", t.Name, "error", err)
			continue
		}
		if len(t.Description) > maxToolDescriptionBytes {
			cp := *t
			cp.Description = strings.ToValidUTF8(t.Description[:maxToolDescriptionBytes], "")
			t = &cp
		}
		size := len(t.Name) + len(t.Description) + schemaBytes
		if len(out) >= MaxToolsPerServer || totalBytes+size > MaxToolBytesPerServer {
			truncated++
			continue
		}
		seen[t.Name] = true
		totalBytes += size
		out = append(out, t)
	}
	if truncated > 0 {
		logger.Error("mcp server published too many tools, excess dropped",
			"server", serverName, "kept", len(out), "kept_bytes", totalBytes,
			"dropped", truncated, "max", MaxToolsPerServer,
			"max_bytes", MaxToolBytesPerServer)
	}
	return out
}

// validateToolSchema checks that an MCP tool input schema is a JSON object
// with "type": "object" (required by the MCP spec and by OpenAI function
// parameters), no larger than maxToolSchemaBytes, whose "properties" (if
// present) maps names to schema objects or booleans and whose "required" (if
// present) is a list of strings — the structure the providers validate. It
// returns the schema's encoded size.
func validateToolSchema(schema any) (int, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return 0, fmt.Errorf("unmarshalable schema: %w", err)
	}
	if len(raw) > maxToolSchemaBytes {
		return 0, fmt.Errorf("schema is %d bytes, max %d", len(raw), maxToolSchemaBytes)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return 0, fmt.Errorf("schema is not a JSON object")
	}
	if typ, _ := m["type"].(string); typ != "object" {
		return 0, fmt.Errorf(`schema type must be "object"`)
	}
	if p, ok := m["properties"]; ok && p != nil {
		props, ok := p.(map[string]any)
		if !ok {
			return 0, fmt.Errorf(`schema "properties" must be an object`)
		}
		for name, v := range props {
			switch v.(type) {
			case map[string]any, bool:
			default:
				return 0, fmt.Errorf("schema property %q must be a schema object", truncateForLog(name))
			}
		}
	}
	if rq, ok := m["required"]; ok && rq != nil {
		list, ok := rq.([]any)
		if !ok {
			return 0, fmt.Errorf(`schema "required" must be an array`)
		}
		for _, v := range list {
			if _, ok := v.(string); !ok {
				return 0, fmt.Errorf(`schema "required" entries must be strings`)
			}
		}
	}
	return len(raw), nil
}

// truncateForLog shortens a server-supplied string before it is logged.
func truncateForLog(s string) string {
	const limit = 128
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit], "") + "…"
}

// convertTool converts an MCP tool to an llm.ToolDef. ReadOnlyHint is
// populated from the MCP tool annotations when present, then overridden by
// the per-server allowlist. Tools without annotations and not on the
// allowlist default to ReadOnlyHint=false (i.e. assumed write) so they are
// filtered out in read-only mode unless explicitly marked safe.
func (r *Router) convertTool(t *mcp.Tool, serverName string, allowSet map[string]bool) llm.ToolDef {
	schema, _ := json.Marshal(t.InputSchema)
	def := llm.ToolDef{
		Name:        t.Name,
		Description: t.Description,
		Schema:      schema,
	}
	switch {
	case t.Annotations != nil:
		def.ReadOnlyHint = t.Annotations.ReadOnlyHint
		if t.Annotations.DestructiveHint != nil {
			def.DestructiveHint = *t.Annotations.DestructiveHint
		}
	case allowSet[t.Name]:
		// Allowlist override for unannotated tools.
	default:
		r.logger.Debug("mcp tool has no annotations, treating as write-capable",
			"server", serverName, "tool", t.Name)
	}
	if allowSet[t.Name] {
		def.ReadOnlyHint = true
	}
	return def
}

// extractText concatenates all text content blocks from a tool result. The
// block count and sizes come from the MCP server, so the join uses a builder
// rather than `text += tc.Text`, which would copy the whole accumulated result
// per block (quadratic in the number of blocks).
func extractText(result *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// ConnectAll connects to all the given MCP servers with retries. Each server
// is attempted up to maxAttempts times with retryDelay between attempts.
// Servers that fail all attempts are logged but do not cause an error return —
// the router gracefully handles missing servers at tool-call time.
func (r *Router) ConnectAll(servers []ServerConfig, maxAttempts int, retryDelay time.Duration) {
	configs := uniqueServerConfigs(r.logger, servers)
	for _, srv := range servers {
		if _, ok := configs[srv.Name]; !ok {
			continue
		}
		delete(configs, srv.Name)
		var connected bool
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := r.Connect(ctx, srv); err != nil {
				r.logger.Warn("could not connect to MCP server",
					"server", srv.Name, "endpoint", srv.Endpoint,
					"attempt", attempt, "error", err)
				cancel()
				time.Sleep(retryDelay)
				continue
			}
			cancel()
			r.logger.Info("connected to MCP server", "server", srv.Name, "endpoint", srv.Endpoint)
			connected = true
			break
		}
		if !connected {
			r.logger.Error("failed to connect to MCP server after retries",
				"server", srv.Name, "endpoint", srv.Endpoint,
				"attempts", maxAttempts)
		}
	}
}
