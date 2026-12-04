// Package manifest defines the shared data shapes describing an app's MCP
// surface: its tools, their tiers, and how each tool is executed (rendered
// via Liquid templates against a REST upstream, or passed through to an
// upstream MCP server). These types are the shared vocabulary between
// internal/discovery (which builds them from ConfigMaps), internal/render
// (which executes rendered tools), internal/pipeline (which authorizes
// calls against a tool's tier), and internal/passthrough (which relays
// passthrough tools) — defining them once here avoids each package
// inventing its own incompatible shape.
package manifest

import (
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/google/jsonschema-go/jsonschema"
)

// Tier is the authorization level required to call a tool, or held by a
// key. Admin implies User: a key with TierAdmin may call User-tier tools
// too (see Tier.Satisfies).
type Tier string

const (
	// TierUser is the default tier for ordinary, non-privileged tools.
	TierUser Tier = "user"
	// TierAdmin is required for privileged, higher-impact tools.
	TierAdmin Tier = "admin"
)

// Valid reports whether t is a recognized tier.
func (t Tier) Valid() bool {
	switch t {
	case TierUser, TierAdmin:
		return true
	default:
		return false
	}
}

// Satisfies reports whether a key holding tier t is authorized to call a
// tool that requires the tier `required`. Admin satisfies both Admin and
// User requirements; User only satisfies User.
func (t Tier) Satisfies(required Tier) bool {
	if t == TierAdmin {
		return true
	}
	return t == required
}

// ToolType distinguishes a Liquid-rendered tool from a passthrough tool
// that relays directly to an upstream MCP server.
type ToolType string

const (
	// ToolTypeRendered executes RequestTemplate/ResponseTemplate against
	// a REST upstream.
	ToolTypeRendered ToolType = "rendered"
	// ToolTypePassthrough maps a declared tool to an upstream MCP tool,
	// bypassing Liquid execution and flattening the upstream result to text.
	ToolTypePassthrough ToolType = "passthrough"
)

// Tool describes a single MCP tool exposed by an App.
type Tool struct {
	// Name is the MCP tool name, unique within its App.
	Name string `json:"name"`
	// Description is shown to agents via tools/list.
	Description string `json:"description"`
	// Tier is the minimum authorization tier required to call this tool.
	Tier Tier `json:"tier"`
	// Type selects rendered vs. passthrough execution.
	Type ToolType `json:"type"`
	// InputSchema is the JSON Schema for the tool's parameters.
	InputSchema map[string]any `json:"inputSchema,omitempty"`
	// ResponseSchema optionally validates the upstream JSON body before
	// response rendering. It applies only to rendered tools.
	ResponseSchema map[string]any `json:"responseSchema,omitzero" yaml:"responseSchema"`

	responseValidator *jsonschema.Resolved

	// RequestTemplate and ResponseTemplate are Liquid template source,
	// required when Type == ToolTypeRendered.
	RequestTemplate  string `json:"requestTemplate,omitempty"`
	ResponseTemplate string `json:"responseTemplate,omitempty"`

	// UpstreamToolName is the tool name on the upstream MCP server,
	// required when Type == ToolTypePassthrough (may differ from Name).
	UpstreamToolName string `json:"upstreamToolName,omitempty"`

	// UpstreamCredentialEnv optionally overrides App.UpstreamCredentialEnv
	// for this tool only (e.g. a narrower read-only credential for a
	// "list" tool vs. an admin credential for a "delete" tool). Falls
	// back to the app-level value when empty; see EffectiveCredentialEnv.
	UpstreamCredentialEnv string `json:"upstreamCredentialEnv,omitempty"`
	// UpstreamMCPURL optionally overrides App.UpstreamMCPURL for this
	// tool only (an app proxying more than one native MCP server).
	// Falls back to the app-level value when empty; see
	// EffectiveUpstreamMCPURL.
	UpstreamMCPURL string `json:"upstreamMCPURL,omitempty"`
}

// EffectiveCredentialEnv returns t.UpstreamCredentialEnv if set, otherwise
// a.UpstreamCredentialEnv. An empty result means the tool requires no
// upstream credential.
func (t Tool) EffectiveCredentialEnv(a App) string {
	if t.UpstreamCredentialEnv != "" {
		return t.UpstreamCredentialEnv
	}
	return a.UpstreamCredentialEnv
}

// EffectiveUpstreamMCPURL returns t.UpstreamMCPURL if set, otherwise
// a.UpstreamMCPURL.
func (t Tool) EffectiveUpstreamMCPURL(a App) string {
	if t.UpstreamMCPURL != "" {
		return t.UpstreamMCPURL
	}
	return a.UpstreamMCPURL
}

