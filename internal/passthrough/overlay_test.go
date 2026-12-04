package passthrough

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

func TestNativeOverlayCompressedResponses(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(strconv.FormatBool(sse), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				response := `{"jsonrpc":"2.0","id":17,"error":{"code":-32002,"message":"missing"}}`
				if sse {
					w.Header().Set("Content-Type", "text/event-stream")
					response = "data: " + response + "\n\n"
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				w.Header().Set("Content-Encoding", "gzip")
				writer := gzip.NewWriter(w)
				if _, err := io.WriteString(writer, response); err != nil {
					t.Error(err)
				}
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			req := httptest.NewRequest(http.MethodPost, "/native/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"resources/read","params":{"uri":"ui://native/view"}}`))
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			overlayProxy().Forward(rec, req, overlayApp(upstream.URL), "")
			if rec.Header().Get("Content-Encoding") != "" || !strings.Contains(rec.Body.String(), "local UI") {
				t.Fatalf("compressed response not augmented correctly: %v %q", rec.Header(), rec.Body.String())
			}
		})
	}
}

func TestNativeOverlaySSELineEndings(t *testing.T) {
	for _, eol := range []string{"\r", "\r\n", "\n"} {
		t.Run(strconv.Quote(eol), func(t *testing.T) {
			prefix := ": heartbeat" + eol + eol
			suffix := "id: unrelated" + eol + "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}" + eol + eol
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				response := prefix + "id: target" + eol +
					`data: {"jsonrpc":"2.0","id":17,` + eol +
					`data: "result":{"capabilities":{}}}` + eol + eol + suffix
				if _, err := io.WriteString(w, response); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "initialize", "17", "{}", "key")
			if !strings.HasPrefix(rec.Body.String(), prefix) || !strings.HasSuffix(rec.Body.String(), suffix) || !strings.Contains(rec.Body.String(), `"resources":{}`) {
				t.Fatalf("SSE framing changed or response not transformed: %q", rec.Body.String())
			}
		})
	}
}

func overlayApp(upstream string) manifest.App {
	return manifest.App{
		Name: "native", UpstreamMCPURL: upstream,
		MCPApps: &manifest.MCPApps{SchemaVersion: 1, Resources: []manifest.MCPAppResource{{
			ID: "view", URI: "ui://native/view", MIMEType: overlayMIMEType,
			AssetKey: "mcp-app-view.html", Tools: []string{"target"},
		}}},
		Assets: map[string]string{"mcp-app-view.html": "<!doctype html><html><body>local UI</body></html>"},
	}
}

func overlayProxy() *Proxy {
	return NewProxy(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func sendOverlay(p *Proxy, app manifest.App, method, id, params, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/native/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":`+id+`,"method":`+strconv.Quote(method)+`,"params":`+params+`}`,
	))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Mcp-Session-Id", "native-session")
	rec := httptest.NewRecorder()
	p.Forward(rec, req, app, "")
	return rec
}

func decodeOverlay(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var message map[string]any
	if err := json.Unmarshal(data, &message); err != nil {
		t.Fatalf("decode response %q: %v", data, err)
	}
	return message
}

func responseData(t *testing.T, data string, sse bool) []byte {
	t.Helper()
	if !sse {
		return []byte(data)
	}
	for _, event := range strings.Split(data, "\n\n") {
		var values []string
		for _, line := range strings.Split(event, "\n") {
			if strings.HasPrefix(line, "data: ") {
				values = append(values, strings.TrimPrefix(line, "data: "))
			}
		}
		candidate := strings.Join(values, "\n")
		if strings.Contains(candidate, `"id":"request"`) || strings.Contains(candidate, `"id":17`) {
			return []byte(candidate)
		}
	}
	t.Fatalf("missing response event in %q", data)
	return nil
}

