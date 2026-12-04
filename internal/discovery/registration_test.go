package discovery

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
	"k8s.io/apimachinery/pkg/types"
)

func overlayApp() manifest.App {
	return manifest.App{
		Name: "demo", Mode: "mapped",
		Namespace: "not-persisted", MCPEndpointPath: "/private/mcp", MCPInternalURL: "http://private.invalid",
		Tools: []manifest.Tool{{Name: "read", Tier: manifest.TierUser, Type: manifest.ToolTypeRendered, RequestTemplate: "{}", ResponseTemplate: "ok"}},
		MCPApps: &manifest.MCPApps{SchemaVersion: 1, Resources: []manifest.MCPAppResource{{
			ID: "view", URI: "ui://demo/view", MIMEType: manifest.MCPAppMIMEType,
			AssetKey: "mcp-app-view.html", Tools: []string{"read"},
		}}},
		Assets: map[string]string{"mcp-app-view.html": "<!doctype html><html>private-body</html>"},
	}
}

func installedOwner() manifest.RegistrationOwner {
	return manifest.RegistrationOwner{
		App: "demo", NamespaceUID: "opaque:namespace/UID", Release: "demo",
		InstallationUID: "installation", RegistrationID: "registration",
	}
}

func TestInstalledOverlayRoundTripAndIsolation(t *testing.T) {
	app := overlayApp()
	app.Registration = &manifest.RegistrationIdentity{Owner: installedOwner(), UID: "untrusted", ResourceVersion: "untrusted"}
	cm, err := BuildConfigMap("apps", "demo-tools", app)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-body", "not-persisted", "/private/mcp", "private.invalid", "untrusted", "opaque:namespace"} {
		if strings.Contains(cm.Data[manifestYAMLKey], private) {
			t.Fatalf("runtime field persisted in YAML: %s", private)
		}
		if strings.Contains(cm.Data[manifestYAMLKey], "namespace:") {
			t.Fatal("namespace field persisted in YAML")
		}
	}
	if cm.Data["mcp-app-view.html"] != app.Assets["mcp-app-view.html"] {
		t.Fatal("HTML body was modified")
	}
	cm.UID, cm.ResourceVersion = types.UID("actual-uid"), "actual-version"
	parsed, err := ParseConfigMap(cm)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Registration == nil || parsed.Registration.UID != "actual-uid" ||
		parsed.Registration.ResourceVersion != "actual-version" ||
		parsed.Registration.ConfigMapName != cm.Name ||
		parsed.Registration.Owner != installedOwner() ||
		parsed.Registration.Generation != manifest.RegistrationGeneration("actual-uid", "actual-version") ||
		parsed.Namespace != "apps" {
		t.Fatalf("incorrect runtime identity: %+v", parsed)
	}
	parsed.Diagnostics = []string{"safe"}
	table := &Table{routes: map[string]*manifest.App{"demo": parsed}}
	got, _ := table.Get("demo")
	for _, copied := range []*manifest.App{got, table.List()[0]} {
		copied.Assets["mcp-app-view.html"] = "changed"
		copied.MCPApps.Resources[0].Tools[0] = "changed"
		copied.MCPApps.Resources[0].URI = "changed"
		copied.MCPApps.SchemaVersion = 2
		copied.Diagnostics[0] = "changed"
		copied.Registration.Owner.NamespaceUID = "changed"
		copied.Registration.Generation = "changed"
	}
	again, _ := table.Get("demo")
	if again.Assets["mcp-app-view.html"] != app.Assets["mcp-app-view.html"] ||
		again.MCPApps.Resources[0].Tools[0] != "read" ||
		again.MCPApps.Resources[0].URI != "ui://demo/view" ||
		again.MCPApps.SchemaVersion != 1 || again.Diagnostics[0] != "safe" ||
		again.Registration.Owner != installedOwner() ||
		again.Registration.Generation != parsed.Registration.Generation {
		t.Fatal("routing table overlay or identity mutated through a clone")
	}
}

