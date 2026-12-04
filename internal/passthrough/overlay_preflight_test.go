package passthrough

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func readInventoryRequest(t *testing.T, r *http.Request) (json.RawMessage, rawObject, bool) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return nil, nil, false
	}
	message, ok := object(data)
	if !ok || r.Method != http.MethodPost || rawString(message["method"]) != "tools/list" {
		t.Errorf("unexpected inventory request: %s %s", r.Method, data)
	}
	params, _ := object(message["params"])
	return message["id"], params, string(message["id"]) != "17"
}

func writeInventoryReply(w http.ResponseWriter, id json.RawMessage, result map[string]any, sse bool) error {
	data := encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	if !sse {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write(data)
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	parts := strings.SplitN(string(data), ",", 2)
	_, err := io.WriteString(w, ": heartbeat\n\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n"+
		"event: message\nid: preserved\ndata: "+parts[0]+",\ndata: "+parts[1]+"\n\n")
	return err
}

func TestNativeOverlayPreflightDecoratesEveryPublicPage(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(strconv.FormatBool(sse), func(t *testing.T) {
			var internal atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id, params, preflight := readInventoryRequest(t, r)
				if preflight {
					internal.Add(1)
					meta, _ := object(params["_meta"])
					if _, present := meta["progressToken"]; present || rawString(meta["vendor/context"]) != "kept" {
						t.Error("internal discovery did not preserve context independently of public progress")
					}
				}
				result := map[string]any{"_meta": map[string]any{"upstream": true}}
				switch rawString(params["cursor"]) {
				case "":
					result["tools"] = []any{
						map[string]any{"name": "target", "description": "mapped", "_meta": map[string]any{"vendor": true}},
						map[string]any{"name": "ordinary"},
					}
					result["nextCursor"] = "page2"
				case "page2":
					result["tools"] = []any{map[string]any{"name": "late_target"}}
				default:
					t.Error("unexpected cursor")
				}
				if err := writeInventoryReply(w, id, result, sse); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			proxy, app := overlayProxy(), overlayApp(upstream.URL)
			app.MCPApps.Resources[0].Tools = []string{"target", "late_target"}
			for i, cursor := range []string{"", "page2"} {
				params := `{"_meta":{"progressToken":"public-progress","vendor/context":"kept"}`
				if cursor != "" {
					params += `,"cursor":` + strconv.Quote(cursor)
				}
				rec := sendOverlay(proxy, app, "tools/list", "17", params+"}", "key")
				if internal.Load() != int32((i+1)*2) {
					t.Fatalf("every public page must validate the complete two-page inventory: %d", internal.Load())
				}
				result := decodeOverlay(t, responseData(t, rec.Body.String(), sse))["result"].(map[string]any)
				if sse && strings.Count(rec.Body.String(), ": heartbeat") != 1 {
					t.Fatal("internal inventory events leaked into the public stream")
				}
				tools := result["tools"].([]any)
				first := tools[0].(map[string]any)
				if first["_meta"].(map[string]any)["ui"].(map[string]any)["resourceUri"] != "ui://native/view" {
					t.Fatal("valid mapped tool on this public page was not decorated")
				}
				if result["_meta"].(map[string]any)["upstream"] != true {
					t.Fatal("public upstream metadata was lost")
				}
				if cursor == "" && (len(tools) != 2 || result["nextCursor"] != "page2" ||
					tools[1].(map[string]any)["name"] != "ordinary" || first["description"] != "mapped") {
					t.Fatalf("public first-page contents/cursor changed: %v", result)
				}
				if cursor != "" && (len(tools) != 1 || result["nextCursor"] != nil || first["name"] != "late_target") {
					t.Fatalf("public terminal-page contents changed: %v", result)
				}
			}
		})
	}
}

func TestNativeOverlayPreflightDecodedBudgetAcrossCompressedPages(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		t.Run(strconv.FormatBool(overflow), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id, params, internal := readInventoryRequest(t, r)
				result := map[string]any{"tools": []any{map[string]any{"name": "target"}}, "nextCursor": "page2"}
				if !internal {
					if err := writeInventoryReply(w, id, result, false); err != nil {
						t.Error(err)
					}
					return
				}
				target := 1 << 20
				if rawString(params["cursor"]) != "" {
					result["tools"] = []any{map[string]any{"name": "other"}}
					delete(result, "nextCursor")
					if overflow {
						target++
					}
				}
				result["_meta"] = map[string]any{"padding": ""}
				envelope := map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
				size := len(encode(envelope))
				result["_meta"] = map[string]any{"padding": strings.Repeat("x", target-size)}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				writer := gzip.NewWriter(w)
				if _, err := writer.Write(encode(envelope)); err != nil {
					// The overflow case may close the response as soon as its
					// decoded byte budget is exhausted.
					if !overflow {
						t.Error(err)
					}
				}
				if err := writer.Close(); err != nil && !overflow {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "tools/list", "17", "{}", "key")
			if overflow {
				assertOverlayOmission(t, rec, "asset_invalid")
			} else if !strings.Contains(rec.Body.String(), `"resourceUri":"ui://native/view"`) {
				t.Fatalf("complete inventory at the decoded 2MiB boundary was rejected: %s", rec.Body.String())
			}
		})
	}
}

