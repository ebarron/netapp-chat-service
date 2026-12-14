package mcpclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/ebarron/netapp-chat-service/llm"
)

// ToolRoute binds a tool definition to its originating server and tool name.
// The definition's Name is what the model sees; OriginalName is what MCP sees.
type ToolRoute struct {
	Definition   llm.ToolDef
	ServerID     string
	OriginalName string
	call         func(context.Context, llm.ToolCall) (string, error)
}

// CallTool invokes the bound tool. Only tc.Input (and tc.ID for legacy
// adapters) is used; tc.Name cannot change the destination.
func (t ToolRoute) CallTool(ctx context.Context, tc llm.ToolCall) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.call == nil {
		return "", fmt.Errorf("unbound MCP tool route")
	}
	return t.call(ctx, tc)
}

// SnapshotTools obtains one catalog of definitions and their bound routes.
// Router builds it atomically; existing ToolRouter implementations continue
// to work through the legacy name-based interface.
func SnapshotTools(router ToolRouter) []ToolRoute {
	if r, ok := router.(interface{ ToolRoutes() []ToolRoute }); ok {
		return r.ToolRoutes()
	}
	defs, owners := router.Tools(), router.ToolMap()
	out := make([]ToolRoute, 0, len(defs))
	for _, def := range defs {
		name, owner := def.Name, owners[def.Name]
		out = append(out, ToolRoute{
			Definition: cloneToolDef(def), ServerID: owner, OriginalName: name,
			call: func(ctx context.Context, tc llm.ToolCall) (string, error) {
				if router.ToolMap()[name] != owner {
					return "", fmt.Errorf("MCP tool %q is no longer routed to server %q", name, owner)
				}
				tc.Name = name
				return router.CallTool(ctx, tc)
			},
		})
	}
	return out
}

type toolKey struct {
	serverID string
	name     string
}

type toolTarget struct {
	key        toolKey
	def        llm.ToolDef // with original name
	generation uint64      // explicit connects and disconnects invalidate old offers
}

type advertisedTool struct {
	name   string
	target toolTarget
}

func cloneToolDef(def llm.ToolDef) llm.ToolDef {
	def.Schema = bytes.Clone(def.Schema)
	return def
}

func sameToolDef(a, b llm.ToolDef) bool {
	return a.Name == b.Name && a.Description == b.Description &&
		a.ReadOnlyHint == b.ReadOnlyHint && a.DestructiveHint == b.DestructiveHint &&
		bytes.Equal(a.Schema, b.Schema)
}

// Reserve only the shape we generate. A raw MCP tool using this shape gets a
// qualified name of its own, so it cannot take over a stale qualified ID.
var generatedToolName = regexp.MustCompile(`^mcp__[A-Za-z0-9_-]+__[a-z2-7]{32}$`)
var toolSlugChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
var toolIDEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func qualifiedName(key toolKey) string {
	// Encode the pair before hashing so separators and normalization cannot
	// erase its boundaries. The slug is purely for readability.
	pair := binary.AppendUvarint(nil, uint64(len(key.serverID)))
	pair = append(pair, key.serverID...)
	pair = append(pair, key.name...)
	digest := sha256.Sum256(pair)
	suffix := "__" + toolIDEncoding.EncodeToString(digest[:20])
	const prefix = "mcp__"
	const maxNameLen = 64
	slug := toolSlugChars.ReplaceAllString(key.serverID, "_") + "__" + key.name
	slug = slug[:min(len(slug), maxNameLen-len(prefix)-len(suffix))]
	return prefix + slug + suffix
}

func (r *Router) boundRoute(name string, target toolTarget) ToolRoute {
	def := cloneToolDef(target.def)
	def.Name = name
	return ToolRoute{
		Definition: def, ServerID: target.key.serverID, OriginalName: target.key.name,
		call: func(ctx context.Context, tc llm.ToolCall) (string, error) {
			return r.callTarget(ctx, target, tc.Input)
		},
	}
}

