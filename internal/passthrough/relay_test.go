package passthrough

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

func TestRelayCallResultPreservesFullResult(t *testing.T) {
	t.Parallel()
	want := &mcp.CallToolResult{
		Meta: mcp.Meta{"vendor/ui": map[string]any{"resource": "ui://native/view"}},
		Content: []mcp.Content{
			&mcp.TextContent{Text: "refused"},
			&mcp.ImageContent{Data: []byte("image"), MIMEType: "image/png"},
		},
		StructuredContent: map[string]any{"reason": "refused"},
		IsError:           true,
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "upstream", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return want, nil
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	defer upstream.Close()
	app := manifest.App{Name: "native", UpstreamMCPURL: upstream.URL}
	tool := manifest.Tool{Name: "local", Type: manifest.ToolTypePassthrough, UpstreamToolName: "upstream"}
	relay := New(upstream.Client())
	got, err := relay.CallResult(context.Background(), app, tool, map[string]any{}, "")
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("full result changed:\ngot  %s\nwant %s", gotJSON, wantJSON)
	}
	legacy, err := relay.Call(context.Background(), app, tool, map[string]any{}, "")
	if err != nil || len(legacy) < len("refused\n") || legacy[:len("refused\n")] != "refused\n" {
		t.Fatalf("legacy flattening changed: %q, %v", legacy, err)
	}
}

func TestRelayCallRoundTrip(t *testing.T) {
	t.Parallel()

	upstreamServer := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "0.0.1"}, nil)
	mcp.AddTool(upstreamServer, &mcp.Tool{
		Name: "echo_public",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, params struct {
		Name string `json:"name"`
	}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "hello " + params.Name},
			},
		}, nil, nil
	})

	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return upstreamServer
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	}))
	defer upstream.Close()

	relay := New(upstream.Client())
	got, err := relay.Call(context.Background(), manifest.App{
		Name:           "demo",
		UpstreamMCPURL: upstream.URL,
	}, manifest.Tool{
		Name:             "relay_echo",
		Type:             manifest.ToolTypePassthrough,
		UpstreamToolName: "echo_public",
	}, map[string]any{
		"name": "alice",
	}, "")
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if got != "hello alice" {
		t.Fatalf("Call() = %q, want %q", got, "hello alice")
	}
}

func TestRelayCallInjectsBearerCredential(t *testing.T) {
	t.Parallel()

	var gotAuth string
	upstreamServer := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "0.0.1"}, nil)
	mcp.AddTool(upstreamServer, &mcp.Tool{
		Name: "whoami",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})

	mux := http.NewServeMux()
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return upstreamServer
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		handler.ServeHTTP(w, r)
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	relay := New(upstream.Client())
	_, err := relay.Call(context.Background(), manifest.App{
		Name:           "demo",
		UpstreamMCPURL: upstream.URL,
	}, manifest.Tool{
		Name:             "relay_whoami",
		Type:             manifest.ToolTypePassthrough,
		UpstreamToolName: "whoami",
	}, map[string]any{}, "s3cr3t")
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if want := "Bearer s3cr3t"; gotAuth != want {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, want)
	}
}