func TestNativeOverlayPreflightRejectsUnknownOrAmbiguousInventory(t *testing.T) {
	for _, scenario := range []string{"duplicate", "missing", "later UI collision", "changed public tool", "cursor loop", "cursor overflow", "page overflow", "tool overflow", "decoded overflow", "auth error", "wrong ID"} {
		t.Run(scenario, func(t *testing.T) {
			var internal atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id, params, preflight := readInventoryRequest(t, r)
				result := map[string]any{
					"tools":      []any{map[string]any{"name": "target"}},
					"nextCursor": "page2", "_meta": map[string]any{"upstream": true},
				}
				if preflight {
					page := internal.Add(1)
					cursor := rawString(params["cursor"])
					if cursor != "" {
						result["tools"] = []any{map[string]any{"name": "ordinary"}}
						delete(result, "nextCursor")
					}
					switch scenario {
					case "duplicate":
						if cursor != "" {
							result["tools"] = []any{map[string]any{"name": "target"}}
						}
					case "later UI collision":
						if cursor != "" {
							result["tools"] = []any{map[string]any{"name": "late_target",
								"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://upstream/owned"}}}}
						}
					case "changed public tool":
						if cursor == "" {
							result["tools"] = []any{map[string]any{"name": "target", "description": "changed"}}
						}
					case "cursor loop":
						result["nextCursor"] = "page2"
					case "cursor overflow":
						result["nextCursor"] = strings.Repeat("x", 513)
					case "page overflow":
						result["nextCursor"] = "page" + strconv.Itoa(int(page+1))
					case "tool overflow":
						if cursor != "" {
							var tools []any
							for i := 0; i < 512; i++ {
								tools = append(tools, map[string]any{"name": "other" + strconv.Itoa(i)})
							}
							result["tools"] = tools
						}
					case "decoded overflow":
						result["_meta"] = map[string]any{"padding": strings.Repeat("x", 2<<20)}
					case "auth error":
						w.WriteHeader(http.StatusUnauthorized)
						return
					case "wrong ID":
						id = encode("unrelated")
					}
				}
				if err := writeInventoryReply(w, id, result, false); err != nil && scenario != "decoded overflow" {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			app := overlayApp(upstream.URL)
			if scenario == "missing" {
				app.MCPApps.Resources[0].Tools = []string{"target", "missing"}
			}
			if scenario == "later UI collision" {
				app.MCPApps.Resources[0].Tools = []string{"target", "late_target"}
			}
			rec := sendOverlay(overlayProxy(), app, "tools/list", "17", "{}", "key")
			code := "asset_invalid"
			if scenario == "duplicate" || scenario == "later UI collision" {
				code = "asset_collision"
			}
			result := assertOverlayOmission(t, rec, code)
			tools := result["tools"].([]any)
			if len(tools) != 1 || tools[0].(map[string]any)["name"] != "target" ||
				tools[0].(map[string]any)["_meta"] != nil || result["nextCursor"] != "page2" ||
				result["_meta"].(map[string]any)["upstream"] != true {
				t.Fatalf("failed preflight must preserve ordinary public discovery: %v", result)
			}
			wantPages := int32(2)
			switch scenario {
			case "cursor overflow", "decoded overflow", "auth error", "wrong ID":
				wantPages = 1
			case "page overflow":
				wantPages = 16
			}
			if internal.Load() != wantPages {
				t.Fatalf("internal reads exceeded or missed the bound: %d, want %d", internal.Load(), wantPages)
			}
		})
	}
}

func TestNativeOverlayPreflightAcceptsBoundaryInventories(t *testing.T) {
	for _, boundary := range []string{"16 pages", "512 tools", "512 byte cursor"} {
		t.Run(boundary, func(t *testing.T) {
			var internal atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id, params, preflight := readInventoryRequest(t, r)
				result := map[string]any{"tools": []any{map[string]any{"name": "target"}}, "nextCursor": "page2"}
				if preflight {
					page := int(internal.Add(1))
					if rawString(params["cursor"]) != "" {
						result["tools"] = []any{map[string]any{"name": "other" + strconv.Itoa(page)}}
					}
					switch boundary {
					case "16 pages":
						if page == 16 {
							delete(result, "nextCursor")
						} else {
							result["nextCursor"] = "page" + strconv.Itoa(page+1)
						}
					case "512 tools":
						if page == 2 {
							var tools []any
							for i := 0; i < 511; i++ {
								tools = append(tools, map[string]any{"name": "other" + strconv.Itoa(i)})
							}
							result["tools"] = tools
							delete(result, "nextCursor")
						}
					case "512 byte cursor":
						if page == 1 {
							result["nextCursor"] = strings.Repeat("c", 512)
						} else {
							delete(result, "nextCursor")
						}
					}
				}
				if err := writeInventoryReply(w, id, result, false); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "tools/list", "17", "{}", "key")
			if !strings.Contains(rec.Body.String(), `"resourceUri":"ui://native/view"`) || strings.Contains(rec.Body.String(), `"diagnostics"`) {
				t.Fatalf("valid inventory at the supported boundary lost Apps: %s", rec.Body.String())
			}
		})
	}
}

