package passthrough

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

const (
	overlayInspectBytes  = 1 << 20
	overlayResponseBytes = manifest.ResourceResponseBytes
	overlayMIMEType      = manifest.MCPAppMIMEType
	overlayFailure       = "MCP Apps overlay could not be applied safely"
	overlayMetadataKey   = "io.github.karlrissland/mcp2rest/mcpApps"
)

type rawObject map[string]json.RawMessage

type overlayDiagnostic struct {
	ResourceID string `json:"resourceId"`
	Code       string `json:"code"`
}

type nativeOverlay struct {
	proxy     *Proxy
	app       manifest.App
	id        json.RawMessage
	method    string
	uri       string
	cursor    string
	invalidID bool
	params    rawObject
	request   *http.Request
}

type readerCloser struct {
	io.Reader
	io.Closer
}

type gzipOverlayBody struct {
	*gzip.Reader
	body io.Closer
}

func (b *gzipOverlayBody) Close() error {
	return errors.Join(b.Reader.Close(), b.body.Close())
}

func decodeOverlayResponse(resp *http.Response) error {
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
		return nil
	case "gzip":
		decoded, err := gzip.NewReader(resp.Body)
		if err != nil {
			return fmt.Errorf("decode native MCP Apps response: %w", err)
		}
		resp.Body = &gzipOverlayBody{Reader: decoded, body: resp.Body}
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
		resp.Uncompressed = true
		return nil
	default:
		return fmt.Errorf("unsupported native MCP Apps response encoding")
	}
}

func object(raw json.RawMessage) (rawObject, bool) {
	var value rawObject
	err := json.Unmarshal(raw, &value)
	return value, err == nil && value != nil
}

func rawString(raw json.RawMessage) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

func encode(value any) json.RawMessage {
	// All callers use JSON-native values or previously decoded RawMessages.
	data, err := json.Marshal(value)
	if err != nil {
		panic("passthrough: invalid internal JSON value")
	}
	return data
}

func validOverlayID(id json.RawMessage) bool {
	return manifest.ValidateRequestID(id) == nil
}

func sameOverlayID(a, b json.RawMessage) bool {
	if !validOverlayID(b) {
		return false
	}
	if bytes.Equal(a, b) {
		return true
	}
	if a[0] == '"' && b[0] == '"' {
		return rawString(a) == rawString(b)
	}
	if a[0] == '"' || b[0] == '"' {
		return false
	}
	var aNumber, bNumber int64
	return json.Unmarshal(a, &aNumber) == nil && json.Unmarshal(b, &bNumber) == nil && aNumber == bNumber
}

func (p *Proxy) prepareOverlay(req *http.Request, app manifest.App) *nativeOverlay {
	if req.Method != http.MethodPost || req.Body == nil {
		return nil
	}
	body := req.Body
	data, err := io.ReadAll(io.LimitReader(body, overlayInspectBytes+1))
	req.Body = &readerCloser{Reader: io.MultiReader(bytes.NewReader(data), body), Closer: body}
	if err != nil || len(data) > overlayInspectBytes {
		return nil
	}
	message, ok := object(data)
	if !ok || rawString(message["jsonrpc"]) != "2.0" {
		return nil
	}
	o := &nativeOverlay{proxy: p, app: app, id: message["id"], method: rawString(message["method"])}
	params, _ := object(message["params"])
	o.params = params
	switch o.method {
	case "initialize":
	case "tools/list":
		o.cursor = rawString(params["cursor"])
		if cursor, present := params["cursor"]; present && string(cursor) != `""` && o.cursor == "" {
			o.cursor = "unsupported"
		}
	case "resources/read":
		o.uri = rawString(params["uri"])
		if _, ok := o.resource(); !ok {
			return nil
		}
	default:
		return nil
	}
	o.invalidID = !validOverlayID(o.id)
	return o
}

func (o *nativeOverlay) rejectRequest(w http.ResponseWriter) {
	o.proxy.logger.Warn("native MCP Apps request ID is unsupported", "app", o.app.Name)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if _, err := w.Write(encode(map[string]any{
		"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": -32600, "message": "Invalid Request"},
	})); err != nil {
		o.proxy.logger.Error("native MCP Apps error response failed", "app", o.app.Name)
	}
}

func (o *nativeOverlay) resource() (manifest.MCPAppResource, bool) {
	for _, resource := range o.app.MCPApps.Resources {
		if resource.URI == o.uri {
			return resource, true
		}
	}
	return manifest.MCPAppResource{}, false
}

func (o *nativeOverlay) failure() []byte {
	o.proxy.logger.Error("native MCP Apps overlay failed", "app", o.app.Name)
	return encode(rawObject{
		"jsonrpc": encode("2.0"), "id": o.id,
		"error": encode(map[string]any{"code": -32603, "message": overlayFailure}),
	})
}