func TestNativeOverlayJSONAndSSE(t *testing.T) {
	for _, sse := range []bool{false, true} {
		for _, id := range []string{`"request"`, "17"} {
			for _, method := range []string{"initialize", "tools/list", "resources/read"} {
				t.Run(method+"/"+id+"/sse="+strconv.FormatBool(sse), func(t *testing.T) {
					const prefix = ": heartbeat\n\nid: unrelated\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"unrelated\",\"result\":{\"untouched\":true}}\n\n"
					const suffix = "id: later\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"data\":\"verbatim\"}}\n\n"
					params := "{}"
					var upstreamResult string
					switch method {
					case "initialize":
						upstreamResult = `"result":{"capabilities":{"resources":{"subscribe":true,"listChanged":false},"extensions":{"vendor/feature":{"flag":true}},"tools":{"listChanged":true}},"serverInfo":{"name":"upstream","version":"1"},"_meta":{"opaque":[1,2]}}`
					case "tools/list":
						upstreamResult = `"result":{"tools":[{"name":"target","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true},"_meta":{"vendor/key":{"x":1},"ui":{"visibility":["model"]}}},{"name":"other","_meta":{"ui":{"resourceUri":"ui://upstream/owned"}}}],"_meta":{"opaque":true}}`
					case "resources/read":
						params = `{"uri":"ui://native/view"}`
						upstreamResult = `"error":{"code":-32002,"message":"not listed, not found","data":{"private":"must not appear"}}`
					}
					upstreamMessage := `{"jsonrpc":"2.0","id":` + id + `,` + upstreamResult + `}`
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						raw, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
						}
						if !strings.Contains(string(raw), `"method":`+strconv.Quote(method)) {
							t.Error("request was changed")
						}
						w.Header().Set("Mcp-Session-Id", "native-session")
						w.Header().Set("X-Upstream", "preserved")
						if sse {
							w.Header().Set("Content-Type", "text/event-stream")
							// Valid multiline data, plus event ID and comment to retain.
							parts := strings.SplitN(upstreamMessage, ",", 2)
							_, err = io.WriteString(w, prefix+"id: actual\n: retained\ndata: "+parts[0]+",\ndata: "+parts[1]+"\n\n"+suffix)
						} else {
							w.Header().Set("Content-Type", "application/json")
							_, err = io.WriteString(w, upstreamMessage)
						}
						if err != nil {
							t.Error(err)
						}
					}))
					defer upstream.Close()
					app := overlayApp(upstream.URL)
					rec := sendOverlay(overlayProxy(), app, method, id, params, "gateway")
					if rec.Code != http.StatusOK || rec.Header().Get("Mcp-Session-Id") != "native-session" || rec.Header().Get("X-Upstream") != "preserved" {
						t.Fatalf("status/headers not preserved: %d %v", rec.Code, rec.Header())
					}
					if sse && (!strings.HasPrefix(rec.Body.String(), prefix) || !strings.HasSuffix(rec.Body.String(), suffix) || !strings.Contains(rec.Body.String(), "id: actual\n: retained\n")) {
						t.Fatalf("unrelated SSE frames or fields changed: %q", rec.Body.String())
					}
					message := decodeOverlay(t, responseData(t, rec.Body.String(), sse))
					result, ok := message["result"].(map[string]any)
					if !ok {
						t.Fatalf("expected result: %v", message)
					}
					switch method {
					case "initialize":
						caps := result["capabilities"].(map[string]any)
						resources := caps["resources"].(map[string]any)
						if resources["subscribe"] != true || resources["listChanged"] != false || caps["extensions"] == nil || result["_meta"] == nil {
							t.Fatalf("capabilities/metadata lost: %v", result)
						}
					case "tools/list":
						tools := result["tools"].([]any)
						meta := tools[0].(map[string]any)["_meta"].(map[string]any)
						ui := meta["ui"].(map[string]any)
						if ui["resourceUri"] != "ui://native/view" || ui["visibility"] == nil || meta["vendor/key"] == nil || result["_meta"] == nil {
							t.Fatalf("tool metadata lost: %v", result)
						}
						if tools[1].(map[string]any)["_meta"].(map[string]any)["ui"].(map[string]any)["resourceUri"] != "ui://upstream/owned" {
							t.Fatal("unmapped upstream UI changed")
						}
					case "resources/read":
						contents := result["contents"].([]any)
						if len(contents) != 1 {
							t.Fatalf("contents = %v", contents)
						}
						content := contents[0].(map[string]any)
						if content["uri"] != "ui://native/view" || content["mimeType"] != overlayMIMEType || content["text"] != app.Assets["mcp-app-view.html"] || len(content) != 3 {
							t.Fatalf("local resource = %v", content)
						}
						if strings.Contains(rec.Body.String(), "private") {
							t.Fatal("upstream error data leaked into local resource")
						}
					}
				})
			}
		}
	}
}