func TestNativeOverlayPreflightUsesIsolatedUpstreamContext(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, params, _ := readInventoryRequest(t, r)
		session := r.Header.Get("Mcp-Session-Id")
		if r.Header.Get("Authorization") != "Bearer upstream-"+session || r.Header.Get("Cookie") != "" ||
			r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Mcp-Protocol-Version") != "2025-11-25" ||
			r.URL.RequestURI() != "/mcp?server=yes&client=yes" {
			t.Errorf("public/preflight upstream credential, session, or endpoint context was not isolated: %s", session)
		}
		w.Header().Set("Mcp-Session-Id", session)
		result := map[string]any{"tools": []any{map[string]any{"name": "target"}}, "nextCursor": "page2"}
		if rawString(params["cursor"]) != "" {
			delete(result, "nextCursor")
			name := "other"
			if session == "collision" {
				name = "target"
			}
			result["tools"] = []any{map[string]any{"name": name}}
		}
		if err := writeInventoryReply(w, id, result, false); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(upstream.Close)
	transport := proxyRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.GetBody != nil {
			t.Error("discovery POST became replayable")
		}
		if r.Header.Get("Accept") == "application/json, text/event-stream" {
			deadline, hasDeadline := r.Context().Deadline()
			if !hasDeadline {
				t.Error("preflight has no overall deadline")
			}
			if remaining := time.Until(deadline); remaining <= 0 || remaining > time.Minute {
				t.Error("preflight exceeded its overall deadline")
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	proxy := NewProxy(transport, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, session := range []string{"valid", "collision"} {
		t.Run(session, func(t *testing.T) {
			t.Parallel()
			app := overlayApp(upstream.URL + "/mcp?server=yes")
			app.UpstreamCredentialEnv = "server-token"
			req := httptest.NewRequest(http.MethodPost, "/native/mcp?client=yes", strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"tools/list"}`))
			req.Header.Set("Authorization", "Bearer gateway-"+session)
			req.Header.Set("Cookie", "gateway-session=private")
			req.Header.Set("Proxy-Authorization", "Basic private")
			req.Header.Set("Mcp-Session-Id", session)
			req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			rec := httptest.NewRecorder()
			proxy.Forward(rec, req, app, "upstream-"+session)
			if session == "collision" {
				assertOverlayOmission(t, rec, "asset_collision")
			} else if !strings.Contains(rec.Body.String(), `"resourceUri":"ui://native/view"`) {
				t.Fatalf("another caller's inventory contaminated valid Apps: %s", rec.Body.String())
			}
		})
	}
}

func TestNativeOverlayPreflightCancelsWithCaller(t *testing.T) {
	cancelled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _, internal := readInventoryRequest(t, r)
		if internal {
			<-r.Context().Done()
			close(cancelled)
			return
		}
		if err := writeInventoryReply(w, id, map[string]any{"tools": []any{map[string]any{"name": "target"}}, "nextCursor": "page2"}, false); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/native/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"tools/list"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	overlayProxy().Forward(rec, req, overlayApp(upstream.URL), "")
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("caller cancellation did not stop internal inventory discovery")
	}
	if strings.Contains(rec.Body.String(), `"resourceUri"`) {
		t.Fatal("cancelled inventory discovery emitted an unvalidated association")
	}
}

func TestNativeOverlayOriginalAuthErrorDoesNotPreflight(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			const response = `{"jsonrpc":"2.0","id":17,"error":{"code":-32001,"message":"unauthorized"}}`
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("WWW-Authenticate", `Bearer realm="upstream"`)
				w.WriteHeader(status)
				if _, err := io.WriteString(w, response); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "tools/list", "17", "{}", "key")
			if calls.Load() != 1 || rec.Code != status || rec.Body.String() != response ||
				rec.Header().Get("WWW-Authenticate") != `Bearer realm="upstream"` {
				t.Fatal("original auth refusal was replaced or initiated synthetic discovery")
			}
		})
	}
}

func TestNativeOverlayPreflightDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Add(1)
	}))
	defer other.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _, internal := readInventoryRequest(t, r)
		if internal {
			w.Header().Set("Location", other.URL)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		if err := writeInventoryReply(w, id, map[string]any{"tools": []any{map[string]any{"name": "target"}}, "nextCursor": "page2"}, false); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	rec := sendOverlay(overlayProxy(), overlayApp(upstream.URL), "tools/list", "17", "{}", "key")
	assertOverlayOmission(t, rec, "asset_invalid")
	if redirected.Load() != 0 {
		t.Fatal("internal discovery followed a redirect")
	}
}