func (o *nativeOverlay) modifyResponse(resp *http.Response) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.StatusCode == http.StatusNoContent || resp.Body == nil {
		return nil
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil
	}
	if contentType != "application/json" && contentType != "text/event-stream" {
		return nil
	}
	if err := decodeOverlayResponse(resp); err != nil {
		return err
	}
	if session := resp.Header.Get("Mcp-Session-Id"); o.request != nil && session != "" {
		o.request.Header.Set("Mcp-Session-Id", session)
	}
	switch contentType {
	case "text/event-stream":
		resp.Body = newOverlayStream(resp.Body, o)
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
	case "application/json":
		body := resp.Body
		data, readErr := io.ReadAll(io.LimitReader(body, overlayInspectBytes+1))
		if readErr != nil {
			// ReverseProxy owns closing the original response on this path.
			return fmt.Errorf("read native MCP Apps response: %w", readErr)
		}
		if err := body.Close(); err != nil {
			return fmt.Errorf("close native MCP Apps response: %w", err)
		}
		if len(data) > overlayInspectBytes {
			// A truncated message cannot establish response identity. Fail the
			// HTTP exchange rather than inventing a matching JSON-RPC frame.
			return fmt.Errorf("native MCP Apps response exceeds inspection limit")
		}
		original := data
		data, _ = o.transform(data, 0)
		resp.Body = io.NopCloser(bytes.NewReader(data))
		if !bytes.Equal(original, data) {
			resp.ContentLength = int64(len(data))
			resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
		}
	}
	return nil
}

// transform only touches a response to this POST's request, never upstream
// requests, notifications, valid errors unrelated to a local read, or tool results.
func (o *nativeOverlay) transform(data []byte, framingBytes int) ([]byte, bool) {
	message, ok := object(data)
	if !ok || !sameOverlayID(o.id, message["id"]) {
		return data, false
	}
	if _, request := message["method"]; request {
		return data, false
	}
	if !validOverlayEnvelope(message) {
		return o.failure(), true
	}
	if rpcError, hasError := message["error"]; hasError {
		detail, _ := overlayRPCError(rpcError)
		if o.method != "resources/read" {
			return data, true
		}
		if string(detail["code"]) != "-32002" && string(detail["code"]) != "-32601" {
			return data, true
		}
		resource, found := o.resource()
		asset, available := o.app.Assets[resource.AssetKey]
		if !found || !available || !o.validResource(resource) {
			return o.failure(), true
		}
		// A local result has exactly one content item and no upstream error
		// metadata, which may contain diagnostics from the failed lookup.
		result := encode(map[string]any{
			"jsonrpc": "2.0", "id": o.id,
			"result": map[string]any{"contents": []any{map[string]any{
				"uri": resource.URI, "mimeType": overlayMIMEType, "text": asset,
			}}},
		})
		if len(result)+framingBytes > overlayResponseBytes {
			return o.failure(), true
		}
		return result, true
	}
	result, ok := object(message["result"])
	if !ok {
		return data, false
	}
	switch o.method {
	case "initialize":
		capabilities, exists := result["capabilities"]
		caps, valid := object(capabilities)
		if exists && !valid {
			return o.failure(), true
		}
		if !exists {
			caps = rawObject{}
		}
		if resources, exists := caps["resources"]; exists {
			if _, valid := object(resources); !valid {
				return o.failure(), true
			}
		} else {
			caps["resources"] = encode(rawObject{})
		}
		// Stable MCP Apps uses client capabilities.extensions for negotiation;
		// it does not define a server UI capability. Preserve upstream extensions.
		result["capabilities"] = encode(caps)
	case "tools/list":
		if !o.tools(result) {
			return o.failure(), true
		}
	case "resources/read":
		// Even an unlisted upstream resource owns its URI.
		return o.failure(), true
	default:
		return data, false
	}
	message["result"] = encode(result)
	return encode(message), true
}

func validOverlayEnvelope(message rawObject) bool {
	rpcError, hasError := message["error"]
	_, hasResult := message["result"]
	if rawString(message["jsonrpc"]) != "2.0" || hasError == hasResult {
		return false
	}
	if hasError {
		_, valid := overlayRPCError(rpcError)
		return valid
	}
	return true
}

func overlayRPCError(raw json.RawMessage) (rawObject, bool) {
	detail, ok := object(raw)
	if !ok {
		return nil, false
	}
	code := detail["code"]
	if len(code) == 0 {
		return nil, false
	}
	for i, b := range code {
		if i == 0 && b == '-' {
			continue
		}
		if b < '0' || b > '9' {
			return nil, false
		}
	}
	message := detail["message"]
	return detail, len(message) > 0 && message[0] == '"'
}

