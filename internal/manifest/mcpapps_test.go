package manifest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func testMCPApp() App {
	return App{
		Name: "demo", Mode: "mapped",
		Tools: []Tool{
			{Name: "read", Tier: TierUser, Type: ToolTypeRendered, RequestTemplate: "{}", ResponseTemplate: "ok"},
			{Name: "write", Tier: TierUser, Type: ToolTypeRendered, RequestTemplate: "{}", ResponseTemplate: "ok"},
		},
		MCPApps: &MCPApps{SchemaVersion: 1, Resources: []MCPAppResource{{
			ID: "view", URI: "ui://demo/view", MIMEType: MCPAppMIMEType,
			AssetKey: "mcp-app-view.html", Tools: []string{"read"},
		}}},
		Assets: map[string]string{"mcp-app-view.html": "<!DOCTYPE html><html><body>ok</body></html>"},
	}
}

func TestExplicitModes(t *testing.T) {
	for _, tt := range []struct {
		name string
		mode string
		url  string
		tool bool
		ok   bool
	}{
		{"native", "native", "https://upstream.invalid/mcp", false, true},
		{"native missing URL", "native", "", false, false},
		{"native tools", "native", "https://upstream.invalid/mcp", true, false},
		{"native invalid URL", "native", "/mcp", false, false},
		{"mapped", "mapped", "", true, true},
		{"mapped empty", "mapped", "https://upstream.invalid/mcp", false, false},
		{"unknown", "other", "", true, false},
		{"legacy mapped", "", "", true, true},
		{"legacy native", "", "https://upstream.invalid/mcp", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := App{Name: "demo", Mode: tt.mode, UpstreamMCPURL: tt.url}
			if tt.tool {
				app.Tools = testMCPApp().Tools
			}
			if err := app.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v, want valid %v", err, tt.ok)
			}
		})
	}
}

func TestValidateMCPApps(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*App)
		ok     bool
	}{
		{"valid mapped", func(*App) {}, true},
		{"valid native", func(a *App) {
			a.Mode, a.UpstreamMCPURL, a.Tools = "native", "https://upstream.invalid/mcp", nil
			a.MCPApps.Resources[0].Tools = []string{"upstream_read"}
		}, true},
		{"shared same tier", func(a *App) { a.MCPApps.Resources[0].Tools = []string{"read", "write"} }, true},
		{"mixed tier", func(a *App) {
			a.Tools[1].Tier = TierAdmin
			a.MCPApps.Resources[0].Tools = []string{"read", "write"}
		}, false},
		{"wrong schema", func(a *App) { a.MCPApps.SchemaVersion = 2 }, false},
		{"empty resources", func(a *App) { a.MCPApps.Resources = nil }, false},
		{"invalid ID", func(a *App) { a.MCPApps.Resources[0].ID = "../sensitive-marker" }, false},
		{"non ASCII ID", func(a *App) { a.MCPApps.Resources[0].ID = "vıew" }, false},
		{"wrong URI", func(a *App) { a.MCPApps.Resources[0].URI = "ui://other/view" }, false},
		{"wrong MIME", func(a *App) { a.MCPApps.Resources[0].MIMEType = "text/html" }, false},
		{"wrong key", func(a *App) { a.MCPApps.Resources[0].AssetKey = "other.html" }, false},
		{"unknown public tool", func(a *App) { a.MCPApps.Resources[0].Tools = []string{"upstream_read"} }, false},
		{"no tools", func(a *App) { a.MCPApps.Resources[0].Tools = nil }, false},
		{"duplicate association", func(a *App) { a.MCPApps.Resources[0].Tools = []string{"read", "read"} }, false},
		{"duplicate resource", func(a *App) {
			a.MCPApps.Resources = append(a.MCPApps.Resources, a.MCPApps.Resources[0])
		}, false},
		{"cross resource association", func(a *App) {
			a.MCPApps.Resources = append(a.MCPApps.Resources, MCPAppResource{
				ID: "other", URI: "ui://demo/other", MIMEType: MCPAppMIMEType,
				AssetKey: "mcp-app-other.html", Tools: []string{"read"},
			})
			a.Assets["mcp-app-other.html"] = "<!doctype html>other"
		}, false},
		{"missing asset", func(a *App) { delete(a.Assets, "mcp-app-view.html") }, false},
		{"extra asset", func(a *App) { a.Assets["extra"] = "sensitive-marker" }, false},
		{"empty asset", func(a *App) { a.Assets["mcp-app-view.html"] = "" }, false},
		{"invalid UTF8", func(a *App) { a.Assets["mcp-app-view.html"] = "<!doctype html>\xff" }, false},
		{"missing doctype", func(a *App) { a.Assets["mcp-app-view.html"] = "<html>sensitive-marker</html>" }, false},
		{"legacy doctype", func(a *App) { a.Assets["mcp-app-view.html"] = `<!DOCTYPE HTML PUBLIC "legacy">` }, false},
		{"doctype prefix attack", func(a *App) { a.Assets["mcp-app-view.html"] = "<!doctype htmlish>" }, false},
		{"decoded limit", func(a *App) {
			a.Assets["mcp-app-view.html"] = "<!doctype html>" + strings.Repeat("x", HTMLBytes-len("<!doctype html>"))
		}, true},
		{"decoded overflow", func(a *App) {
			a.Assets["mcp-app-view.html"] = "<!doctype html>" + strings.Repeat("x", HTMLBytes)
		}, false},
		{"escaped response overflow", func(a *App) {
			a.Assets["mcp-app-view.html"] = "<!doctype html>" + strings.Repeat("<", 50000)
		}, false},
		{"absent overlay", func(a *App) { a.MCPApps, a.Assets = nil, nil }, true},
		{"orphan assets", func(a *App) { a.MCPApps = nil }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := testMCPApp()
			tt.change(&app)
			err := app.ValidateMCPApps(app.Assets)
			if (err == nil) != tt.ok {
				t.Fatalf("ValidateMCPApps() = %v, want valid %v", err, tt.ok)
			}
			if err != nil && !errors.Is(err, ErrAssetInvalid) && !errors.Is(err, ErrLimitExceeded) {
				t.Fatalf("unsafe diagnostic: %v", err)
			}
		})
	}
}