func TestNativeOverlayReadOwnershipAndErrors(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		status     int
		local      bool
		failure    bool
	}{
		{"unlisted missing resource", `{"jsonrpc":"2.0","id":17,"error":{"code":-32002,"message":"missing"}}`, 200, true, false},
		{"upstream lacks resources", `{"jsonrpc":"2.0","id":17,"error":{"code":-32601,"message":"unsupported"}}`, 200, true, false},
		{"unlisted collision", `{"jsonrpc":"2.0","id":17,"result":{"contents":[{"uri":"ui://native/view","text":"upstream"}]}}`, 200, false, true},
		{"protocol auth error", `{"jsonrpc":"2.0","id":17,"error":{"code":-32001,"message":"unauthorized","data":{"scope":"private"}}}`, 200, false, false},
		{"large integer custom error", `{"jsonrpc":"2.0","id":17,"error":{"code":123456789012345678901234567890,"message":""}}`, 200, false, false},
		{"HTTP auth error", `{"jsonrpc":"2.0","id":17,"error":{"code":-32002,"message":"unauthorized"}}`, 401, false, false},
		{"wrong response ID", `{"jsonrpc":"2.0","id":"17","error":{"code":-32002,"message":"missing"}}`, 200, false, false},
	} {
		for _, sse := range []bool{false, true} {
			t.Run(tt.name+"/sse="+strconv.FormatBool(sse), func(t *testing.T) {
				response := tt.body
				if sse {
					response = ": retained\nid: lookup\ndata: " + response + "\n\n"
				}
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					contentType := "application/json"
					if sse {
						contentType = "text/event-stream"
					}
					w.Header().Set("Content-Type", contentType)
					w.WriteHeader(tt.status)
					if _, err := io.WriteString(w, response); err != nil {
						t.Error(err)
					}
				}))
				defer upstream.Close()
				rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "resources/read", "17", `{"uri":"ui://native/view"}`, "key")
				if tt.local {
					if !strings.Contains(rec.Body.String(), "local UI") {
						t.Fatalf("local asset not returned: %s", rec.Body.String())
					}
				} else if tt.failure {
					assertOverlayFailure(t, rec)
				} else if rec.Body.String() != response || rec.Code != tt.status {
					t.Fatalf("upstream response changed: %d %s", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

func TestNativeOverlayRejectsMalformedCorrelatedEnvelopes(t *testing.T) {
	for _, tt := range []struct {
		name, fields string
	}{
		{"ambiguous result and not found", `"jsonrpc":"2.0","result":{"capabilities":{},"tools":[{"name":"target"}]},"error":{"code":-32002,"message":"missing"}`},
		{"neither result nor error", `"jsonrpc":"2.0"`},
		{"wrong version", `"jsonrpc":"1.0","error":{"code":-32002,"message":"missing"}`},
		{"missing version", `"error":{"code":-32002,"message":"missing"}`},
		{"fractional error code", `"jsonrpc":"2.0","error":{"code":-32002.5,"message":"missing"}`},
		{"string error code", `"jsonrpc":"2.0","error":{"code":"-32002","message":"missing"}`},
		{"missing error code", `"jsonrpc":"2.0","error":{"message":"missing"}`},
		{"missing error message", `"jsonrpc":"2.0","error":{"code":-32002}`},
		{"null error message", `"jsonrpc":"2.0","error":{"code":-32002,"message":null}`},
		{"null error", `"jsonrpc":"2.0","error":null`},
	} {
		for _, method := range []string{"initialize", "tools/list", "resources/read"} {
			for _, sse := range []bool{false, true} {
				t.Run(tt.name+"/"+method+"/sse="+strconv.FormatBool(sse), func(t *testing.T) {
					const unrelated = "id: unrelated\ndata: {\"id\":\"other\",\"jsonrpc\":\"1.0\",\"result\":{},\"error\":{\"code\":-32002}}\n\n"
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						response := `{"id":17,` + tt.fields + `}`
						if sse {
							w.Header().Set("Content-Type", "text/event-stream")
							response = unrelated + "id: actual\ndata: " + response + "\n\n"
						} else {
							w.Header().Set("Content-Type", "application/json")
						}
						if _, err := io.WriteString(w, response); err != nil {
							t.Error(err)
						}
					}))
					defer upstream.Close()
					params := "{}"
					if method == "resources/read" {
						params = `{"uri":"ui://native/view"}`
					}
					rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), method, "17", params, "key")
					assertOverlayFailure(t, rec)
					if sse && !strings.HasPrefix(rec.Body.String(), unrelated) {
						t.Fatalf("unrelated malformed frame changed: %q", rec.Body.String())
					}
				})
			}
		}
	}
}