func TestOptionalOverlayFailuresRetainToolsAndClearOldOverlay(t *testing.T) {
	for _, source := range []string{manifestJSONKey, manifestYAMLKey} {
		for _, bad := range []string{
			`{"schemaVersion":"private-html-marker","resources":[]}`,
			`{"schemaVersion":2,"resources":[]}`,
			`{"schemaVersion":1,"resources":[{"id":"private-html-marker"}]}`,
		} {
			t.Run(source+bad, func(t *testing.T) {
				good, err := BuildConfigMap("apps", "demo-tools", overlayApp())
				if err != nil {
					t.Fatal(err)
				}
				table := &Table{
					routes: map[string]*manifest.App{}, sourceToApp: map[string]string{}, appToSource: map[string]string{},
				}
				table.upsert(good)
				encoded, err := json.Marshal(overlayApp())
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(encoded, &fields); err != nil {
					t.Fatal(err)
				}
				fields["mcpApps"] = json.RawMessage(bad)
				encoded, err = json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				cm := good.DeepCopy()
				delete(cm.Data, manifestYAMLKey)
				cm.Data[source] = string(encoded)
				table.upsert(cm)
				app, ok := table.Get("demo")
				if !ok || len(app.Tools) != 1 || app.MCPApps != nil || app.Assets != nil ||
					len(app.Diagnostics) != 1 || app.Diagnostics[0] != manifest.MCPAppsDiagnostic {
					t.Fatalf("optional bad overlay retained or base tools removed: %+v", app)
				}
			})
		}
	}
}

func TestOverlayAssetAndDataBounds(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(map[string]string)
	}{
		{"missing", func(data map[string]string) { delete(data, "mcp-app-view.html") }},
		{"unexpected", func(data map[string]string) { data["extra"] = "private-html-marker" }},
		{"bad body", func(data map[string]string) { data["mcp-app-view.html"] = "private-html-marker" }},
		{"oversized data", func(data map[string]string) { data["extra"] = strings.Repeat("x", manifest.RegistrationDataBytes) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cm, err := BuildConfigMap("apps", "demo-tools", overlayApp())
			if err != nil {
				t.Fatal(err)
			}
			tt.change(cm.Data)
			app, err := ParseConfigMap(cm)
			if err != nil || app.MCPApps != nil || app.Assets != nil || len(app.Diagnostics) != 1 || len(app.Tools) != 1 {
				t.Fatalf("optional failure should preserve tools: app=%+v err=%v", app, err)
			}
		})
	}
	app := overlayApp()
	app.Assets["undeclared.html"] = "<!doctype html>extra"
	if _, err := BuildConfigMap("apps", "demo-tools", app); err == nil {
		t.Fatal("build accepted undeclared assets")
	}
	app = overlayApp()
	app.Tools[0].Description = strings.Repeat("x", manifest.RegistrationDataBytes)
	if _, err := BuildConfigMap("apps", "demo-tools", app); err == nil {
		t.Fatal("build accepted oversized overlay registration")
	}
	app.MCPApps, app.Assets, app.Mode = nil, nil, ""
	cm, err := BuildConfigMap("apps", "demo-tools", app)
	if err != nil {
		t.Fatalf("legacy data limit changed: %v", err)
	}
	if _, err := ParseConfigMap(cm); err != nil {
		t.Fatalf("legacy parse data limit changed: %v", err)
	}
	app.Mode = "mapped"
	if _, err := BuildConfigMap("apps", "demo-tools", app); err == nil {
		t.Fatal("build accepted oversized explicit-mode registration without ownership or overlay")
	}
	app.Registration = &manifest.RegistrationIdentity{Owner: installedOwner()}
	if _, err := BuildConfigMap("apps", "demo-tools", app); err == nil {
		t.Fatal("build accepted oversized v1 registration")
	}
	if err := SetOwner(cm, installedOwner()); err != nil {
		t.Fatal(err)
	}
	cm.Data[manifestYAMLKey] = "mode: mapped\n" + cm.Data[manifestYAMLKey]
	cm.UID, cm.ResourceVersion = "persisted-uid", "1"
	if _, err := ParseConfigMap(cm); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("parse accepted oversized v1 registration or failed for another reason: %v", err)
	}
}

func TestRegistrationMarkersAndOwnerValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		manager string
		version string
		owned   bool
	}{
		{"v1", "hlctl", "1", true},
		{"legacy hlctl", "hlctl", "", false},
		{"other manager", "other", "1", false},
		{"no manager", "", "1", false},
		{"other version", "hlctl", "2", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := overlayApp()
			app.Registration = &manifest.RegistrationIdentity{Owner: installedOwner()}
			cm, err := BuildConfigMap("apps", "demo-tools", app)
			if err != nil {
				t.Fatal(err)
			}

			cm.UID, cm.ResourceVersion = "persisted-uid", "1"
			cm.Labels[ManagedByLabelKey] = tt.manager
			cm.Annotations[RegistrationAPIVersionAnnotation] = tt.version
			parsed, err := ParseConfigMap(cm)
			if err != nil || (parsed.Registration != nil) != tt.owned {
				t.Fatalf("registration marker recognition: app=%+v err=%v", parsed, err)
			}
			cm.Annotations[OwnerAnnotationPrefix+"installation-uid"] = " private-value"
			_, err = ParseConfigMap(cm)
			if (err != nil) != tt.owned {
				t.Fatalf("owner metadata validation should require both markers: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "private-value") {
				t.Fatalf("owner metadata leaked: %v", err)
			}
		})
	}
	if _, err := ReadOwner(nil); err == nil {
		t.Fatal("ReadOwner accepted nil")
	}
	if err := SetOwner(nil, installedOwner()); err == nil {
		t.Fatal("SetOwner accepted nil")
	}
	app := overlayApp()
	app.Mode = ""
	app.Registration = &manifest.RegistrationIdentity{Owner: installedOwner()}
	if _, err := BuildConfigMap("apps", "demo-tools", app); err == nil {
		t.Fatal("v1 registration accepted inferred mode")
	}
}

