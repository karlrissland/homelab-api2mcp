package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/karlrissland/homelab-api2mcp/internal/discovery"
	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

const registrationVersionAnnotation = "mcp2rest.homelab.dev/registration-api-version"

// RegistrationDrainTimeout bounds local cancellation/withdrawal acknowledgement.
const RegistrationDrainTimeout = 30 * time.Second

// RegistrationExpected is either an absent-create precondition or exact identity.
type RegistrationExpected struct {
	State           string `json:"state,omitempty"`
	UID             string `json:"uid,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	Generation      string `json:"generation,omitempty"`
}

func (e *RegistrationExpected) valid() bool {
	return e != nil && ((e.State == "absent" && e.UID == "" && e.ResourceVersion == "" && e.Generation == "") ||
		(e.State == "" && e.UID != "" && e.ResourceVersion != "" && e.Generation != ""))
}

func (e *RegistrationExpected) matches(id *manifest.RegistrationIdentity) bool {
	return e != nil && id != nil && e.State == "" &&
		e.UID == id.UID && e.ResourceVersion == id.ResourceVersion && e.Generation == id.Generation
}

// RegistrationFailure contains only a stable non-secret diagnostic.
type RegistrationFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RegistrationFailure) Error() string { return "registration: " + e.Code }
func registrationError(code string) error {
	return &RegistrationFailure{Code: code, Message: "registration: " + code}
}

// RegistrationCapabilities describes fully implemented installed contracts.
type RegistrationCapabilities struct {
	APIVersion int            `json:"apiVersion"`
	Contracts  map[string]int `json:"contracts"`
	Limits     map[string]int `json:"limits"`
}

// RegistrationStatusParams pins a read to an owner and exact expectation.
type RegistrationStatusParams struct {
	APIVersion    int                        `json:"apiVersion"`
	Namespace     string                     `json:"namespace"`
	AppName       string                     `json:"appName"`
	ConfigMapName string                     `json:"configMapName,omitempty"`
	Owner         manifest.RegistrationOwner `json:"owner"`
	Expected      *RegistrationExpected      `json:"expected"`
}

// RegistrationStatus distinguishes persisted identity from runtime activation.
type RegistrationStatus struct {
	APIVersion           int                         `json:"apiVersion"`
	Owner                manifest.RegistrationOwner  `json:"owner"`
	Expected             *RegistrationExpected       `json:"expected"`
	State                string                      `json:"state"`
	CredentialCacheReady bool                        `json:"credentialCacheReady"`
	Withdrawn            bool                        `json:"withdrawn"`
	InFlight             int                         `json:"inFlight"`
	Generation           string                      `json:"generation,omitempty"`
	UID                  string                      `json:"uid,omitempty"`
	ResourceVersion      string                      `json:"resourceVersion,omitempty"`
	ReasonCode           string                      `json:"reasonCode,omitempty"`
	UIDiagnostics        []manifest.MCPAppDiagnostic `json:"uiDiagnostics,omitempty"`
}

type registrationCredentials interface {
	RegistrationReady(manifest.App) bool
	Withdraw(string, string)
}

// Admissions is the shared runtime fence for this single active gateway.
func (a *API) Admissions() *discovery.Admissions { return a.admissions }

func (a *API) requireRegistrationAdmin(ctx context.Context, apiKey string) error {
	a.humanMu.Lock()
	defer a.humanMu.Unlock()
	record, ok := a.store.LookupStored(apiKey)
	if ok && record.HomelabUserID != "" && a.humans != nil {
		if err := a.humans.Restore(ctx); err != nil {
			return registrationError("unauthorized")
		}
		record, ok = a.store.LookupStored(apiKey)
	}
	if !ok || !record.Tier.Satisfies(manifest.TierAdmin) {
		return registrationError("unauthorized")
	}
	return nil
}

func (a *API) registerInstalledApp(ctx context.Context, p RegisterAppParams) (RegisterAppResult, error) {
	if p.APIVersion != 1 {
		return RegisterAppResult{}, registrationError("unsupported_version")
	}
	if p.Owner == nil || p.Owner.Validate() != nil || !p.Expected.valid() ||
		!validRegistrationCoordinates(p.Namespace, p.Manifest.Name, p.ConfigMapName) ||
		p.Manifest.Mode == "" || p.AuthorizedAgents != nil ||
		(p.Manifest.Namespace != "" && p.Manifest.Namespace != p.Namespace) ||
		p.Manifest.MCPEndpointPath != "" || p.Manifest.MCPInternalURL != "" {
		return RegisterAppResult{}, registrationError("invalid_arguments")
	}
	app := p.Manifest
	app.Namespace, app.Registration, app.Assets = p.Namespace, nil, p.Assets
	if err := app.Validate(); err != nil {
		return RegisterAppResult{}, registrationError("invalid_arguments")
	}
	if err := discovery.ValidateRegistrationData(app); err != nil {
		return RegisterAppResult{}, registrationError("limit_exceeded")
	}
	if err := app.ValidateMCPApps(app.Assets); err != nil {
		code := "asset_invalid"
		if errors.Is(err, manifest.ErrLimitExceeded) {
			code = "limit_exceeded"
		} else if errors.Is(err, manifest.ErrMCPAppsCollision) {
			code = "asset_collision"
		}
		return RegisterAppResult{}, registrationError(code)
	}
	name := registrationConfigMapName(app.Name, p.ConfigMapName)
	cm, err := discovery.BuildConfigMap(p.Namespace, name, app)
	if err != nil {
		return RegisterAppResult{}, registrationError("invalid_arguments")
	}
	if err := discovery.SetOwner(cm, *p.Owner); err != nil {
		return RegisterAppResult{}, registrationError("invalid_arguments")
	}
	ns, err := a.client.CoreV1().Namespaces().Get(ctx, p.Namespace, metav1.GetOptions{})
	if err != nil {
		return RegisterAppResult{}, registrationError("persistence_failed")
	}
	if string(ns.UID) != p.Owner.NamespaceUID {
		return RegisterAppResult{}, registrationError("ownership_conflict")
	}
	if err := a.checkGlobalRegistration(ctx, app.Name, p.Namespace, name); err != nil {
		return RegisterAppResult{}, err
	}
	configMaps := a.client.CoreV1().ConfigMaps(p.Namespace)
	existing, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if p.Expected.State == "absent" {
		if err == nil {
			owner, ownerErr := discovery.ReadOwner(existing)
			if ownerErr != nil || owner == nil || *owner != *p.Owner {
				return RegisterAppResult{}, registrationError("ownership_conflict")
			}
			return RegisterAppResult{}, registrationError("generation_conflict")
		}
		if !apierrors.IsNotFound(err) {
			return RegisterAppResult{}, storageFailure(err)
		}
		cm, err = configMaps.Create(ctx, cm, metav1.CreateOptions{})
	} else {
		if err != nil {
			return RegisterAppResult{}, storageFailure(err)
		}
		old, parseErr := discovery.ParseConfigMap(existing)
		if parseErr != nil || old.Registration == nil || old.Registration.Owner != *p.Owner || old.Name != app.Name {
			return RegisterAppResult{}, registrationError("ownership_conflict")
		}
		if !p.Expected.matches(old.Registration) {
			return RegisterAppResult{}, registrationError("generation_conflict")
		}
		if err := a.withdraw(ctx, *old); err != nil {
			return RegisterAppResult{}, err
		}
		cm.UID, cm.ResourceVersion = existing.UID, existing.ResourceVersion
		cm, err = configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	}
	if err != nil {
		return RegisterAppResult{}, storageFailure(err)
	}
	persisted, err := discovery.ParseConfigMap(cm)
	if err != nil || persisted.Registration == nil || persisted.Registration.Generation == "" ||
		persisted.Registration.Owner != *p.Owner {
		return RegisterAppResult{}, registrationError("persistence_failed")
	}
	a.admissions.Observe(app.Name, persisted.Registration.Generation)
	a.table.ApplyConfigMap(*persisted)
	return RegisterAppResult{
		APIVersion: 1, AppName: app.Name, Namespace: p.Namespace, ConfigMapName: name, Owner: p.Owner,
		UID: string(cm.UID), ResourceVersion: cm.ResourceVersion, Generation: persisted.Registration.Generation,
	}, nil
}

func installedMetadata(annotations map[string]string) bool {
	return annotations[registrationVersionAnnotation] != "" ||
		annotations["hlctl.homelab.dev/installation-uid"] != ""
}

func storageFailure(err error) error {
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err) {
		return registrationError("generation_conflict")
	}
	return registrationError("persistence_failed")
}

func (a *API) checkGlobalRegistration(ctx context.Context, app, namespace, configMapName string) error {
	all, err := a.client.CoreV1().ConfigMaps("").List(ctx, metav1.ListOptions{LabelSelector: discovery.AppLabelKey + "=" + app})
	if err != nil {
		return registrationError("runtime_unavailable")
	}
	for _, other := range all.Items {
		if other.Namespace != namespace || other.Name != configMapName {
			return registrationError("ownership_conflict")
		}
	}
	return nil
}

func (a *API) withdraw(ctx context.Context, app manifest.App) error {
	return a.withdrawWithin(ctx, app, RegistrationDrainTimeout)
}

func (a *API) withdrawWithin(ctx context.Context, app manifest.App, timeout time.Duration) error {
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := a.admissions.Withdraw(drainCtx, app.Name, app.Registration.Generation)
	if creds, ok := a.creds.(registrationCredentials); ok {
		creds.Withdraw(app.Name, app.Registration.Generation)
	}
	if errors.Is(err, discovery.ErrRegistrationUnavailable) {
		return registrationError("generation_conflict")
	}
	a.table.WithdrawSource(app.Namespace, app.Registration.ConfigMapName)
	if err != nil {
		return registrationError("drain_timeout")
	}
	return nil
}

func (a *API) deregisterInstalledApp(ctx context.Context, p DeregisterAppParams) (DeregisterAppResult, error) {
	if p.APIVersion != 1 {
		return DeregisterAppResult{}, registrationError("unsupported_version")
	}
	if p.Owner == nil || p.Owner.Validate() != nil || !p.Expected.valid() || p.Expected.State != "" ||
		!validRegistrationCoordinates(p.Namespace, p.AppName, p.ConfigMapName) ||
		(p.DrainTimeoutSeconds != nil && (*p.DrainTimeoutSeconds < 1 || *p.DrainTimeoutSeconds > 30)) {
		return DeregisterAppResult{}, registrationError("invalid_arguments")
	}
	if p.Expected.Generation != manifest.RegistrationGeneration(p.Expected.UID, p.Expected.ResourceVersion) {
		return DeregisterAppResult{}, registrationError("generation_conflict")
	}
	timeout := RegistrationDrainTimeout
	if p.DrainTimeoutSeconds != nil {
		timeout = time.Duration(*p.DrainTimeoutSeconds) * time.Second
	}
	name := registrationConfigMapName(p.AppName, p.ConfigMapName)
	if err := a.checkGlobalRegistration(ctx, p.AppName, p.Namespace, name); err != nil {
		return DeregisterAppResult{}, err
	}
	cms := a.client.CoreV1().ConfigMaps(p.Namespace)
	cm, err := cms.Get(ctx, name, metav1.GetOptions{})
	removed := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return DeregisterAppResult{}, storageFailure(err)
	}
	app := &manifest.App{Name: p.AppName, Namespace: p.Namespace, Registration: &manifest.RegistrationIdentity{
		Owner: *p.Owner, ConfigMapName: name, UID: p.Expected.UID,
		ResourceVersion: p.Expected.ResourceVersion, Generation: p.Expected.Generation,
	}}
	if removed {
		app, err = discovery.ParseConfigMap(cm)
		if err != nil || app.Registration == nil || app.Name != p.AppName || app.Registration.Owner != *p.Owner {
			return DeregisterAppResult{}, registrationError("ownership_conflict")
		}
		if !p.Expected.matches(app.Registration) {
			return DeregisterAppResult{}, registrationError("generation_conflict")
		}
	}
	if err := a.withdrawWithin(ctx, *app, timeout); err != nil {
		return DeregisterAppResult{}, err
	}
	if removed {
		uid := types.UID(p.Expected.UID)
		if err := cms.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
			UID: &uid, ResourceVersion: &p.Expected.ResourceVersion,
		}}); err != nil {
			return DeregisterAppResult{}, storageFailure(err)
		}
	}
	// All gateway mutations share registrationMu, including this final observation.
	cm, err = cms.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		owner, ownerErr := discovery.ReadOwner(cm)
		if ownerErr != nil || owner == nil || *owner != *p.Owner {
			return DeregisterAppResult{}, registrationError("ownership_conflict")
		}
		return DeregisterAppResult{}, registrationError("generation_conflict")
	}
	if !apierrors.IsNotFound(err) {
		return DeregisterAppResult{}, registrationError("runtime_unavailable")
	}
	if err := a.checkGlobalRegistration(ctx, p.AppName, p.Namespace, name); err != nil {
		return DeregisterAppResult{}, err
	}
	withdrawn, inFlight := a.admissions.State(p.AppName, p.Expected.Generation)
	if !withdrawn || inFlight != 0 {
		return DeregisterAppResult{}, registrationError("runtime_unavailable")
	}
	return DeregisterAppResult{
		APIVersion: 1, AppName: p.AppName, Namespace: p.Namespace, ConfigMapName: name,
		Owner: p.Owner, Expected: p.Expected, Removed: removed, Withdrawn: true, InFlight: 0,
	}, nil
}

// Status reads authoritative storage without cancelling work or repairing state.
func (a *API) Status(ctx context.Context, p RegistrationStatusParams) (RegistrationStatus, error) {
	a.registrationMu.Lock()
	defer a.registrationMu.Unlock()
	if p.APIVersion != 1 {
		return RegistrationStatus{}, registrationError("unsupported_version")
	}
	if p.Owner.Validate() != nil || !p.Expected.valid() ||
		!validRegistrationCoordinates(p.Namespace, p.AppName, p.ConfigMapName) {
		return RegistrationStatus{}, registrationError("invalid_arguments")
	}
	status := RegistrationStatus{APIVersion: 1, Owner: p.Owner, Expected: p.Expected, State: "pending"}
	status.Withdrawn, status.InFlight = a.admissions.State(p.AppName, p.Expected.Generation)
	name := registrationConfigMapName(p.AppName, p.ConfigMapName)
	if err := a.checkGlobalRegistration(ctx, p.AppName, p.Namespace, name); err != nil {
		var failure *RegistrationFailure
		if errors.As(err, &failure) && failure.Code == "ownership_conflict" {
			status.State, status.ReasonCode = "foreign", "ownership_conflict"
			return status, nil
		}
		return RegistrationStatus{}, err
	}
	cm, err := a.client.CoreV1().ConfigMaps(p.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		status.State = "absent"
		return status, nil
	}
	if err != nil {
		return RegistrationStatus{}, registrationError("runtime_unavailable")
	}
	owner, err := discovery.ReadOwner(cm)
	if err != nil || owner == nil || *owner != p.Owner {
		status.State, status.ReasonCode = "foreign", "ownership_conflict"
		return status, nil
	}
	status.UID, status.ResourceVersion = string(cm.UID), cm.ResourceVersion
	status.Generation = manifest.RegistrationGeneration(status.UID, status.ResourceVersion)
	if p.Expected.State == "absent" || p.Expected.UID == status.UID && !p.Expected.matches(&manifest.RegistrationIdentity{
		UID: status.UID, ResourceVersion: status.ResourceVersion, Generation: status.Generation,
	}) {
		status.State, status.ReasonCode = "changed", "generation_conflict"
		return status, nil
	}
	if p.Expected.UID != status.UID {
		status.State, status.ReasonCode = "recreated", "generation_conflict"
		return status, nil
	}
	app, err := discovery.ParseConfigMap(cm)
	if err != nil || app.Registration == nil || app.Name != p.AppName {
		status.State, status.ReasonCode = "unavailable", "runtime_unavailable"
		return status, nil
	}
	status.UIDiagnostics = app.UIDiagnostics
	if len(app.Diagnostics) != 0 && len(status.UIDiagnostics) == 0 {
		status.UIDiagnostics = []manifest.MCPAppDiagnostic{{ResourceID: "", Code: "asset_invalid"}}
	}
	creds, ok := a.creds.(registrationCredentials)
	status.CredentialCacheReady = ok && creds.RegistrationReady(*app)
	routed, exists := a.table.Get(app.Name)
	if exists && routed.Registration != nil && *routed.Registration == *app.Registration &&
		a.admissions.Available(app.Name, status.Generation) && status.CredentialCacheReady {
		status.State, status.Withdrawn = "active", false
	} else if status.Withdrawn {
		status.State, status.ReasonCode = "unavailable", "runtime_unavailable"
	} else if !status.CredentialCacheReady {
		status.ReasonCode = "credential_unavailable"
	} else {
		status.ReasonCode = "runtime_unavailable"
	}
	return status, nil
}

func registrationResponse(result any, err error) (*mcp.CallToolResult, any, error) {
	if err == nil {
		return nil, result, nil
	}
	var failure *RegistrationFailure
	if !errors.As(err, &failure) {
		failure = &RegistrationFailure{Code: "runtime_unavailable", Message: "registration: runtime_unavailable"}
	}
	envelope := struct {
		APIVersion int                  `json:"apiVersion"`
		Error      *RegistrationFailure `json:"error"`
	}{APIVersion: 1, Error: failure}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: failure.Message}}}, envelope, nil
}

func registrationOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"anyOf": []any{
			map[string]any{
				"type": "object", "required": []string{"apiVersion", "error"}, "additionalProperties": false,
				"properties": map[string]any{
					"apiVersion": map[string]any{"const": 1},
					"error": map[string]any{
						"type": "object", "required": []string{"code", "message"}, "additionalProperties": false,
						"properties": map[string]any{"code": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}},
					},
				},
			},
			map[string]any{"type": "object", "not": map[string]any{"required": []string{"error"}}},
		},
	}
}

func validateRegistrationInput(req *mcp.CallToolRequest, target any) error {
	if req == nil || req.Params == nil || !utf8.Valid(req.Params.Arguments) {
		return registrationError("invalid_arguments")
	}
	decoder := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return registrationError("invalid_arguments")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return registrationError("invalid_arguments")
	}
	return nil
}

func (a *API) registerRegistrationTools(server *mcp.Server, apiKey string) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "registration_capabilities", OutputSchema: registrationOutputSchema(),
		Description: "Read installed registration contract support; requires a real stored admin key. Requires an admin-tier gateway key. No writes or credential issuance.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, p struct{}) (*mcp.CallToolResult, any, error) {
		if err := a.requireRegistrationAdmin(ctx, apiKey); err != nil {
			return registrationResponse(nil, err)
		}
		if err := validateRegistrationInput(req, &p); err != nil {
			return registrationResponse(nil, err)
		}
		contracts := make(map[string]int)
		if _, ok := a.creds.(registrationCredentials); ok {
			contracts["registration"], contracts["mcpApps"] = 1, 1
		}
		return registrationResponse(RegistrationCapabilities{
			APIVersion: 1, Contracts: contracts,
			Limits: map[string]int{"registrationDataBytes": manifest.RegistrationDataBytes,
				"htmlBytes": manifest.HTMLBytes, "resourceResponseBytes": manifest.ResourceResponseBytes},
		}, nil)
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "registration_status", OutputSchema: registrationOutputSchema(),
		Description: "Read authoritative installed registration owner/generation expectation, replacement state, local in-flight work and credential readiness. Requires an admin-tier gateway key. The key must be really stored, not the debugging bypass. Does not reload or repair.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, p RegistrationStatusParams) (*mcp.CallToolResult, any, error) {
		if err := a.requireRegistrationAdmin(ctx, apiKey); err != nil {
			return registrationResponse(nil, err)
		}
		if err := validateRegistrationInput(req, &p); err != nil {
			return registrationResponse(nil, err)
		}
		result, err := a.Status(ctx, p)
		return registrationResponse(result, err)
	})
}

func validRegistrationName(name string) bool {
	return len(validation.IsDNS1123Subdomain(name)) == 0
}

func validRegistrationCoordinates(namespace, app, configMapName string) bool {
	return len(validation.IsDNS1123Label(namespace)) == 0 && validRegistrationName(app) &&
		(configMapName == "" || validRegistrationName(configMapName))
}

func registrationConfigMapName(app, configured string) string {
	if configured != "" {
		return configured
	}
	return defaultConfigMapName(app)
}