func TestNativeOverlayLeavesUnrelatedMalformedEnvelopesOpaque(t *testing.T) {
	for _, method := range []string{"initialize", "tools/list", "resources/read", "tools/call"} {
		t.Run(method, func(t *testing.T) {
			id := `"different"`
			if method == "tools/call" {
				id = "17"
			}
			response := ` {"id":` + id + `,"result":{},"error":{"code":-32002}} `
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if _, err := io.WriteString(w, response); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), method, "17", `{"uri":"ui://native/view"}`, "key")
			if rec.Body.String() != response {
				t.Fatalf("opaque/unrelated response changed: %q", rec.Body.String())
			}
		})
	}
}

func assertOverlayFailure(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	message := decodeOverlay(t, responseData(t, rec.Body.String(), rec.Header().Get("Content-Type") == "text/event-stream"))
	detail, ok := message["error"].(map[string]any)
	if !ok || detail["code"] != float64(-32603) || detail["message"] != overlayFailure || message["result"] != nil || strings.Contains(rec.Body.String(), "local UI") {
		t.Fatalf("expected safe explicit overlay error, got %s", rec.Body.String())
	}
}

func assertOverlayOmission(t *testing.T, rec *httptest.ResponseRecorder, code string) map[string]any {
	t.Helper()
	message := decodeOverlay(t, responseData(t, rec.Body.String(), rec.Header().Get("Content-Type") == "text/event-stream"))
	result, ok := message["result"].(map[string]any)
	if !ok || message["error"] != nil || rec.Code != http.StatusOK {
		t.Fatalf("ordinary discovery did not survive optional UI omission: %s", rec.Body.String())
	}
	meta, ok := result["_meta"].(map[string]any)
	if !ok {
		t.Fatalf("missing omission diagnostics: %v", result)
	}
	namespace, ok := meta[overlayMetadataKey].(map[string]any)
	if !ok {
		t.Fatalf("missing namespaced diagnostics: %v", meta)
	}
	diagnostics, ok := namespace["diagnostics"].([]any)
	if !ok || len(diagnostics) != 1 {
		t.Fatalf("unexpected diagnostics: %v", namespace)
	}
	diagnostic, ok := diagnostics[0].(map[string]any)
	if !ok || diagnostic["resourceId"] != "view" || diagnostic["code"] != code || len(diagnostic) != 2 {
		t.Fatalf("unexpected or unsafe diagnostic: %v", diagnostic)
	}
	return result
}

func TestNativeOverlayToolConflictsOmitOnlyLocalUI(t *testing.T) {
	for _, tt := range []struct {
		name, tools, code, asset string
	}{
		{"existing UI", `[{"name":"target","_meta":{"ui":{"resourceUri":"ui://upstream/existing"}}}]`, "asset_collision", ""},
		{"deprecated UI", `[{"name":"target","_meta":{"ui/resourceUri":"ui://upstream/deprecated"}}]`, "asset_collision", ""},
		{"upstream output template", `[{"name":"target","_meta":{"openai/outputTemplate":"ui://upstream/template"}}]`, "asset_collision", ""},
		{"invalid upstream UI metadata", `[{"name":"target","_meta":{"ui":null}}]`, "asset_invalid", ""},
		{"duplicate target", `[{"name":"target"},{"name":"target"}]`, "asset_collision", ""},
		{"missing target", `[{"name":"other"}]`, "asset_invalid", ""},
		{"invalid asset", `[{"name":"target"}]`, "asset_invalid", "<html>missing doctype</html>"},
	} {
		for _, sse := range []bool{false, true} {
			t.Run(tt.name+"/sse="+strconv.FormatBool(sse), func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					response := `{"jsonrpc":"2.0","id":17,"result":{"tools":` + tt.tools + `,"_meta":{"upstream":{"private":"upstream-private"}}}}`
					if sse {
						w.Header().Set("Content-Type", "text/event-stream")
						response = "data: " + response + "\n\n"
					} else {
						w.Header().Set("Content-Type", "application/json")
					}
					if _, err := io.WriteString(w, response); err != nil {
						t.Error(err)
					}
				}))
				defer upstream.Close()
				app := overlayApp(upstream.URL)
				if tt.asset != "" {
					app.Assets["mcp-app-view.html"] = tt.asset
				}
				var logs bytes.Buffer
				proxy := NewProxy(nil, slog.New(slog.NewTextHandler(&logs, nil)))
				result := assertOverlayOmission(t, sendOverlay(proxy, app, "tools/list", "17", "{}", "key"), tt.code)
				var originalTools any
				if err := json.Unmarshal([]byte(tt.tools), &originalTools); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(result["tools"], originalTools) {
					t.Fatalf("ordinary tools/upstream UI changed: %v", result["tools"])
				}
				if result["_meta"].(map[string]any)["upstream"] == nil {
					t.Fatal("upstream result metadata was dropped")
				}
				if strings.Contains(logs.String(), "upstream-private") || strings.Contains(logs.String(), "resourceId") || !strings.Contains(logs.String(), "app=native") {
					t.Fatalf("omission diagnostics were not safely logged: %s", logs.String())
				}
			})
		}
	}
}