func TestPersistedOverlayDiagnostic(t *testing.T) {
	app := overlayApp()
	app.MCPApps, app.Assets = nil, nil
	cm, err := BuildConfigMap("apps", "demo-tools", app)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		value string
		want  int
	}{
		{manifest.MCPAppsDiagnostic, 1},
		{"untrusted-private-diagnostic", 0},
		{"", 0},
	} {
		cm.Annotations = map[string]string{OverlayDiagnosticAnnotation: tt.value}
		parsed, err := ParseConfigMap(cm)
		if err != nil || len(parsed.Diagnostics) != tt.want {
			t.Fatalf("diagnostic annotation %q: app=%+v err=%v", tt.value, parsed, err)
		}
		if tt.want != 0 && parsed.Diagnostics[0] != manifest.MCPAppsDiagnostic {
			t.Fatal("persisted diagnostic was not the fixed safe code")
		}
	}
	cm.Data[manifestYAMLKey] += "\nmcpApps:\n  resources:\n    - 1: private-marker\n"
	parsed, err := ParseConfigMap(cm)
	if err != nil || parsed.MCPApps != nil || len(parsed.Diagnostics) != 1 || len(parsed.Tools) != 1 {
		t.Fatalf("malformed optional YAML object removed base tools: app=%+v err=%v", parsed, err)
	}
}

func TestInstalledRegistrationRequiresPersistedIdentity(t *testing.T) {
	for _, tt := range []struct {
		name string
		uid  types.UID
		rv   string
		ok   bool
	}{
		{"missing both", "", "", false},
		{"missing UID", "", "1", false},
		{"missing resourceVersion", "persisted-uid", "", false},
		{"persisted", "persisted-uid", "1", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := overlayApp()
			app.Registration = &manifest.RegistrationIdentity{Owner: installedOwner()}
			cm, err := BuildConfigMap("apps", "demo-tools", app)
			if err != nil {
				t.Fatal(err)
			}
			cm.UID, cm.ResourceVersion = tt.uid, tt.rv
			parsed, err := ParseConfigMap(cm)
			if (err == nil) != tt.ok {
				t.Fatalf("ParseConfigMap() = %v, want valid %v", err, tt.ok)
			}
			if !tt.ok && (parsed != nil || !strings.Contains(err.Error(), "persisted UID and resourceVersion")) {
				t.Fatalf("unpersisted registration was admitted or failed for another reason: app=%+v err=%v", parsed, err)
			}
			if tt.ok && (parsed.Registration == nil || parsed.Registration.Generation != manifest.RegistrationGeneration(string(tt.uid), tt.rv)) {
				t.Fatal("persisted registration lost authoritative generation")
			}
		})
	}
}

func TestBinaryDataRejectedForBoundedRegistrations(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mode    string
		overlay bool
		owner   bool
		ok      bool
	}{
		{"legacy unchanged", "", false, false, true},
		{"explicit mode", "mapped", false, false, false},
		{"overlay", "", true, false, false},
		{"installed", "mapped", false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := overlayApp()
			app.Mode = tt.mode
			if !tt.overlay {
				app.MCPApps, app.Assets = nil, nil
			}
			if tt.owner {
				app.Registration = &manifest.RegistrationIdentity{Owner: installedOwner()}
			}
			cm, err := BuildConfigMap("apps", "demo-tools", app)
			if err != nil {
				t.Fatal(err)
			}
			cm.UID, cm.ResourceVersion = "persisted-uid", "1"
			cm.BinaryData = map[string][]byte{"uncounted": []byte("private-binary-marker")}
			parsed, err := ParseConfigMap(cm)
			if (err == nil) != tt.ok {
				t.Fatalf("ParseConfigMap() = %v, want valid %v", err, tt.ok)
			}
			if !tt.ok && (parsed != nil || !strings.Contains(err.Error(), "binaryData") || strings.Contains(err.Error(), "private-binary-marker")) {
				t.Fatalf("binaryData was admitted or unsafe error returned: app=%+v err=%v", parsed, err)
			}
		})
	}
}

