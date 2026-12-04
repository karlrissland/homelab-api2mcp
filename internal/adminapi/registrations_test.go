package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/karlrissland/homelab-api2mcp/internal/discovery"
	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
	"github.com/karlrissland/homelab-api2mcp/internal/upstreamcreds"
)

func installedAPI(t *testing.T) (*API, RegisterAppParams) {
	t.Helper()
	api := newTestAPI(t)
	client := api.client.(*fake.Clientset)
	ctx := context.Background()
	if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "apps", UID: "namespace-uid"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var revision atomic.Int64
	for _, verb := range []string{"create", "update"} {
		client.PrependReactor(verb, "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
			objectAction := action.(interface{ GetObject() runtime.Object })
			cm := objectAction.GetObject().(*corev1.ConfigMap)
			if cm.UID == "" {
				cm.UID = types.UID("configmap-" + strconv.FormatInt(revision.Add(1), 10))
			}
			cm.ResourceVersion = strconv.FormatInt(revision.Add(1), 10)
			return false, nil, nil
		})
	}
	creds, err := upstreamcreds.New(client, "mcp2rest")
	if err != nil {
		t.Fatal(err)
	}
	api.creds = creds
	return api, RegisterAppParams{
		APIVersion: 1, Namespace: "apps", Expected: &RegistrationExpected{State: "absent"},
		Owner: &manifest.RegistrationOwner{App: "demo", NamespaceUID: "namespace-uid",
			Release: "demo", InstallationUID: "installation-uid", RegistrationID: "main"},
		Manifest: manifest.App{Name: "demo", Mode: "native", UpstreamMCPURL: "http://demo.invalid/mcp"},
	}
}