// Validate reports a descriptive error if t is not well-formed.
func (t *Tool) Validate() error {
	t.responseValidator = nil
	if t.Name == "" {
		return fmt.Errorf("tool: name is required")
	}
	if !t.Tier.Valid() {
		return fmt.Errorf("tool %q: invalid tier %q", t.Name, t.Tier)
	}
	switch t.Type {
	case ToolTypeRendered:
		if t.RequestTemplate == "" || t.ResponseTemplate == "" {
			return fmt.Errorf("tool %q: rendered tools require requestTemplate and responseTemplate", t.Name)
		}
	case ToolTypePassthrough:
		if t.ResponseSchema != nil {
			return fmt.Errorf("tool %q: responseSchema is only supported for rendered tools", t.Name)
		}
		if t.UpstreamToolName == "" {
			return fmt.Errorf("tool %q: passthrough tools require upstreamToolName", t.Name)
		}
	default:
		return fmt.Errorf("tool %q: invalid type %q", t.Name, t.Type)
	}
	if t.ResponseSchema != nil {
		resolved, err := t.resolveResponseSchema()
		if err != nil {
			return err
		}
		t.responseValidator = resolved
	}
	return nil
}

func (t Tool) resolveResponseSchema() (*jsonschema.Resolved, error) {
	data, err := json.Marshal(t.ResponseSchema)
	if err != nil {
		return nil, fmt.Errorf("tool %q: responseSchema must be a JSON Schema object", t.Name)
	}
	var wireSchema map[string]any
	if err := json.Unmarshal(data, &wireSchema); err != nil {
		return nil, fmt.Errorf("tool %q: responseSchema must be a JSON Schema object", t.Name)
	}
	if !validResponseSchemaTypes(wireSchema) {
		return nil, fmt.Errorf("tool %q: responseSchema contains an invalid JSON type or schema dialect", t.Name)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("tool %q: responseSchema must be a valid JSON Schema object", t.Name)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		// Schema diagnostics can contain literal values. Do not expose them
		// in management errors or discovery logs.
		return nil, fmt.Errorf("tool %q: invalid responseSchema or unresolved schema reference", t.Name)
	}
	return resolved, nil
}

// The pinned schema resolver does not reject unknown type names. Check only
// schema positions, never literal data in defaults, enums, or examples.
func validResponseSchemaTypes(value any) bool {
	schema, ok := value.(map[string]any)
	if !ok {
		if schemas, ok := value.([]any); ok {
			for _, child := range schemas {
				if !validResponseSchemaTypes(child) {
					return false
				}
			}
		}
		return true
	}
	validType := func(value any) bool {
		switch value {
		case "null", "boolean", "object", "array", "number", "integer", "string":
			return true
		}
		return false
	}
	if value, present := schema["type"]; present {
		if types, ok := value.([]any); ok {
			if len(types) == 0 {
				return false
			}
			seen := make(map[string]bool, len(types))
			for _, value := range types {
				name, ok := value.(string)
				if !ok || !validType(name) || seen[name] {
					return false
				}
				seen[name] = true
			}
		} else if name, ok := value.(string); !ok || !validType(name) {
			return false
		}
	}
	if dialect, present := schema["$schema"]; present && dialect != "https://json-schema.org/draft/2020-12/schema" && dialect != "http://json-schema.org/draft-07/schema#" {
		return false
	}
	for _, keyword := range []string{"$defs", "definitions", "properties", "patternProperties", "dependentSchemas", "dependencies"} {
		if children, ok := schema[keyword].(map[string]any); ok {
			for _, child := range children {
				if !validResponseSchemaTypes(child) {
					return false
				}
			}
		}
	}
	for _, keyword := range []string{"items", "additionalItems", "contains", "unevaluatedItems", "additionalProperties", "propertyNames", "unevaluatedProperties", "allOf", "anyOf", "oneOf", "not", "if", "then", "else", "prefixItems", "contentSchema"} {
		if !validResponseSchemaTypes(schema[keyword]) {
			return false
		}
	}
	return true
}

// ValidateResponse checks an upstream JSON value without applying defaults or
// exposing values in diagnostics. Validated manifests reuse a resolved schema.
func (t Tool) ValidateResponse(body any) error {
	if t.ResponseSchema == nil {
		return nil
	}
	resolved := t.responseValidator
	if resolved == nil {
		var err error
		resolved, err = t.resolveResponseSchema()
		if err != nil {
			return err
		}
	}
	if err := resolved.Validate(body); err != nil {
		return fmt.Errorf("upstream response does not match responseSchema")
	}
	return nil
}