func TestRegistrationOwnerAndGeneration(t *testing.T) {
	owner := RegistrationOwner{
		App: "demo", NamespaceUID: "Opaque:UID/value", Release: "release",
		InstallationUID: "install", RegistrationID: "registration",
	}
	for _, tt := range []struct {
		name   string
		change func(*RegistrationOwner)
		ok     bool
	}{
		{"valid empty instance", func(*RegistrationOwner) {}, true},
		{"valid instance", func(o *RegistrationOwner) { o.Instance = "second" }, true},
		{"missing app", func(o *RegistrationOwner) { o.App = "" }, false},
		{"missing namespace", func(o *RegistrationOwner) { o.NamespaceUID = "" }, false},
		{"missing release", func(o *RegistrationOwner) { o.Release = "" }, false},
		{"missing installation", func(o *RegistrationOwner) { o.InstallationUID = "" }, false},
		{"missing registration", func(o *RegistrationOwner) { o.RegistrationID = "" }, false},
		{"maximum canonical registration", func(o *RegistrationOwner) { o.RegistrationID = "a" + strings.Repeat("0", 62) }, true},
		{"single letter registration", func(o *RegistrationOwner) { o.RegistrationID = "a" }, true},
		{"hyphenated registration", func(o *RegistrationOwner) { o.RegistrationID = "app-12-" }, true},
		{"overlong registration", func(o *RegistrationOwner) { o.RegistrationID = "a" + strings.Repeat("0", 63) }, false},
		{"uppercase registration", func(o *RegistrationOwner) { o.RegistrationID = "App" }, false},
		{"numeric registration prefix", func(o *RegistrationOwner) { o.RegistrationID = "1-app" }, false},
		{"underscore registration", func(o *RegistrationOwner) { o.RegistrationID = "app_id" }, false},
		{"punctuated registration", func(o *RegistrationOwner) { o.RegistrationID = "app.id" }, false},
		{"whitespace app", func(o *RegistrationOwner) { o.App = " demo" }, false},
		{"whitespace namespace", func(o *RegistrationOwner) { o.NamespaceUID = "uid\n" }, false},
		{"whitespace instance", func(o *RegistrationOwner) { o.Instance = "\u00a0" }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := owner
			tt.change(&changed)
			if err := changed.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v, want valid %v", err, tt.ok)
			}
		})
	}
	generation := RegistrationGeneration("uid", "rv")
	for _, identifiers := range [][2]string{{"", ""}, {"", "rv"}, {"uid", ""}} {
		if got := RegistrationGeneration(identifiers[0], identifiers[1]); got != "" {
			t.Fatalf("missing persisted identifier generated token %q", got)
		}
	}
	if generation != RegistrationGeneration("uid", "rv") ||
		generation == RegistrationGeneration("other", "rv") ||
		generation == RegistrationGeneration("uid", "other") ||
		RegistrationGeneration("ab", "c") == RegistrationGeneration("a", "bc") {
		t.Fatal("generation is not stably bound to both UID and resourceVersion")
	}
	app := testMCPApp()
	app.Registration = &RegistrationIdentity{Owner: owner, UID: "private-uid", Generation: generation}
	app.Diagnostics = []string{"private-diagnostic"}
	encoded, err := json.Marshal(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-uid", generation, "private-diagnostic", "<!DOCTYPE", "Opaque:UID"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("runtime data %q leaked into manifest JSON", private)
		}
	}
	encodedOwner, err := json.Marshal(owner)
	if err != nil {
		t.Fatal(err)
	}
	if string(encodedOwner) != `{"app":"demo","instance":"","namespaceUID":"Opaque:UID/value","release":"release","installationUID":"install","registrationID":"registration"}` {
		t.Fatalf("owner JSON contract changed: %s", encodedOwner)
	}
}