func requireRegistrationCode(t *testing.T, err error, code string) {
	t.Helper()
	var failure *RegistrationFailure
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

func TestInstalledRegistrationCASReadinessWithdrawalAndRestart(t *testing.T) {
	api, p := installedAPI(t)
	ctx := context.Background()
	absent, err := api.Status(ctx, RegistrationStatusParams{
		APIVersion: 1, Namespace: p.Namespace, AppName: p.Manifest.Name, Owner: *p.Owner, Expected: p.Expected,
	})
	if err != nil || absent.State != "absent" || !absent.Withdrawn || absent.InFlight != 0 {
		t.Fatalf("create preflight = %+v, %v", absent, err)
	}
	first, err := api.RegisterApp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	statusParams := RegistrationStatusParams{APIVersion: 1, Namespace: p.Namespace,
		AppName: p.Manifest.Name, Owner: *p.Owner, Expected: &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation}}
	status, err := api.Status(ctx, statusParams)
	if err != nil || status.State != "pending" || status.CredentialCacheReady {
		t.Fatalf("persisted-only status = %+v, %v", status, err)
	}
	if _, err := api.ReloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = api.Status(ctx, statusParams)
	if err != nil || status.State != "active" {
		t.Fatalf("loaded status = %+v, %v", status, err)
	}
	_, err = api.RegisterApp(ctx, p)
	requireRegistrationCode(t, err, "generation_conflict")
	p.Expected = &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation}
	second, err := api.RegisterApp(ctx, p)
	if err != nil || second.Generation == first.Generation {
		t.Fatalf("CAS update did not receive a new epoch: %+v, %v", second, err)
	}
	_, err = api.RegisterApp(ctx, p)
	requireRegistrationCode(t, err, "generation_conflict")
	status, err = api.Status(ctx, statusParams)
	if err != nil || status.State != "changed" || status.ReasonCode != "generation_conflict" {
		t.Fatalf("old-generation status = %+v, %v", status, err)
	}
	if _, err := api.ReloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	app, _ := api.table.Get("demo")
	callCtx, finish, err := api.admissions.Begin(ctx, *app, true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		<-callCtx.Done()
		finish()
		done <- nil
	}()
	result, err := api.DeregisterApp(ctx, DeregisterAppParams{
		APIVersion: 1, Namespace: p.Namespace, AppName: "demo", Owner: p.Owner,
		Expected: &RegistrationExpected{UID: second.UID, ResourceVersion: second.ResourceVersion, Generation: second.Generation},
	})
	if err != nil || !result.Withdrawn || result.InFlight != 0 {
		t.Fatalf("withdrawal = %+v, %v", result, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, _, err := api.admissions.Begin(ctx, *app, true); err == nil {
		t.Fatal("late informer snapshot re-admitted withdrawn generation")
	}
	statusParams.Expected = &RegistrationExpected{UID: second.UID, ResourceVersion: second.ResourceVersion, Generation: second.Generation}
	status, err = api.Status(ctx, statusParams)
	if err != nil || status.State != "absent" {
		t.Fatalf("authoritative absence = %+v, %v", status, err)
	}
	// No persisted object is available for a restarted provider to restore.
	apps, err := api.table.Snapshot(ctx)
	if err != nil || len(apps) != 0 {
		t.Fatalf("restart snapshot = %+v, %v", apps, err)
	}
}

func TestInstalledRegistrationRejectsForeignOwnershipAndLegacyBypass(t *testing.T) {
	api, p := installedAPI(t)
	ctx := context.Background()
	result, err := api.RegisterApp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.RegisterApp(ctx, RegisterAppParams{Namespace: p.Namespace, Manifest: p.Manifest})
	requireRegistrationCode(t, err, "unsupported_version")
	_, err = api.DeregisterApp(ctx, DeregisterAppParams{Namespace: p.Namespace, AppName: "demo"})
	requireRegistrationCode(t, err, "ownership_conflict")
	p.Expected = &RegistrationExpected{UID: result.UID, ResourceVersion: result.ResourceVersion, Generation: result.Generation}
	p.Owner.InstallationUID = "other-installation"
	_, err = api.RegisterApp(ctx, p)
	requireRegistrationCode(t, err, "ownership_conflict")
	status, err := api.Status(ctx, RegistrationStatusParams{APIVersion: 1, Namespace: p.Namespace,
		AppName: "demo", Owner: *p.Owner, Expected: p.Expected})
	if err != nil || status.State != "foreign" || status.UID != "" || status.Owner != *p.Owner {
		t.Fatalf("foreign status = %+v, %v", status, err)
	}
}

func TestInstalledRegistrationMissingCredentialCannotActivate(t *testing.T) {
	api, p := installedAPI(t)
	p.Manifest.UpstreamCredentialEnv = "token"
	ctx := context.Background()
	result, err := api.RegisterApp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.ReloadCache(ctx); err == nil {
		t.Fatal("missing configured native credential activated")
	}
	status, err := api.Status(ctx, RegistrationStatusParams{APIVersion: 1, Namespace: p.Namespace,
		AppName: "demo", Owner: *p.Owner, Expected: &RegistrationExpected{UID: result.UID, ResourceVersion: result.ResourceVersion, Generation: result.Generation}})
	if err != nil || status.State == "active" || status.CredentialCacheReady {
		t.Fatalf("missing credential status = %+v, %v", status, err)
	}
}

func TestRegistrationCapabilitiesRequireStoredAdmin(t *testing.T) {
	api := newTestAPI(t)
	api.store.DisableAuth()
	requireRegistrationCode(t, api.requireRegistrationAdmin(context.Background(), ""), "unauthorized")
	user, err := api.store.Mint("user", manifest.TierUser)
	if err != nil {
		t.Fatal(err)
	}
	requireRegistrationCode(t, api.requireRegistrationAdmin(context.Background(), user), "unauthorized")
	admin, err := api.store.Mint("admin", manifest.TierAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := api.requireRegistrationAdmin(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledUpdateAndWithdrawalUncertaintyStayFenced(t *testing.T) {
	api, p := installedAPI(t)
	ctx := context.Background()
	first, err := api.RegisterApp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.ReloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	app, _ := api.table.Get("demo")
	client := api.client.(*fake.Clientset)
	client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("private storage detail")
	})
	p.Expected = &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation}
	_, err = api.RegisterApp(ctx, p)
	requireRegistrationCode(t, err, "persistence_failed")
	if _, _, err := api.admissions.Begin(ctx, *app, true); err == nil {
		t.Fatal("uncertain update reopened old admissions")
	}
	client.PrependReactor("delete", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("private deletion detail")
	})
	result, err := api.DeregisterApp(ctx, DeregisterAppParams{
		APIVersion: 1, Namespace: p.Namespace, AppName: "demo", Owner: p.Owner, Expected: p.Expected,
	})
	requireRegistrationCode(t, err, "persistence_failed")
	if result.Withdrawn {
		t.Fatal("failed deletion acknowledged withdrawal")
	}
	if _, _, err := api.admissions.Begin(ctx, *app, true); err == nil {
		t.Fatal("failed deletion allowed stale informer admission")
	}
}