func (o *nativeOverlay) tools(result rawObject) bool {
	var tools []rawObject
	if err := json.Unmarshal(result["tools"], &tools); err != nil || tools == nil {
		return false
	}
	inventory := make(map[string][]int)
	for i, tool := range tools {
		if name := rawString(tool["name"]); name != "" {
			inventory[name] = append(inventory[name], i)
		}
	}
	targets := make(map[string]int)
	uris := make(map[string]int)
	ids := make(map[string]int)
	for _, resource := range o.app.MCPApps.Resources {
		for _, tool := range resource.Tools {
			targets[tool]++
		}
		uris[resource.URI]++
		ids[resource.ID]++
	}
	next, hasNext := result["nextCursor"]
	paginated := o.cursor != "" || (hasNext && string(next) != `""`)
	allTools := tools
	complete := len(tools) <= overlayPreflightTools
	if paginated {
		allTools, complete = o.preflight()
		if complete && (len(tools) > overlayPreflightTools || !overlayPageMatches(tools, allTools)) {
			complete = false
		}
	}
	allInventory := make(map[string][]rawObject)
	for _, tool := range allTools {
		if name := rawString(tool["name"]); name != "" {
			allInventory[name] = append(allInventory[name], tool)
		}
	}
	var diagnostics []overlayDiagnostic
	for _, resource := range o.app.MCPApps.Resources {
		code := ""
		if !o.validResource(resource) || !complete {
			code = "asset_invalid"
		}
		if uris[resource.URI] > 1 || ids[resource.ID] > 1 {
			code = "asset_collision"
		}
		for _, name := range resource.Tools {
			switch {
			case targets[name] > 1 || len(inventory[name]) > 1 || len(allInventory[name]) > 1:
				code = "asset_collision"
			case len(allInventory[name]) == 0:
				if code == "" {
					code = "asset_invalid"
				}
			default:
				_, _, status := overlayToolUI(allInventory[name][0])
				if status != "" && (code == "" || status == "asset_collision") {
					code = status
				}
			}
			if len(inventory[name]) == 1 {
				_, _, status := overlayToolUI(tools[inventory[name][0]])
				if status != "" && (code == "" || status == "asset_collision") {
					code = status
				}
			}
		}
		if code != "" {
			diagnostics = append(diagnostics, overlayDiagnostic{ResourceID: resource.ID, Code: code})
			continue
		}
		for _, name := range resource.Tools {
			if len(inventory[name]) != 1 {
				continue
			}
			tool := tools[inventory[name][0]]
			meta, ui, _ := overlayToolUI(tool)
			ui["resourceUri"] = encode(resource.URI)
			meta["ui"] = encode(ui)
			tool["_meta"] = encode(meta)
		}
	}
	if len(diagnostics) > 0 {
		meta := rawObject{}
		if raw, present := result["_meta"]; present {
			var valid bool
			meta, valid = object(raw)
			if !valid {
				return false
			}
		}
		meta[overlayMetadataKey] = encode(map[string]any{"diagnostics": diagnostics})
		result["_meta"] = encode(meta)
		o.proxy.logger.Warn("native MCP Apps local UI omitted", "app", o.app.Name)
	}
	result["tools"] = encode(tools)
	return true
}

func (o *nativeOverlay) validResource(resource manifest.MCPAppResource) bool {
	asset, found := o.app.Assets[resource.AssetKey]
	if !found {
		return false
	}
	app := o.app
	app.MCPApps = &manifest.MCPApps{
		SchemaVersion: o.app.MCPApps.SchemaVersion,
		Resources:     []manifest.MCPAppResource{resource},
	}
	return app.ValidateMCPApps(map[string]string{resource.AssetKey: asset}) == nil
}

func overlayToolUI(tool rawObject) (rawObject, rawObject, string) {
	meta := rawObject{}
	if raw, exists := tool["_meta"]; exists {
		var valid bool
		meta, valid = object(raw)
		if !valid {
			return nil, nil, "asset_invalid"
		}
	}
	for _, name := range []string{"ui/resourceUri", "openai/outputTemplate"} {
		if _, exists := meta[name]; exists {
			return nil, nil, "asset_collision"
		}
	}
	ui := rawObject{}
	if raw, exists := meta["ui"]; exists {
		var valid bool
		ui, valid = object(raw)
		if !valid {
			return nil, nil, "asset_invalid"
		}
		if _, exists := ui["resourceUri"]; exists {
			return nil, nil, "asset_collision"
		}
	}
	return meta, ui, ""
}

func overlayDataLine(line []byte) ([]byte, bool) {
	text := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
	if text == "data" {
		return nil, true
	}
	if !strings.HasPrefix(text, "data:") {
		return nil, false
	}
	return []byte(strings.TrimPrefix(text[len("data:"):], " ")), true
}