func TestMCPAppsValidationErrorKinds(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*App)
		want   error
	}{
		{"invalid HTML", func(a *App) { a.Assets["mcp-app-view.html"] = "private-marker" }, ErrAssetInvalid},
		{"HTML limit", func(a *App) {
			a.Assets["mcp-app-view.html"] = "<!doctype html>" + strings.Repeat("x", HTMLBytes)
		}, ErrLimitExceeded},
		{"response limit", func(a *App) {
			a.Assets["mcp-app-view.html"] = "<!doctype html>" + strings.Repeat("<", 50000)
		}, ErrLimitExceeded},
		{"duplicate mapping", func(a *App) {
			a.MCPApps.Resources[0].Tools = []string{"read", "read"}
		}, ErrMCPAppsCollision},
		{"duplicate ID", func(a *App) {
			a.MCPApps.Resources = append(a.MCPApps.Resources, a.MCPApps.Resources[0])
		}, ErrMCPAppsCollision},
		{"duplicate URI", func(a *App) {
			other := a.MCPApps.Resources[0]
			other.ID = "other"
			a.MCPApps.Resources = append(a.MCPApps.Resources, other)
		}, ErrMCPAppsCollision},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := testMCPApp()
			tt.change(&app)
			err := app.ValidateMCPApps(app.Assets)
			if !errors.Is(err, tt.want) || strings.Contains(err.Error(), "private-marker") {
				t.Fatalf("ValidateMCPApps() = %v, want safe %v", err, tt.want)
			}
			if tt.want == ErrMCPAppsCollision && !errors.Is(err, ErrAssetInvalid) {
				t.Fatal("collision must also classify as an invalid asset declaration")
			}
		})
	}
}

func TestMCPAppsReservesEscapedIDAndSSEFraming(t *testing.T) {
	app := testMCPApp()
	resource := app.MCPApps.Resources[0]
	worstID := strings.Repeat("\x01", RequestIDBytes)
	responseSize := func(html string) int {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": worstID,
			"result": map[string]any{"contents": []map[string]string{{
				"uri": resource.URI, "mimeType": resource.MIMEType, "text": html,
			}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(encoded) + SSEFramingBytes
	}
	const prefix = "<!doctype html>"
	remaining := ResourceResponseBytes - responseSize(prefix)
	html := prefix + strings.Repeat("<", remaining/6) + strings.Repeat("x", remaining%6)
	if len(html) > HTMLBytes || responseSize(html) != ResourceResponseBytes {
		t.Fatal("response boundary fixture is invalid")
	}
	app.Assets[resource.AssetKey] = html
	if err := app.ValidateMCPApps(app.Assets); err != nil {
		t.Fatalf("exact framed response budget rejected: %v", err)
	}
	app.Assets[resource.AssetKey] = html + "x"
	if err := app.ValidateMCPApps(app.Assets); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("response exceeding framed budget by one byte was accepted: %v", err)
	}
}