func TestInstalledRegistrationRestoresGenerationWithoutOldCache(t *testing.T) {
	api, p := installedAPI(t)
	ctx := context.Background()
	first, err := api.RegisterApp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	table, err := discovery.New(api.client)
	if err != nil {
		t.Fatal(err)
	}
	apps, err := table.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range apps {
		table.ApplyConfigMap(*app)
	}
	creds, err := upstreamcreds.New(api.client, "mcp2rest")
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := New(api.client, table, api.store, api.agents, creds)
	if err != nil {
		t.Fatal(err)
	}
	params := RegistrationStatusParams{APIVersion: 1, Namespace: p.Namespace,
		AppName: p.Manifest.Name, Owner: *p.Owner, Expected: &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation}}
	status, err := restarted.Status(ctx, params)
	if err != nil || status.State != "pending" || status.CredentialCacheReady {
		t.Fatalf("fresh cache status = %+v, %v", status, err)
	}
	if _, err := restarted.ReloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = restarted.Status(ctx, params)
	if err != nil || status.State != "active" || status.Generation != first.Generation {
		t.Fatalf("restored status = %+v, %v", status, err)
	}
}

func TestInstalledSnapshotFailureWithdrawsReadiness(t *testing.T) {
	api, p := installedAPI(t)
	ctx := context.Background()
	if _, err := api.RegisterApp(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := api.ReloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	app, _ := api.table.Get(p.Manifest.Name)
	creds := api.creds.(registrationCredentials)
	if !creds.RegistrationReady(*app) {
		t.Fatal("registration never became ready")
	}
	api.client.(*fake.Clientset).PrependReactor("list", "configmaps",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("storage unavailable")
		})
	if _, err := api.ReloadCache(ctx); err == nil {
		t.Fatal("failed snapshot reported success")
	}
	if creds.RegistrationReady(*app) {
		t.Fatal("failed snapshot retained installed readiness")
	}
}

func TestInstalledOptionalUIFallbackCannotBypassAggregateBudget(t *testing.T) {
	api, p := installedAPI(t)
	p.Assets = map[string]string{"orphan.html": strings.Repeat("x", manifest.RegistrationDataBytes)}
	_, err := api.RegisterApp(context.Background(), p)
	requireRegistrationCode(t, err, "limit_exceeded")
	result, err := api.client.CoreV1().ConfigMaps(p.Namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(result.Items) != 0 {
		t.Fatalf("rejected registration wrote ConfigMaps: %+v, %v", result, err)
	}
}

func TestRegistrationManagementWireCapabilitiesAndTypedFailures(t *testing.T) {
	api, params := installedAPI(t)
	admin, err := api.store.Mint("admin", manifest.TierAdmin)
	if err != nil {
		t.Fatal(err)
	}
	session := humanSession(t, api, admin)
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "registration_capabilities", Arguments: map[string]any{},
	})
	if err != nil || result.IsError {
		t.Fatalf("preflight = %+v, %v", result, err)
	}
	caps := decodeStructured[RegistrationCapabilities](t, result.StructuredContent)
	if caps.APIVersion != 1 || caps.Contracts["registration"] != 1 || caps.Contracts["mcpApps"] != 1 {
		t.Fatalf("incompatible preflight = %+v", caps)
	}
	params.APIVersion = 2
	result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "register_app", Arguments: params})
	if err != nil || !result.IsError {
		t.Fatalf("unsupported version = %+v, %v", result, err)
	}
	failed := decodeStructured[RegisterAppResult](t, result.StructuredContent)
	if failed.APIVersion != 1 || failed.Error == nil || failed.Error.Code != "unsupported_version" {
		t.Fatalf("missing typed failure = %+v", failed)
	}
	api.store.DisableAuth()
	untrusted := humanSession(t, api, "")
	result, err = untrusted.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "registration_capabilities", Arguments: map[string]any{},
	})
	if err != nil || !result.IsError {
		t.Fatalf("debugging bypass preflight = %+v, %v", result, err)
	}
	denied := decodeStructured[RegisterAppResult](t, result.StructuredContent)
	if denied.Error == nil || denied.Error.Code != "unauthorized" {
		t.Fatalf("untyped authorization failure = %+v", denied)
	}
	stored, err := api.client.CoreV1().ConfigMaps(params.Namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(stored.Items) != 0 {
		t.Fatalf("read-only/failed calls wrote registrations: %+v, %v", stored, err)
	}
}

