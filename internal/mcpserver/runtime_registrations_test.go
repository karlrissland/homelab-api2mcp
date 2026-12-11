package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"

	"github.com/karlrissland/homelab-api2mcp/internal/adminapi"
	"github.com/karlrissland/homelab-api2mcp/internal/discovery"
	"github.com/karlrissland/homelab-api2mcp/internal/keys"
	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
	"github.com/karlrissland/homelab-api2mcp/internal/passthrough"
	"github.com/karlrissland/homelab-api2mcp/internal/render"
)

func TestInstalledMappedResultsResourcesTierAndWithdrawal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	backend := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "1"}, nil)
	backend.AddTool(&mcp.Tool{Name: "actual_read", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			return &mcp.CallToolResult{IsError: true, Meta: mcp.Meta{"reason": "refused"},
				StructuredContent: map[string]any{"refused": true},
				Content: []mcp.Content{&mcp.TextContent{Text: "refused"}, &mcp.ImageContent{
					Data: []byte("image"), MIMEType: "image/png",
				}}}, nil
		})
	upstreamHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return backend }, nil)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-token" {
			t.Error("registration used the wrong upstream credential")
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		upstreamHandler.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	app := manifest.App{
		Name: "installed", Mode: "mapped", UpstreamMCPURL: upstream.URL, UpstreamCredentialEnv: "token",
		Tools: []manifest.Tool{
			{Name: "read", Type: manifest.ToolTypePassthrough, Tier: manifest.TierUser, UpstreamToolName: "actual_read"},
			{Name: "admin_read", Type: manifest.ToolTypePassthrough, Tier: manifest.TierAdmin, UpstreamToolName: "actual_read"},
		},
		MCPApps: &manifest.MCPApps{SchemaVersion: 1, Resources: []manifest.MCPAppResource{
			{ID: "user", URI: "ui://installed/user", MIMEType: manifest.MCPAppMIMEType,
				AssetKey: "mcp-app-user.html", Tools: []string{"read"}},
			{ID: "admin", URI: "ui://installed/admin", MIMEType: manifest.MCPAppMIMEType,
				AssetKey: "mcp-app-admin.html", Tools: []string{"admin_read"}},
		}},
		Assets: map[string]string{
			"mcp-app-user.html":  "<!DOCTYPE html><html>user</html>",
			"mcp-app-admin.html": "<!DOCTYPE html><html>admin</html>",
		},
	}
	cm, err := discovery.BuildConfigMap("apps", "installed-mcp2rest", app)
	if err != nil {
		t.Fatal(err)
	}
	cm.UID, cm.ResourceVersion = "registration-uid", "1"
	owner := manifest.RegistrationOwner{App: "installed", NamespaceUID: "namespace-uid", Release: "installed",
		InstallationUID: "installation-uid", RegistrationID: "main"}
	cm.Labels["app.kubernetes.io/managed-by"] = "hlctl"
	cm.Annotations = map[string]string{
		"mcp2rest.homelab.dev/registration-api-version": "1",
		"hlctl.homelab.dev/app":                         owner.App, "hlctl.homelab.dev/instance": "",
		"hlctl.homelab.dev/namespace-uid": owner.NamespaceUID, "hlctl.homelab.dev/release": owner.Release,
		"hlctl.homelab.dev/installation-uid": owner.InstallationUID, "hlctl.homelab.dev/registration-id": owner.RegistrationID,
	}
	client := kubernetesfake.NewSimpleClientset(cm, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "installed-mcp-keys", Namespace: "mcp2rest"},
		Data:       map[string][]byte{"token": []byte("upstream-token")},
	})
	table, err := discovery.New(client)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- table.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitForDiscoveredApp(t, table, "installed")
	creds := mustCreds(t, client)
	if err := creds.Reload(ctx, table.List()); err != nil {
		t.Fatal(err)
	}
	store := keys.NewStore()
	userKey, err := store.Mint("user", manifest.TierUser)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := keys.NewSecretWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	api, err := adminapi.New(client, table, store, newAgentKeys(t, writer, store), creds)
	if err != nil {
		t.Fatal(err)
	}
	metrics, logger, metricsHandler := testRuntimeObservability(t)
	handler, err := NewRuntimeHandler(table, store, render.New(nil), passthrough.New(upstream.Client()),
		passthrough.NewProxy(upstream.Client().Transport, logger), creds, api,
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), metrics, logger, metricsHandler)
	if err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()
	session := connectHTTPClient(t, gateway.URL+"/installed/mcp", userKey)
	defer func() { _ = session.Close() }()
	if session.InitializeResult().Capabilities.Resources == nil {
		t.Fatal("local Apps resource capability was not advertised")
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == "admin_read" {
			t.Fatal("user discovered admin mapped tool")
		}
		if tool.Name == "read" {
			found = tool.Meta["ui"] != nil
		}
	}
	if !found {
		t.Fatal("mapped UI association missing")
	}
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "ui://installed/user"})
	if err != nil || len(resource.Contents) != 1 || resource.Contents[0].Text != app.Assets["mcp-app-user.html"] {
		t.Fatalf("local UI response = %+v, %v", resource, err)
	}
	if _, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "ui://installed/admin"}); err == nil {
		t.Fatal("user read privileged local UI")
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read"})
	if err != nil || !result.IsError || result.Meta["reason"] != "refused" ||
		result.StructuredContent == nil || len(result.Content) != 2 {
		t.Fatalf("installed mapped result was flattened: %+v, %v", result, err)
	}
	before := calls.Load()
	for _, token := range []string{userKey, ""} {
		anonymous := connectHTTPClient(t, gateway.URL+"/installed/mcp", token)
		denied, err := anonymous.CallTool(ctx, &mcp.CallToolParams{Name: "admin_read"})
		if err != nil || !denied.IsError || calls.Load() != before {
			t.Fatal("guessed admin tool bypassed tier check")
		}
		if err := anonymous.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/installed/admin/mcp", "/installed/mcp/", "/installed%2Fmcp"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer "+userKey)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("alternate route %s status = %d", path, response.Code)
		}
	}
	withdrawn, err := api.DeregisterApp(ctx, adminapi.DeregisterAppParams{
		APIVersion: 1, Namespace: "apps", AppName: "installed", Owner: &owner,
		Expected: &adminapi.RegistrationExpected{UID: string(cm.UID), ResourceVersion: cm.ResourceVersion,
			Generation: manifest.RegistrationGeneration(string(cm.UID), cm.ResourceVersion)},
	})
	if err != nil || !withdrawn.Withdrawn {
		t.Fatalf("installed withdrawal = %+v, %v", withdrawn, err)
	}
	if result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read"}); err == nil && !result.IsError {
		t.Fatal("already-connected client called withdrawn route")
	}
	if calls.Load() != before {
		t.Fatal("withdrawn tool reached upstream")
	}
}