func TestExplicitModeDataBudgetBoundary(t *testing.T) {
	app := overlayApp()
	app.MCPApps, app.Assets = nil, nil
	app.Tools[0].Description = "x"
	cm, err := BuildConfigMap("apps", "demo-tools", app)
	if err != nil {
		t.Fatal(err)
	}
	app.Tools[0].Description = strings.Repeat("x", manifest.RegistrationDataBytes-configMapDataBytes(cm.Data)+1)
	cm, err = BuildConfigMap("apps", "demo-tools", app)
	if err != nil {
		t.Fatalf("exact aggregate budget was rejected: %v", err)
	}
	if got := configMapDataBytes(cm.Data); got != manifest.RegistrationDataBytes {
		t.Fatalf("boundary fixture has %d bytes, want %d", got, manifest.RegistrationDataBytes)
	}
	app.Tools[0].Description += "x"
	if _, err := BuildConfigMap("apps", "demo-tools", app); !errors.Is(err, manifest.ErrLimitExceeded) {
		t.Fatal("explicit mode registration exceeded aggregate budget by one byte")
	}
}

func TestValidateRegistrationDataBeforeOverlayFallback(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*manifest.App)
	}{
		{"configured invalid overlay", func(app *manifest.App) {
			app.MCPApps.SchemaVersion = 2
		}},
		{"orphan asset", func(app *manifest.App) {
			app.MCPApps = nil
		}},
		{"unreferenced asset", func(app *manifest.App) {
			app.Assets = map[string]string{"unreferenced": "private-marker"}
		}},
		{"reserved manifest key", func(app *manifest.App) {
			app.MCPApps = nil
			app.Assets = map[string]string{manifestYAMLKey: "private-marker"}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := overlayApp()
			tt.change(&app)
			if err := app.ValidateMCPApps(app.Assets); err == nil {
				t.Fatal("fixture must exercise optional-overlay fallback")
			}
			if err := ValidateRegistrationData(app); err != nil {
				t.Fatalf("under-budget invalid optional overlay blocked fallback: %v", err)
			}
			for key := range app.Assets {
				app.Assets[key] = strings.Repeat("x", manifest.RegistrationDataBytes)
				break
			}
			if err := ValidateRegistrationData(app); !errors.Is(err, manifest.ErrLimitExceeded) || !strings.Contains(err.Error(), "size limit") || strings.Contains(err.Error(), "private-marker") {
				t.Fatalf("over-budget original payload accepted or unsafe error returned: %v", err)
			}
			app.MCPApps, app.Assets = nil, nil
			if err := ValidateRegistrationData(app); err != nil {
				t.Fatalf("stripped fixture should fit, demonstrating why the original must be checked: %v", err)
			}
		})
	}
}

func TestValidateRegistrationDataSerializedBoundary(t *testing.T) {
	for _, overlay := range []bool{false, true} {
		app := overlayApp()
		if !overlay {
			app.MCPApps, app.Assets = nil, nil
		}
		app.Tools[0].Description = "x"
		cm, err := BuildConfigMap("apps", "demo-tools", app)
		if err != nil {
			t.Fatal(err)
		}
		app.Tools[0].Description = strings.Repeat("x", manifest.RegistrationDataBytes-configMapDataBytes(cm.Data)+1)
		if err := ValidateRegistrationData(app); err != nil {
			t.Fatalf("exact serialized budget rejected, overlay=%v: %v", overlay, err)
		}
		app.Tools[0].Description += "x"
		if err := ValidateRegistrationData(app); err == nil {
			t.Fatalf("one-byte serialized overflow accepted, overlay=%v", overlay)
		}
	}
	app := overlayApp()
	app.Tools[0].InputSchema = map[string]any{"invalid": make(chan int)}
	if err := ValidateRegistrationData(app); err == nil {
		t.Fatal("unserializable registration accepted")
	}
}