func TestRegistrationStatusCanonicalReplacementStates(t *testing.T) {
	for _, change := range []string{"expected absent", "changed", "recreated", "foreign"} {
		t.Run(change, func(t *testing.T) {
			api, p := installedAPI(t)
			ctx := context.Background()
			first, err := api.RegisterApp(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			expected := &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation}
			cms := api.client.CoreV1().ConfigMaps(p.Namespace)
			cm, err := cms.Get(ctx, first.ConfigMapName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "expected absent":
				expected = &RegistrationExpected{State: "absent"}
			case "changed":
				if _, err := cms.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			case "recreated", "foreign":
				if err := cms.Delete(ctx, cm.Name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
				cm.UID = ""
				if change == "foreign" {
					cm.Annotations["hlctl.homelab.dev/installation-uid"] = "foreign-installation"
				}
				if _, err := cms.Create(ctx, cm, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			status, err := api.Status(ctx, RegistrationStatusParams{
				APIVersion: 1, Namespace: p.Namespace, AppName: p.Manifest.Name, Owner: *p.Owner, Expected: expected,
			})
			want := change
			if change == "expected absent" {
				want = "changed"
			}
			if err != nil || status.State != want || status.Owner != *p.Owner || *status.Expected != *expected {
				t.Fatalf("replacement status = %+v, %v; want %s", status, err, want)
			}
			if change == "foreign" && (status.UID != "" || status.ResourceVersion != "" || status.Generation != "") {
				t.Fatal("foreign observation disclosed stored identity")
			}
		})
	}
}

func TestRegistrationAbsentStorageStillRequiresLocalDrain(t *testing.T) {
	api, p := installedAPI(t)
	ctx := context.Background()
	first, err := api.RegisterApp(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.ReloadCache(ctx); err != nil {
		t.Fatal(err)
	}
	app, _ := api.table.Get(p.Manifest.Name)
	callCtx, finish, err := api.admissions.Begin(ctx, *app, true)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if err := api.client.CoreV1().ConfigMaps(p.Namespace).Delete(ctx, first.ConfigMapName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	expected := &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation}
	status, err := api.Status(ctx, RegistrationStatusParams{
		APIVersion: 1, Namespace: p.Namespace, AppName: p.Manifest.Name, Owner: *p.Owner, Expected: expected,
	})
	if err != nil || status.State != "absent" || status.Withdrawn || status.InFlight != 1 || callCtx.Err() != nil {
		t.Fatalf("read-only absent status = %+v, %v", status, err)
	}
	withdraw := DeregisterAppParams{APIVersion: 1, Namespace: p.Namespace, AppName: p.Manifest.Name,
		Owner: p.Owner, Expected: expected}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = api.DeregisterApp(cancelled, withdraw)
	requireRegistrationCode(t, err, "drain_timeout")
	if callCtx.Err() == nil {
		t.Fatal("withdrawal did not cancel local work")
	}
	finish()
	for range 2 {
		result, err := api.DeregisterApp(ctx, withdraw)
		if err != nil || result.Removed || !result.Withdrawn || result.InFlight != 0 ||
			result.Owner == nil || *result.Owner != *p.Owner || *result.Expected != *expected {
			t.Fatalf("already-absent withdrawal = %+v, %v", result, err)
		}
	}
}

func TestRegistrationWithdrawalDetectsFinalReplacement(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(strconv.FormatBool(foreign), func(t *testing.T) {
			api, p := installedAPI(t)
			ctx := context.Background()
			first, err := api.RegisterApp(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			client := api.client.(*fake.Clientset)
			cm, err := client.CoreV1().ConfigMaps(p.Namespace).Get(ctx, first.ConfigMapName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			client.PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if err := client.Tracker().Delete(action.GetResource(), p.Namespace, cm.Name); err != nil {
					return true, nil, err
				}
				cm.UID, cm.ResourceVersion = "replacement", "replacement-rv"
				if foreign {
					cm.Annotations["hlctl.homelab.dev/installation-uid"] = "replacement-owner"
				}
				return true, nil, client.Tracker().Create(action.GetResource(), cm, p.Namespace)
			})
			result, err := api.DeregisterApp(ctx, DeregisterAppParams{
				APIVersion: 1, Namespace: p.Namespace, AppName: p.Manifest.Name, Owner: p.Owner,
				Expected: &RegistrationExpected{UID: first.UID, ResourceVersion: first.ResourceVersion, Generation: first.Generation},
			})
			code := "generation_conflict"
			if foreign {
				code = "ownership_conflict"
			}
			requireRegistrationCode(t, err, code)
			if result.Withdrawn {
				t.Fatal("replacement was acknowledged as absence")
			}
		})
	}
}

func TestRegistrationWireRejectsUnknownFieldsAndInvalidAssets(t *testing.T) {
	api, p := installedAPI(t)
	admin, err := api.store.Mint("admin", manifest.TierAdmin)
	if err != nil {
		t.Fatal(err)
	}
	session := humanSession(t, api, admin)
	for _, field := range []string{"unexpected", "owner", "manifest", "expected", "authorizedAgents", "assets"} {
		t.Run(field, func(t *testing.T) {
			args := decodeStructured[map[string]any](t, p)
			code := "invalid_arguments"
			switch field {
			case "unexpected":
				args[field] = true
			case "owner", "manifest":
				args[field].(map[string]any)["unexpected"] = true
			case "expected":
				args[field] = map[string]any{"uid": "uid", "resourceVersion": "rv"}
			case "authorizedAgents":
				args[field] = []any{}
			case "assets":
				args[field] = map[string]any{"undeclared.html": "<!DOCTYPE html><html></html>"}
				code = "asset_invalid"
			}
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "register_app", Arguments: args})
			if err != nil || !result.IsError {
				t.Fatalf("invalid wire call = %+v, %v", result, err)
			}
			envelope := decodeStructured[map[string]json.RawMessage](t, result.StructuredContent)
			failure := decodeStructured[RegisterAppResult](t, result.StructuredContent)
			if len(envelope) != 2 || failure.Error == nil || failure.Error.Code != code ||
				failure.Error.Message != "registration: "+code || len(result.Content) != 1 {
				t.Fatalf("failure was not isolated and typed: %+v", result)
			}
			text, ok := result.Content[0].(*mcp.TextContent)
			if !ok || text.Text != failure.Error.Message {
				t.Fatalf("failure text = %+v", result.Content)
			}
		})
	}
	stored, err := api.client.CoreV1().ConfigMaps(p.Namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(stored.Items) != 0 {
		t.Fatalf("invalid wire mutated storage: %+v, %v", stored, err)
	}
}

func TestRegistrationCanonicalWireRoundTrip(t *testing.T) {
	api, p := installedAPI(t)
	admin, err := api.store.Mint("admin", manifest.TierAdmin)
	if err != nil {
		t.Fatal(err)
	}
	session := humanSession(t, api, admin)
	call := func(name string, args any) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || result.IsError {
			t.Fatalf("%s = %+v, %v", name, result, err)
		}
		return result
	}
	registered := decodeStructured[RegisterAppResult](t, call("register_app", p).StructuredContent)
	if registered.Owner == nil || *registered.Owner != *p.Owner || registered.UID == "" || registered.Generation == "" {
		t.Fatalf("storage acknowledgement = %+v", registered)
	}
	expected := &RegistrationExpected{UID: registered.UID, ResourceVersion: registered.ResourceVersion, Generation: registered.Generation}
	params := RegistrationStatusParams{APIVersion: 1, Namespace: p.Namespace,
		AppName: p.Manifest.Name, Owner: *p.Owner, Expected: expected}
	status := decodeStructured[RegistrationStatus](t, call("registration_status", params).StructuredContent)
	if status.State != "pending" || status.CredentialCacheReady {
		t.Fatalf("storage was misreported active: %+v", status)
	}
	call("reload_cache", map[string]any{})
	status = decodeStructured[RegistrationStatus](t, call("registration_status", params).StructuredContent)
	if status.State != "active" || status.Owner != *p.Owner || *status.Expected != *expected || status.Withdrawn {
		t.Fatalf("active status = %+v", status)
	}
	drainTimeout := 1
	withdraw := DeregisterAppParams{APIVersion: 1, Namespace: p.Namespace, AppName: p.Manifest.Name,
		Owner: p.Owner, Expected: expected, DrainTimeoutSeconds: &drainTimeout}
	for _, invalid := range []int{-1, 0, 31} {
		bad := withdraw
		bad.DrainTimeoutSeconds = &invalid
		_, err := api.DeregisterApp(context.Background(), bad)
		requireRegistrationCode(t, err, "invalid_arguments")
	}
	for _, removed := range []bool{true, false} {
		result := call("deregister_app", withdraw)
		fields := decodeStructured[map[string]json.RawMessage](t, result.StructuredContent)
		ack := decodeStructured[DeregisterAppResult](t, result.StructuredContent)
		if ack.Removed != removed || !ack.Withdrawn || ack.InFlight != 0 || ack.Owner == nil ||
			*ack.Owner != *p.Owner || ack.Expected == nil || *ack.Expected != *expected || fields["removed"] == nil {
			t.Fatalf("withdrawal acknowledgement = %+v", ack)
		}
	}
}