func TestNativeOverlayInvalidResourceDoesNotSuppressOtherResource(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":17,"result":{"tools":[{"name":"other"}]}}`); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	app := overlayApp(upstream.URL)
	app.MCPApps.Resources = append(app.MCPApps.Resources, manifest.MCPAppResource{
		ID: "other", URI: "ui://native/other", MIMEType: overlayMIMEType,
		AssetKey: "mcp-app-other.html", Tools: []string{"other"},
	})
	app.Assets["mcp-app-other.html"] = "<!doctype html><html><body>second UI</body></html>"
	rec := sendOverlay(overlayProxy(), app, "tools/list", "17", "{}", "key")
	result := assertOverlayOmission(t, rec, "asset_invalid")
	tool := result["tools"].([]any)[0].(map[string]any)
	if tool["_meta"].(map[string]any)["ui"].(map[string]any)["resourceUri"] != "ui://native/other" {
		t.Fatal("valid independent local resource was suppressed")
	}
}

func TestNativeOverlayAddsResourcesCapabilityWithoutServerUIAdvertisement(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":17,"result":{"capabilities":{"tools":{},"experimental":{"vendor":true}},"protocolVersion":"2025-11-25","serverInfo":{"name":"native","version":"1"}}}`); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "initialize", "17", `{"capabilities":{"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}}}`, "key")
	message := decodeOverlay(t, rec.Body.Bytes())
	caps := message["result"].(map[string]any)["capabilities"].(map[string]any)
	if resources, ok := caps["resources"].(map[string]any); !ok || len(resources) != 0 || caps["extensions"] != nil || caps["experimental"] == nil {
		t.Fatalf("unexpected server capabilities: %v", caps)
	}
}

func TestNativeOverlayMatchesExactRequestIDs(t *testing.T) {
	for _, method := range []string{"initialize", "tools/list", "resources/read"} {
		for _, id := range []string{"9007199254740991", "-0", `"\u0072equest"`} {
			t.Run(method+"/"+id, func(t *testing.T) {
				responseID := id
				if strings.HasPrefix(id, `"`) {
					responseID = `"request"`
				} else if id == "-0" {
					responseID = "0"
				}
				payload := `"result":{"capabilities":{}}`
				params := "{}"
				switch method {
				case "tools/list":
					payload = `"result":{"tools":[{"name":"target"}]}`
				case "resources/read":
					payload = `"error":{"code":-32002,"message":"missing"}`
					params = `{"uri":"ui://native/view"}`
				}
				wrong := `event: custom` + "\n" + `data: {"jsonrpc":"2.0","id":` + responseID + `,` + payload + "}\n\n" +
					`data: {"jsonrpc":"2.0","id":9007199254740990,` + payload + "}\n\n"
				serverRequest := `data: {"jsonrpc":"2.0","id":` + responseID + `,"method":"sampling/createMessage","params":{}}` + "\n\n"
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					if _, err := io.WriteString(w, wrong+serverRequest+`data: {"jsonrpc":"2.0","id":`+responseID+`,`+payload+"}\n\n"); err != nil {
						t.Error(err)
					}
				}))
				defer upstream.Close()
				rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), method, id, params, "key")
				if !strings.HasPrefix(rec.Body.String(), wrong+serverRequest) {
					t.Fatalf("unrelated response/server request changed: %q", rec.Body.String())
				}
				want := `"resources":{}`
				switch method {
				case "tools/list":
					want = `"resourceUri":"ui://native/view"`
				case "resources/read":
					want = `"mimeType":"text/html;profile=mcp-app"`
				}
				if !strings.Contains(strings.TrimPrefix(rec.Body.String(), wrong+serverRequest), want) {
					t.Fatalf("matching response not augmented: %q", rec.Body.String())
				}
			})
		}
	}
}

