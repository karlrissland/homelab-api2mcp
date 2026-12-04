package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

func guardMappedAppsRequest(req *http.Request) error {
	if req.Method != http.MethodPost || req.Body == nil {
		return nil
	}
	const requestBodyBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(req.Body, requestBodyBytes+1))
	if err != nil || len(body) > requestBodyBytes {
		return fmt.Errorf("MCP Apps request exceeds supported bounds")
	}
	if err := req.Body.Close(); err != nil {
		return fmt.Errorf("MCP Apps request body unavailable")
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	var message struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &message) == nil && len(message.ID) != 0 {
		if err := manifest.ValidateRequestID(message.ID); err != nil {
			return fmt.Errorf("MCP Apps request ID exceeds supported bounds")
		}
	}
	return nil
}

func (h *runtimeHandler) resourceAllowed(app manifest.App, resource manifest.MCPAppResource, apiKey string) bool {
	record, ok := h.lookupKey(apiKey)
	if !ok || !record.Tier.Valid() {
		return false
	}
	for _, name := range resource.Tools {
		tool, exists := app.FindTool(name)
		if !exists || !record.Tier.Satisfies(tool.Tier) {
			return false
		}
	}
	return true
}

func (h *runtimeHandler) registerAppResources(server *mcp.Server, app manifest.App, apiKey string) {
	if app.MCPApps == nil {
		return
	}
	for _, resource := range app.MCPApps.Resources {
		if !h.resourceAllowed(app, resource, apiKey) {
			continue
		}
		server.AddResource(&mcp.Resource{
			URI: resource.URI, Name: resource.ID, MIMEType: resource.MIMEType,
		}, func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			if !h.resourceAllowed(app, resource, apiKey) {
				return nil, fmt.Errorf("resource access denied")
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
				URI: resource.URI, MIMEType: resource.MIMEType, Text: app.Assets[resource.AssetKey],
			}}}, nil
		})
	}
}