func TestMappedAppsRequestBoundsPreserveAcceptedBodies(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		fail bool
	}{
		{"ordinary", `{"jsonrpc":"2.0","id":1,"method":"resources/read"}`, false},
		{"maximum ID", `{"id":"` + strings.Repeat("x", manifest.RequestIDBytes) + `"}`, false},
		{"maximum escaped ID", `{"id":"` + strings.Repeat(`\u0001`, manifest.RequestIDBytes) + `"}`, false},
		{"overlong ID", `{"id":"` + strings.Repeat("x", manifest.RequestIDBytes+1) + `"}`, true},
		{"maximum integer", `{"id":9007199254740991}`, false},
		{"unsafe integer", `{"id":9007199254740992}`, true},
		{"oversized body", strings.Repeat(" ", (1<<20)+1), true},
		{"malformed preserved for transport", `{"id":`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/installed/mcp", strings.NewReader(tt.body))
			err := guardMappedAppsRequest(req)
			if (err != nil) != tt.fail {
				t.Fatalf("guard error = %v, want failure %v", err, tt.fail)
			}

			if err == nil {
				got, err := io.ReadAll(req.Body)
				if err != nil || string(got) != tt.body {
					t.Fatalf("body changed: %q, %v", got, err)
				}
			}
		})
	}
}

