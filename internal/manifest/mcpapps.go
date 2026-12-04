package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// RegistrationDataBytes bounds aggregate ConfigMap data keys and values.
	RegistrationDataBytes = 786432
	// HTMLBytes bounds each decoded HTML asset.
	HTMLBytes = 131072
	// ResourceResponseBytes bounds the encoded resource result, JSON-RPC envelope,
	// and SSE framing when used.
	ResourceResponseBytes = 262144
	// RequestIDBytes bounds a decoded string request ID in UTF-8 bytes.
	RequestIDBytes = 256
	// EncodedRequestIDBytes reserves worst-case JSON escaping and string quotes.
	EncodedRequestIDBytes = 6*RequestIDBytes + 2
	// SSEFramingBytes conservatively reserves ordinary SSE framing. Native
	// forwarding must also check its actual preserved upstream framing at runtime.
	SSEFramingBytes = 256
	// MCPAppMIMEType identifies HTML resources implementing the MCP Apps profile.
	MCPAppMIMEType = "text/html;profile=mcp-app"
	// MCPAppsDiagnostic is safe to expose when an optional overlay is disabled.
	MCPAppsDiagnostic = "mcp_apps_invalid"
)

// MCPApps declares the versioned optional app resource overlay.
type MCPApps struct {
	SchemaVersion int              `json:"schemaVersion"`
	Resources     []MCPAppResource `json:"resources"`
}

// MCPAppResource associates a stored HTML asset with public tool names.
type MCPAppResource struct {
	ID       string   `json:"id"`
	URI      string   `json:"uri"`
	MIMEType string   `json:"mimeType"`
	AssetKey string   `json:"assetKey"`
	Tools    []string `json:"tools"`
}

// MCPAppDiagnostic identifies a safely named resource and its UI failure code.
// An empty ResourceID denotes a registration-wide failure without a trusted ID.
type MCPAppDiagnostic struct {
	ResourceID string `json:"resourceId"`
	Code       string `json:"code"`
}

var resourceID = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

var (
	// ErrLimitExceeded identifies an exceeded registration, HTML, or response bound.
	ErrLimitExceeded = errors.New("limit_exceeded")
	// ErrAssetInvalid identifies an invalid MCP Apps declaration or HTML asset.
	ErrAssetInvalid = errors.New("asset_invalid")
	// ErrMCPAppsCollision identifies duplicate resource identities or tool mappings.
	ErrMCPAppsCollision = errors.New("mcp_apps_collision")
)

// MCPAppsDiagnostics reports safe, unique declared IDs affected by an overlay error.
func (a App) MCPAppsDiagnostics(err error) []MCPAppDiagnostic {
	if err == nil {
		return nil
	}
	code := "asset_invalid"
	switch {
	case errors.Is(err, ErrMCPAppsCollision):
		code = "asset_collision"
	case errors.Is(err, ErrLimitExceeded):
		code = "limit_exceeded"
	}
	var diagnostics []MCPAppDiagnostic
	seen := make(map[string]bool)
	if a.MCPApps != nil {
		for _, resource := range a.MCPApps.Resources {
			if resourceID.MatchString(resource.ID) && !seen[resource.ID] {
				seen[resource.ID] = true
				diagnostics = append(diagnostics, MCPAppDiagnostic{ResourceID: resource.ID, Code: code})
			}
		}
	}
	if len(diagnostics) == 0 {
		return []MCPAppDiagnostic{{Code: code}}
	}
	return diagnostics
}

// ValidateMCPApps checks the optional overlay independently of base tool validity.
// HTML is checked for encoding and an HTML5 doctype, not sanitized or rewritten.
func (a App) ValidateMCPApps(assets map[string]string) error {
	if a.MCPApps == nil {
		if len(assets) != 0 {
			return ErrAssetInvalid
		}
		return nil
	}
	if a.MCPApps.SchemaVersion != 1 || len(a.MCPApps.Resources) == 0 {
		return ErrAssetInvalid
	}
	ids := make(map[string]bool)
	uris := make(map[string]bool)
	associated := make(map[string]bool)
	keys := make(map[string]bool)
	for _, resource := range a.MCPApps.Resources {
		if ids[resource.ID] || uris[resource.URI] {
			return fmt.Errorf("%w: %w", ErrAssetInvalid, ErrMCPAppsCollision)
		}
		if !resourceID.MatchString(resource.ID) ||
			resource.URI != "ui://"+a.Name+"/"+resource.ID ||
			resource.MIMEType != MCPAppMIMEType || resource.AssetKey != "mcp-app-"+resource.ID+".html" ||
			len(resource.Tools) == 0 {
			return ErrAssetInvalid
		}
		ids[resource.ID], uris[resource.URI], keys[resource.AssetKey] = true, true, true
		var tier Tier
		for _, name := range resource.Tools {
			if name == "" {
				return ErrAssetInvalid
			}
			if associated[name] {
				return fmt.Errorf("%w: %w", ErrAssetInvalid, ErrMCPAppsCollision)
			}
			associated[name] = true
			if !a.IsNativeMCP() {
				tool, ok := a.FindTool(name)
				if !ok || !tool.Tier.Valid() || (tier != "" && tool.Tier != tier) {
					return ErrAssetInvalid
				}
				tier = tool.Tier
			}
		}
		html, ok := assets[resource.AssetKey]
		if len(html) > HTMLBytes {
			return ErrLimitExceeded
		}
		if !ok || len(html) == 0 || !utf8.ValidString(html) || !hasHTML5Doctype(html) {
			return ErrAssetInvalid
		}
		// Marshal the actual escaped body: HTML escaping can multiply its size.
		// Replace null with the worst-case escaped ID and reserve SSE framing.
		response := struct {
			JSONRPC string `json:"jsonrpc"`
			ID      any    `json:"id"`
			Result  any    `json:"result"`
		}{
			JSONRPC: "2.0",
			ID:      nil,
			Result: map[string]any{"contents": []any{map[string]string{
				"uri": resource.URI, "mimeType": resource.MIMEType, "text": html,
			}}},
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			return ErrAssetInvalid
		}
		if len(encoded)-len("null")+EncodedRequestIDBytes+SSEFramingBytes > ResourceResponseBytes {
			return ErrLimitExceeded
		}
	}
	if len(assets) != len(keys) {
		return ErrAssetInvalid
	}
	return nil
}

func hasHTML5Doctype(html string) bool {
	html = strings.TrimLeft(html, " \t\r\n\f")
	const doctype = "<!doctype html>"
	return len(html) >= len(doctype) && strings.EqualFold(html[:len(doctype)], doctype)
}