func TestNativeOverlayRequestIDContract(t *testing.T) {
	jsonID := func(value string) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		message, ok := object(data)
		if !ok {
			t.Error("valid overlay request was not forwarded intact")
			return
		}
		payload := `"result":{"capabilities":{}}`
		switch rawString(message["method"]) {
		case "tools/list":
			payload = `"result":{"tools":[{"name":"target"}]}`
		case "resources/read":
			payload = `"error":{"code":-32002,"message":"missing"}`
		}
		response := `{"jsonrpc":"2.0","id":` + string(message["id"]) + `,` + payload + `}`
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			response = "data: " + response + "\n\n"
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		if _, err := io.WriteString(w, response); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	app, proxy := overlayApp(upstream.URL), overlayProxy()
	for _, tt := range []struct {
		name, id string
		valid    bool
	}{
		{"escaped ASCII byte limit", `"` + strings.Repeat(`\u0061`, 256) + `"`, true},
		{"escaped control byte limit", jsonID(strings.Repeat("\x00", 256)), true},
		{"UTF8 byte limit", jsonID(strings.Repeat("é", 128)), true},
		{"escaped UTF8 byte limit", `"` + strings.Repeat(`\u00e9`, 128) + `"`, true},
		{"ASCII byte overflow", jsonID(strings.Repeat("a", 257)), false},
		{"UTF8 byte overflow", jsonID(strings.Repeat("é", 128) + "a"), false},
		{"invalid UTF8", string([]byte{'"', 0xff, '"'}), false},
		{"maximum safe integer", "9007199254740991", true},
		{"minimum safe integer", "-9007199254740991", true},
		{"zero", "0", true},
		{"positive unsafe integer", "9007199254740992", false},
		{"negative unsafe integer", "-9007199254740992", false},
		{"fraction", "1.5", false},
		{"decimal integer", "1.0", false},
		{"exponent", "1e0", false},
		{"null", "null", false},
		{"boolean", "false", false},
		{"object", "{}", false},
		{"array", "[]", false},
		{"missing", "", false},
	} {
		for _, method := range []string{"initialize", "tools/list", "resources/read"} {
			for _, sse := range []bool{false, true} {
				t.Run(tt.name+"/"+method+"/sse="+strconv.FormatBool(sse), func(t *testing.T) {
					idField := ""
					if tt.id != "" {
						idField = `"id":` + tt.id + `,`
					}
					request := `{"jsonrpc":"2.0",` + idField + `"method":` + strconv.Quote(method) +
						`,"params":{"uri":"ui://native/view"}}`
					req := httptest.NewRequest(http.MethodPost, "/native/mcp", strings.NewReader(request))
					if sse {
						req.Header.Set("Accept", "text/event-stream")
					}
					rec := httptest.NewRecorder()
					before := calls.Load()
					proxy.Forward(rec, req, app, "")
					response := rec.Body.String()
					if rec.Header().Get("Content-Type") == "text/event-stream" {
						response = strings.TrimSuffix(strings.TrimPrefix(response, "data: "), "\n\n")
					}
					message := decodeOverlay(t, []byte(response))
					if !tt.valid {
						detail, ok := message["error"].(map[string]any)
						if !ok || rec.Code != http.StatusBadRequest || detail["code"] != float64(-32600) ||
							detail["message"] != "Invalid Request" || message["id"] != nil || calls.Load() != before {
							t.Fatalf("unsupported overlay ID was not safely rejected before forwarding: %d %v", rec.Code, message)
						}
						return
					}
					var wantID any
					if err := json.Unmarshal([]byte(tt.id), &wantID); err != nil {
						t.Fatal(err)
					}
					if rec.Code != http.StatusOK || message["error"] != nil || !reflect.DeepEqual(message["id"], wantID) {
						t.Fatalf("supported ID was not preserved: %d %v", rec.Code, message)
					}
					if method == "resources/read" && (rec.Body.Len() > overlayResponseBytes || !strings.Contains(response, `"contents"`)) {
						t.Fatal("local resource ID/envelope budget was not respected")
					}
				})
			}
		}
	}
}