func TestInstalledNativeWithdrawalCancelsHTTPStreamAndFencesStaleDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	upstreamDone := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("withdrawn native route reached upstream")
			http.Error(w, "unexpected call", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Authorization") != "Bearer upstream-token" {
			t.Error("native stream did not use its isolated credential")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
			t.Error(err)
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer upstream.Close()
	app := manifest.App{
		Name: "stream", Mode: "native", UpstreamMCPURL: upstream.URL, UpstreamCredentialEnv: "token",
		MCPApps: &manifest.MCPApps{SchemaVersion: 1, Resources: []manifest.MCPAppResource{{
			ID: "view", URI: "ui://stream/view", MIMEType: manifest.MCPAppMIMEType,
			AssetKey: "mcp-app-view.html", Tools: []string{"read"},
		}}},
		Assets: map[string]string{"mcp-app-view.html": "<!DOCTYPE html><html>static UI</html>"},
	}
	cm, err := discovery.BuildConfigMap("apps", "stream-mcp2rest", app)
	if err != nil {
		t.Fatal(err)
	}
	cm.UID, cm.ResourceVersion = "stream-uid", "1"
	owner := manifest.RegistrationOwner{App: "stream", NamespaceUID: "namespace-uid", Release: "stream",
		InstallationUID: "installation-uid", RegistrationID: "main"}
	if err := discovery.SetOwner(cm, owner); err != nil {
		t.Fatal(err)
	}
	persisted, err := discovery.ParseConfigMap(cm)
	if err != nil {
		t.Fatal(err)
	}
	client := kubernetesfake.NewSimpleClientset(cm, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "stream-mcp-keys", Namespace: "mcp2rest"},
		Data:       map[string][]byte{"token": []byte("upstream-token")},
	})
	table, err := discovery.New(client)
	if err != nil {
		t.Fatal(err)
	}
	table.ApplyConfigMap(*persisted)
	creds := mustCreds(t, client)
	if err := creds.Reload(ctx, table.List()); err != nil {
		t.Fatal(err)
	}
	store := keys.NewStore()
	key, err := store.Mint("stream-reader", manifest.TierUser)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := keys.NewSecretWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	api, err := adminapi.New(client, table, store, newAgentKeys(t, writer, store), creds)
	if err != nil {
		t.Fatal(err)
	}
	metrics, logger, metricsHandler := testRuntimeObservability(t)
	handler, err := NewRuntimeHandler(table, store, render.New(nil), passthrough.New(upstream.Client()),
		passthrough.NewProxy(upstream.Client().Transport, logger), creds, api,
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), metrics, logger, metricsHandler)
	if err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()
	const localRead = `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"ui://stream/view"}}`
	for _, tt := range []struct {
		key    string
		status int
	}{
		{"", http.StatusUnauthorized},
		{"unknown-key", http.StatusUnauthorized},
		{key, http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, "/stream/mcp", strings.NewReader(localRead))
		request.Header.Set("Authorization", "Bearer "+tt.key)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		if rec.Code != tt.status || calls.Load() != 0 {
			t.Fatalf("local UI admission: status=%d, upstream calls=%d", rec.Code, calls.Load())
		}
		if tt.status == http.StatusOK && !strings.Contains(rec.Body.String(), "static UI") {
			t.Fatalf("local UI missing: %s", rec.Body.String())
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway.URL+"/stream/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Accept", "text/event-stream")
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", response.StatusCode)
	}
	ack, err := api.DeregisterApp(ctx, adminapi.DeregisterAppParams{
		APIVersion: 1, Namespace: "apps", AppName: app.Name, Owner: &owner,
		Expected: &adminapi.RegistrationExpected{UID: string(cm.UID), ResourceVersion: cm.ResourceVersion,
			Generation: persisted.Registration.Generation},
	})
	if err != nil || !ack.Withdrawn || ack.InFlight != 0 {
		t.Fatalf("native stream withdrawal = %+v, %v", ack, err)
	}
	select {
	case <-upstreamDone:
	case <-ctx.Done():
		t.Fatal("gateway cancellation did not reach the disposable upstream stream")
	}
	table.ApplyConfigMap(*persisted)
	if err := creds.Reload(ctx, table.List()); err != nil {
		t.Fatal(err)
	}
	late := httptest.NewRecorder()
	lateRequest := httptest.NewRequest(http.MethodPost, "/stream/mcp", strings.NewReader(localRead)).WithContext(ctx)
	lateRequest.Header.Set("Authorization", "Bearer "+key)
	handler.ServeHTTP(late, lateRequest)
	if late.Code == http.StatusOK || calls.Load() != 1 {
		t.Fatalf("stale discovery reopened withdrawn native route: %d, calls=%d", late.Code, calls.Load())
	}
}