// ToolRoutes returns the currently advertised definitions with their exact
// targets. Compatibility aliases are not included.
func (r *Router) ToolRoutes() []ToolRoute {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ToolRoute, 0, len(r.advertised))
	for _, offer := range r.advertised {
		out = append(out, r.boundRoute(offer.name, offer.target))
	}
	return out
}

// LookupTool binds an embedded workflow to an original MCP name on a specific
// configured server. Inspect route.Definition.Schema, then call route.CallTool
// to invoke that same target. This low-level API does not apply chat policy.
func (r *Router) LookupTool(serverID, originalName string) (ToolRoute, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	target, ok := r.targets[toolKey{serverID: serverID, name: originalName}]
	if !ok {
		return ToolRoute{}, false
	}
	return r.boundRoute(originalName, target), true
}

// rebuildToolIndex is called with r.mu held.
func (r *Router) rebuildToolIndex() {
	r.targets = make(map[toolKey]toolTarget)
	r.toolNames = make(map[string]toolKey)
	r.owners = make(map[string][]toolKey)
	r.advertised = nil

	keys := make([]toolKey, 0)
	for id, sc := range r.servers {
		allow := make(map[string]bool, len(sc.cfg.ReadOnlyTools))
		for _, name := range sc.cfg.ReadOnlyTools {
			allow[name] = true
		}
		for _, tool := range sc.tools {
			key := toolKey{serverID: id, name: tool.Name}
			r.targets[key] = toolTarget{key, r.convertTool(tool, id, allow), sc.generation}
			r.owners[key.name] = append(r.owners[key.name], key)
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].serverID != keys[j].serverID {
			return keys[i].serverID < keys[j].serverID
		}
		return keys[i].name < keys[j].name
	})
	bare := func(key toolKey) bool {
		return len(r.owners[key.name]) == 1 && !generatedToolName.MatchString(key.name)
	}
	for _, key := range keys {
		if bare(key) {
			continue
		}
		id := qualifiedName(key)
		if previous, ok := r.issuedIDs[id]; !ok {
			r.issuedIDs[id] = key
		} else if previous != key && previous.name != "" {
			// Fail closed even on a digest collision. Keep the reservation
			// across disconnects so the ID can never be reassigned.
			r.logger.Error("MCP qualified tool ID collision, disabling ID", "id", id)
			r.issuedIDs[id] = toolKey{}
		}
	}
	perServerBytes := make(map[string]int, len(r.servers))
	budgetDrops := make(map[string]int)
	for _, key := range keys {
		id := qualifiedName(key)
		if r.issuedIDs[id] == key {
			r.toolNames[id] = key // previously qualified IDs remain callable for this target
		}
		name := key.name
		if bare(key) {
			r.toolNames[name] = key
		} else {
			name = id
			if r.issuedIDs[id] != key {
				continue
			}
		}
		target := r.targets[key]
		// Discovery caps the raw catalog. Account for the actual provider ID
		// as well in case qualification makes an otherwise valid catalog larger.
		size := len(name) + len(target.def.Description) + len(target.def.Schema)
		if perServerBytes[key.serverID]+size > MaxToolBytesPerServer {
			budgetDrops[key.serverID]++
			continue
		}
		perServerBytes[key.serverID] += size
		r.advertised = append(r.advertised, advertisedTool{name, target})
	}
	for serverID, n := range budgetDrops {
		r.logger.Warn("qualified MCP tool catalog exceeds byte budget, dropping offers",
			"server", serverID, "dropped", n, "max_bytes", MaxToolBytesPerServer)
	}
}

func (r *Router) unknownToolError(name string) error {
	if owners := r.owners[name]; len(owners) > 1 {
		var choices []string
		for _, key := range owners {
			id := qualifiedName(key)
			if r.issuedIDs[id] == key {
				choices = append(choices, id)
			}
		}
		sort.Strings(choices)
		return fmt.Errorf("ambiguous MCP tool %q: use a server-qualified ID (%s) or LookupTool with the configured server ID",
			name, strings.Join(choices, ", "))
	}
	return fmt.Errorf("unknown or unavailable MCP tool: %q", name)
}