func TestCorruptSourceUIDiagnosticsAndRecovery(t *testing.T) {
	for _, tt := range []struct {
		name       string
		corrupt    func(*manifest.App)
		resourceID string
		code       string
	}{
		{"invalid HTML", func(app *manifest.App) {
			app.Assets["mcp-app-view.html"] = "private-html-marker"
		}, "view", "asset_invalid"},
		{"colliding resources", func(app *manifest.App) {
			app.MCPApps.Resources = append(app.MCPApps.Resources, app.MCPApps.Resources[0])
		}, "view", "asset_collision"},
		{"response limit", func(app *manifest.App) {
			app.Assets["mcp-app-view.html"] = "<!doctype html>" + strings.Repeat("<", 50000)
		}, "view", "limit_exceeded"},
		{"untrusted ID", func(app *manifest.App) {
			app.MCPApps.Resources[0].ID = "<private-html-marker>"
		}, "", "asset_invalid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			good, err := BuildConfigMap("apps", "demo-tools", overlayApp())
			if err != nil {
				t.Fatal(err)
			}
			table := &Table{
				routes: map[string]*manifest.App{}, sourceToApp: map[string]string{}, appToSource: map[string]string{},
			}
			table.upsert(good)
			corrupt := overlayApp()
			tt.corrupt(&corrupt)
			encoded, err := json.Marshal(corrupt)
			if err != nil {
				t.Fatal(err)
			}
			bad := good.DeepCopy()
			bad.Data = map[string]string{manifestJSONKey: string(encoded)}
			for key, value := range corrupt.Assets {
				bad.Data[key] = value
			}
			table.upsert(bad)
			app, ok := table.Get("demo")
			want := manifest.MCPAppDiagnostic{ResourceID: tt.resourceID, Code: tt.code}
			if !ok || len(app.Tools) != 1 || app.MCPApps != nil || app.Assets != nil ||
				len(app.UIDiagnostics) != 1 || app.UIDiagnostics[0] != want ||
				len(app.Diagnostics) != 1 || app.Diagnostics[0] != manifest.MCPAppsDiagnostic {
				t.Fatalf("corrupt source lost safe per-resource diagnostics: %+v", app)
			}
			encoded, err = json.Marshal(app)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "uiDiagnostics") || strings.Contains(string(encoded), "private-html-marker") {
				t.Fatalf("runtime diagnostics or raw HTML leaked into manifest wire JSON: %s", encoded)
			}
			for _, copied := range []*manifest.App{app, table.List()[0]} {
				copied.UIDiagnostics[0].ResourceID = "mutated"
				copied.UIDiagnostics[0].Code = "mutated"
			}
			again, _ := table.Get("demo")
			if again.UIDiagnostics[0] != want {
				t.Fatal("UI diagnostics were mutable through a routing table clone")
			}
			table.upsert(good)
			recovered, _ := table.Get("demo")
			if recovered.MCPApps == nil || len(recovered.Assets) != 1 || len(recovered.UIDiagnostics) != 0 || len(recovered.Diagnostics) != 0 {
				t.Fatalf("recovered source retained stale diagnostics or lost overlay: %+v", recovered)
			}
		})
	}
}

func TestMalformedOptionalSourceKeepsSafeDiagnosticIDs(t *testing.T) {
	for _, tt := range []struct {
		name       string
		source     string
		overlay    string
		resourceID string
	}{
		{"JSON field type", manifestJSONKey, `{"schemaVersion":"bad","resources":[{"id":"view"}]}`, "view"},
		{"JSON unsafe ID", manifestJSONKey, `{"schemaVersion":"bad","resources":[{"id":"<private-marker>"}]}`, ""},
		{"YAML nonstring key", manifestYAMLKey, "schemaVersion: 1\nresources:\n  - id: view\n    1: private-marker\n", "view"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cm := newValidConfigMap("apps", "demo-tools", "demo")
			if tt.source == manifestJSONKey {
				cm.Data = map[string]string{manifestJSONKey: `{
					"name":"demo","tools":[{"name":"read","tier":"user","type":"rendered","requestTemplate":"{}","responseTemplate":"ok"}],
					"mcpApps":` + tt.overlay + `}`}
			} else {
				cm.Data[manifestYAMLKey] += "\nmcpApps:\n" + "  " + strings.ReplaceAll(strings.TrimSuffix(tt.overlay, "\n"), "\n", "\n  ") + "\n"
			}
			app, err := ParseConfigMap(cm)
			if err != nil || len(app.Tools) != 1 || app.MCPApps != nil || len(app.UIDiagnostics) != 1 ||
				app.UIDiagnostics[0] != (manifest.MCPAppDiagnostic{ResourceID: tt.resourceID, Code: "asset_invalid"}) {
				t.Fatalf("malformed overlay lost safe diagnostics: app=%+v err=%v", app, err)
			}
			encoded, err := json.Marshal(app.UIDiagnostics)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "private-marker") {
				t.Fatalf("malformed source data leaked into diagnostics: %s", encoded)
			}
		})
	}
}