func TestNativeOverlayConcurrentSessionsDoNotShareOmissions(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tools := `[{"name":"target"}]`
		if r.Header.Get("Mcp-Session-Id") == "conflict" {
			tools = `[{"name":"target","_meta":{"ui":{"resourceUri":"ui://upstream/owned"}}}]`
		}
		if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":17,"result":{"tools":`+tools+`}}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	proxy, app := overlayProxy(), overlayApp(upstream.URL)
	for _, session := range []string{"conflict", "independent"} {
		t.Run(session, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodPost, "/native/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"tools/list"}`))
			req.Header.Set("Mcp-Session-Id", session)
			req.Header.Set("Authorization", "Bearer "+session)
			rec := httptest.NewRecorder()
			proxy.Forward(rec, req, app, "")
			if session == "conflict" {
				result := assertOverlayOmission(t, rec, "asset_collision")
				tool := result["tools"].([]any)[0].(map[string]any)
				if tool["_meta"].(map[string]any)["ui"].(map[string]any)["resourceUri"] != "ui://upstream/owned" {
					t.Fatal("upstream-owned association changed")
				}
			} else if !strings.Contains(rec.Body.String(), `"resourceUri":"ui://native/view"`) || strings.Contains(rec.Body.String(), `"diagnostics"`) {
				t.Fatalf("another session's omission leaked: %s", rec.Body.String())
			}
		})
	}
}

func TestNativeOverlayEncodedResourceLimit(t *testing.T) {
	for _, sse := range []bool{false, true} {
		for _, oversized := range []bool{false, true} {
			t.Run("sse="+strconv.FormatBool(sse)+"/oversized="+strconv.FormatBool(oversized), func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					body := `{"jsonrpc":"2.0","id":"request","error":{"code":-32002,"message":"missing"}}`
					if sse {
						w.Header().Set("Content-Type", "text/event-stream")
						body = "id: " + strings.Repeat("x", 400) + "\ndata: " + body + "\n\n"
					} else {
						w.Header().Set("Content-Type", "application/json")
					}
					if _, err := io.WriteString(w, body); err != nil {
						t.Error(err)
					}
				}))
				defer upstream.Close()
				app := overlayApp(upstream.URL)
				if oversized {
					// Under the HTML byte limit, over the response limit after JSON escaping.
					app.Assets["mcp-app-view.html"] = "<!doctype html><html><body>" + strings.Repeat(">", 50000) + "</body></html>"
				} else {
					app.Assets["mcp-app-view.html"] = "<!doctype html><html><body>" + strings.Repeat("x", 100000) + "</body></html>"
				}
				rec := sendOverlay(overlayProxy(), app, "resources/read", `"request"`, `{"uri":"ui://native/view"}`, "key")
				if rec.Body.Len() > overlayResponseBytes {
					t.Fatalf("encoded response exceeds limit: %d", rec.Body.Len())
				}
				message := decodeOverlay(t, responseData(t, rec.Body.String(), sse))
				if oversized && message["error"] == nil {
					t.Fatal("escaped resource exceeds encoded bound but was served")
				}
				if !oversized && message["result"] == nil {
					t.Fatal("valid resource rejected")
				}
			})
		}
	}
}

func TestNativeOverlayResourceBudgetIncludesEscapedIDAndActualSSEFraming(t *testing.T) {
	requestID := `"` + strings.Repeat(`\u0000`, 256) + `"`
	app := overlayApp("http://native.invalid/mcp")
	resource := app.MCPApps.Resources[0]
	asset := "<!doctype html><html><body></body></html>"
	envelope := func(html string) []byte {
		return encode(map[string]any{
			"jsonrpc": "2.0", "id": json.RawMessage(requestID),
			"result": map[string]any{"contents": []any{map[string]string{
				"uri": resource.URI, "mimeType": overlayMIMEType, "text": html,
			}}},
		})
	}
	target := overlayResponseBytes - manifest.SSEFramingBytes
	spare := target - len(envelope(asset))
	app.Assets[resource.AssetKey] = "<!doctype html><html><body>" +
		strings.Repeat(">", spare/6) + strings.Repeat("x", spare%6) + "</body></html>"
	if err := app.ValidateMCPApps(app.Assets); err != nil {
		t.Fatalf("boundary asset must pass admission before native framing checks: %v", err)
	}
	for _, eventIDBytes := range []int{200, 256} {
		t.Run(strconv.Itoa(eventIDBytes), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				response := "id: " + strings.Repeat("e", eventIDBytes) + "\ndata: " +
					`{"jsonrpc":"2.0","id":` + requestID + `,"error":{"code":-32002,"message":"missing"}}` + "\n\n"
				if _, err := io.WriteString(w, response); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			localApp := app
			localApp.UpstreamMCPURL = upstream.URL
			rec := sendOverlay(overlayProxy(), localApp, "resources/read", requestID, `{"uri":"ui://native/view"}`, "key")
			if rec.Body.Len() > overlayResponseBytes {
				t.Fatalf("actual escaped ID/framing exceeded resource budget: %d", rec.Body.Len())
			}
			var data string
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				if strings.HasPrefix(line, "data: ") {
					data = strings.TrimPrefix(line, "data: ")
				}
			}
			message := decodeOverlay(t, []byte(data))
			if eventIDBytes == 200 && message["result"] == nil {
				t.Fatalf("resource that fits actual framing was rejected: %v", message)
			}
			if eventIDBytes == 256 && (message["error"] == nil || message["result"] != nil || strings.Contains(data, `"contents"`)) {
				t.Fatal("resource exceeding actual SSE framing budget was not safely omitted")
			}
		})
	}
}

