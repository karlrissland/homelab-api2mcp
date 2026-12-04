package passthrough

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"
)

const (
	overlayPreflightPages = 16
	overlayPreflightTools = 512
	overlayPreflightBytes = 2 << 20
	overlayCursorBytes    = 512
	overlayPreflightTime  = 60 * time.Second
)

func (o *nativeOverlay) preflight() ([]rawObject, bool) {
	if o.request == nil || len(o.cursor) > overlayCursorBytes {
		return nil, false
	}
	if cursor, present := o.params["cursor"]; present && (len(cursor) == 0 || cursor[0] != '"') {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(o.request.Context(), overlayPreflightTime)
	defer cancel()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, false
	}
	prefix := "mcp2rest-apps-" + hex.EncodeToString(nonce[:]) + "-"
	cursor := ""
	seen := map[string]bool{}
	remaining := overlayPreflightBytes
	var inventory []rawObject
	for page := 0; page < overlayPreflightPages; page++ {
		id := encode(prefix + strconv.Itoa(page))
		result, consumed, err := o.inventoryPage(ctx, id, cursor, remaining)
		remaining -= consumed
		if err != nil {
			return nil, false
		}
		var tools []rawObject
		if err := json.Unmarshal(result["tools"], &tools); err != nil || tools == nil || len(inventory)+len(tools) > overlayPreflightTools {
			return nil, false
		}
		for _, tool := range tools {
			if rawString(tool["name"]) == "" {
				return nil, false
			}
		}
		inventory = append(inventory, tools...)
		raw, hasNext := result["nextCursor"]
		if !hasNext {
			return inventory, true
		}
		var next string
		if err := json.Unmarshal(raw, &next); err != nil || string(raw) == "null" || len(next) > overlayCursorBytes {
			return nil, false
		}
		if next == "" {
			return inventory, true
		}
		if seen[next] {
			return nil, false
		}
		seen[next] = true
		cursor = next
	}
	return nil, false
}

func (o *nativeOverlay) inventoryPage(ctx context.Context, id json.RawMessage, cursor string, remaining int) (result rawObject, consumed int, err error) {
	if remaining <= 0 {
		return nil, 0, fmt.Errorf("native MCP Apps inventory limit exceeded")
	}
	params := make(rawObject, len(o.params)+1)
	for name, value := range o.params {
		if name != "cursor" {
			params[name] = value
		}
	}
	// Progress belongs to the public request, not the internal discovery calls.
	if meta, ok := object(params["_meta"]); ok {
		delete(meta, "progressToken")
		params["_meta"] = encode(meta)
	}
	if cursor != "" {
		params["cursor"] = encode(cursor)
	}
	data := encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/list", "params": params})
	req := o.request.Clone(ctx)
	req.Method = http.MethodPost
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.GetBody = nil
	req.ContentLength = int64(len(data))
	req.TransferEncoding = nil
	req.Header.Del("Cookie")
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Content-Length")
	req.Header.Del("Content-Encoding")
	req.Header.Del("Content-MD5")
	req.Header.Del("Digest")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := o.proxy.transport.RoundTrip(req)
	if err != nil {
		return nil, 0, fmt.Errorf("native MCP Apps inventory request failed")
	}
	if resp.Body == nil {
		return nil, 0, fmt.Errorf("native MCP Apps inventory response is empty")
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, 0, fmt.Errorf("native MCP Apps inventory request refused")
	}
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" && session != req.Header.Get("Mcp-Session-Id") {
		return nil, 0, fmt.Errorf("native MCP Apps inventory session changed")
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, 0, fmt.Errorf("native MCP Apps inventory media type is invalid")
	}
	if err := decodeOverlayResponse(resp); err != nil {
		return nil, 0, err
	}
	reader := &overlayCountReader{Reader: io.LimitReader(resp.Body, int64(remaining)+1)}
	defer func() { consumed = reader.bytes }()
	switch contentType {
	case "application/json":
		data, err := io.ReadAll(reader)
		if err != nil || reader.bytes > remaining {
			return nil, 0, fmt.Errorf("native MCP Apps inventory response limit exceeded")
		}
		result, matched, err := inventoryResult(data, id)
		if err != nil || !matched {
			return nil, 0, fmt.Errorf("native MCP Apps inventory response is invalid")
		}
		return result, 0, nil
	case "text/event-stream":
		stream := &overlayStream{reader: bufio.NewReader(reader), eventLimit: remaining}
		for {
			event, err := stream.readEvent()
			if err != nil || reader.bytes > remaining {
				return nil, 0, fmt.Errorf("native MCP Apps inventory stream is incomplete")
			}
			parsed := parseOverlayEvent(event)
			if !parsed.message() {
				continue
			}
			result, matched, err := inventoryResult(parsed.data, id)
			if err != nil {
				return nil, 0, err
			}
			if matched {
				return result, 0, nil
			}
		}
	default:
		return nil, 0, fmt.Errorf("native MCP Apps inventory media type is unsupported")
	}
}

type overlayCountReader struct {
	io.Reader
	bytes int
}

func (r *overlayCountReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += n
	return n, err
}

func inventoryResult(data []byte, id json.RawMessage) (rawObject, bool, error) {
	message, ok := object(data)
	if !ok || !sameOverlayID(id, message["id"]) {
		return nil, false, nil
	}
	if _, request := message["method"]; request {
		return nil, false, nil
	}
	if !validOverlayEnvelope(message) {
		return nil, true, fmt.Errorf("native MCP Apps inventory envelope is invalid")
	}
	if _, hasError := message["error"]; hasError {
		return nil, true, fmt.Errorf("native MCP Apps inventory returned an error")
	}
	result, ok := object(message["result"])
	if !ok {
		return nil, true, fmt.Errorf("native MCP Apps inventory result is invalid")
	}
	return result, true, nil
}

func overlayPageMatches(page, inventory []rawObject) bool {
	expected := make(map[string][][]byte)
	for _, tool := range inventory {
		name := rawString(tool["name"])
		expected[name] = append(expected[name], canonicalOverlayTool(tool))
	}
	for _, current := range page {
		name := rawString(current["name"])
		candidates := expected[name]
		if len(candidates) != 1 || !bytes.Equal(canonicalOverlayTool(current), candidates[0]) {
			return false
		}
	}
	return true
}

func canonicalOverlayTool(tool rawObject) []byte {
	decoder := json.NewDecoder(bytes.NewReader(encode(tool)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	return encode(value)
}