// App describes one registered application instance's MCP surface, as
// sourced from its ConfigMap (see internal/discovery).
type App struct {
	// Name is the app-instance identifier used in the proxy path
	// (/{app-instance}/mcp) and as the routing-table key.
	Name string `json:"name"`
	// Mode explicitly selects native or mapped execution; empty preserves legacy inference.
	Mode string `json:"mode,omitempty"`
	// Registration is the installed registration's authoritative runtime identity.
	Registration *RegistrationIdentity `json:"-"`
	// MCPApps optionally publishes bounded HTML resources for app tools.
	MCPApps *MCPApps `json:"mcpApps,omitempty"`
	// Assets contains resource bodies stored separately from the manifest.
	Assets map[string]string `json:"-"`
	// Diagnostics records safe optional-overlay validation failures.
	Diagnostics []string `json:"-"`
	// UIDiagnostics records per-resource optional-overlay failures for runtime status.
	UIDiagnostics []MCPAppDiagnostic `json:"-"`
	// Namespace is the Kubernetes namespace owning the source ConfigMap.
	Namespace string `json:"namespace"`
	// Tools is the set of locally defined tools. Omit it to proxy the
	// entire native endpoint at UpstreamMCPURL without recreating tools.
	Tools []Tool `json:"tools,omitempty"`
	// UpstreamBaseURL is the base URL rendered requests are issued
	// against (rendered tools only).
	UpstreamBaseURL string `json:"upstreamBaseURL,omitempty"`
	// UpstreamCredentialEnv names the credential this app's requests are
	// authenticated with, resolved out-of-band via the existing
	// Secret cache. Native endpoints use the app's mcp-keys Secret.
	UpstreamCredentialEnv string `json:"upstreamCredentialEnv,omitempty"`
	// UpstreamMCPURL is the upstream MCP server URL to relay to
	// (native endpoints and individually declared passthrough tools).
	UpstreamMCPURL string `json:"upstreamMCPURL,omitempty"`
	// MCPEndpointPath is this app's own mcp2rest-proxied MCP endpoint
	// path, e.g. "/metube/mcp" (always "/" + Name + "/mcp"). It is a
	// read-only, derived field: mcp2rest populates it only on list_apps
	// and get_manifest responses -- it is never read from, or required
	// in, a register_app manifest payload, and is never persisted to
	// the app's discovery ConfigMap. Combine with the cluster's DNS
	// zone (see each response's accompanying note) to build the full
	// external URL; this is only useful for a caller genuinely outside
	// the cluster -- in-cluster callers should prefer MCPInternalURL
	// instead (it avoids an unnecessary ingress hop and, critically,
	// the external hostname's TLS certificate, which an in-cluster
	// client's trust store may not recognize). This app's tools are
	// never reachable by calling them on the management session that
	// returned this manifest.
	MCPEndpointPath string `json:"mcpEndpointPath,omitempty"`
	// MCPInternalURL is this app's full, ready-to-use mcp2rest-proxied
	// MCP endpoint URL reachable from inside the same cluster, e.g.
	// "http://mcp2rest.mcp2rest.svc.cluster.local:8080/metube/mcp". It
	// is a read-only, derived field populated the same way as
	// MCPEndpointPath (list_apps/get_manifest only; never read from or
	// persisted in a register_app payload). Every agent harness this
	// mcp2rest instance serves runs inside the same cluster, so any
	// caller wiring up a new MCP server entry -- a human operator or
	// future automation alike -- should prefer this field over
	// constructing the external DNS-zone URL from MCPEndpointPath.
	MCPInternalURL string `json:"mcpInternalUrl,omitempty"`
}

// Validate reports a descriptive error if a is not well-formed.
func (a App) Validate() error {
	if a.Name == "" {
		return fmt.Errorf("app: name is required")
	}
	switch a.Mode {
	case "":
	case "native":
		if len(a.Tools) != 0 || a.UpstreamMCPURL == "" {
			return fmt.Errorf("app %q: native mode requires upstreamMCPURL and no tools", a.Name)
		}
	case "mapped":
		if len(a.Tools) == 0 {
			return fmt.Errorf("app %q: mapped mode requires tools", a.Name)
		}
	default:
		return fmt.Errorf("app %q: mode must be native or mapped", a.Name)
	}
	if a.IsNativeMCP() {
		upstream, err := url.Parse(a.UpstreamMCPURL)
		if err != nil || upstream.Hostname() == "" || (upstream.Scheme != "http" && upstream.Scheme != "https") || upstream.User != nil || upstream.Fragment != "" {
			return fmt.Errorf("app %q: native upstreamMCPURL must be an absolute HTTP(S) URL without userinfo or a fragment", a.Name)
		}
		return nil
	}
	if len(a.Tools) == 0 {
		return fmt.Errorf("app %q: at least one tool is required", a.Name)
	}
	seen := make(map[string]struct{}, len(a.Tools))
	for i := range a.Tools {
		t := &a.Tools[i]
		if err := t.Validate(); err != nil {
			return fmt.Errorf("app %q: %w", a.Name, err)
		}
		if _, dup := seen[t.Name]; dup {
			return fmt.Errorf("app %q: duplicate tool name %q", a.Name, t.Name)
		}
		seen[t.Name] = struct{}{}
		if t.Type == ToolTypePassthrough && t.EffectiveUpstreamMCPURL(a) == "" {
			return fmt.Errorf("app %q: tool %q is passthrough but has no upstreamMCPURL (app- or tool-level)", a.Name, t.Name)
		}
	}
	return nil
}

// IsNativeMCP reports whether the entire upstream MCP endpoint is proxied.
// Explicitly declared tools retain the existing rendered/per-tool behavior.
func (a App) IsNativeMCP() bool {
	return a.Mode != "mapped" && len(a.Tools) == 0 && a.UpstreamMCPURL != ""
}

// FindTool returns the named tool and true, or a zero Tool and false.
func (a App) FindTool(name string) (Tool, bool) {
	for _, t := range a.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}