func TestNativeOverlayRejectsOversizedSSEFraming(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, "id: "+strings.Repeat("x", overlayResponseBytes)+
			"\ndata: "+`{"jsonrpc":"2.0","id":17,"error":{"code":-32002,"message":"missing"}}`+"\n\n"); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	proxy := overlayProxy()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Forward(w, r, overlayApp(upstream.URL), "")
	}))
	defer gateway.Close()
	resp, err := gateway.Client().Post(gateway.URL, "application/json", strings.NewReader(
		`{"jsonrpc":"2.0","id":17,"method":"resources/read","params":{"uri":"ui://native/view"}}`,
	))
	if err != nil {
		// Aborting before any response headers is also a safe failure.
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		return
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	data, readErr := io.ReadAll(resp.Body)
	if readErr == nil || len(data) != 0 {
		t.Fatalf("oversized local SSE frame was not aborted: %d bytes, %v", len(data), readErr)
	}
}

func TestNativeOverlayDoesNotTransformOtherRequests(t *testing.T) {
	for _, request := range []string{
		`{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"target"}}`,
		`{"jsonrpc":"2.0","id":17,"method":"resources/read","params":{"uri":"ui://native/other"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":null,"method":"tools/call","params":{"name":"target"}}`,
		`{"jsonrpc":"2.0","id":"` + strings.Repeat("x", 257) + `","method":"tools/call","params":{"name":"target"}}`,
		`{"jsonrpc":"2.0","id":9007199254740992,"method":"tools/call","params":{"name":"target"}}`,
		`{"jsonrpc":"2.0","id":null,"method":"resources/read","params":{"uri":"ui://native/other"}}`,
	} {
		t.Run(request[:30], func(t *testing.T) {
			const response = " \n{\"jsonrpc\":\"2.0\",\"id\":17,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"raw\"}],\"structuredContent\":{\"ok\":true},\"isError\":true,\"_meta\":{\"secret\":true}}}\n"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, err := io.ReadAll(r.Body)
				if err != nil || string(got) != request {
					t.Errorf("request changed: %q %v", got, err)
				}
				w.Header().Set("Content-Type", "application/json")
				if _, err := io.WriteString(w, response); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rec := httptest.NewRecorder()
			overlayProxy().Forward(rec, httptest.NewRequest(http.MethodPost, "/native/mcp", strings.NewReader(request)), overlayApp(upstream.URL), "")
			if rec.Body.String() != response {
				t.Fatalf("response changed: %q", rec.Body.String())
			}
		})
	}
}

func TestNativeOverlayStreamsUnrelatedEventsAndCancels(t *testing.T) {
	done := make(chan struct{})
	const event = ": heartbeat\r\rid: unrelated\rdata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\r\r"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, event); err != nil {
			t.Error(err)
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	proxy := overlayProxy()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Forward(w, r, overlayApp(upstream.URL), "")
	}))
	defer gateway.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL, strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"initialize"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(event))
	_, readErr := io.ReadFull(resp.Body, got)
	if err := resp.Body.Close(); err != nil {
		t.Error(err)
	}
	cancel()
	if readErr != nil || string(got) != event {
		t.Fatalf("unrelated events not streamed: %q %v", got, readErr)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled overlay request did not cancel upstream")
	}
}
