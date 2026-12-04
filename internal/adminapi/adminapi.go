package adminapi

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/karlrissland/homelab-api2mcp/internal/discovery"
	"github.com/karlrissland/homelab-api2mcp/internal/keys"
	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

// CredentialReloader rebuilds the upstream credential cache
// (internal/upstreamcreds) from the currently known app list. It is a
// narrow interface so adminapi does not need to import upstreamcreds
// directly, matching this package's existing dependency-inversion style.
type CredentialReloader interface {
	Reload(ctx context.Context, apps []*manifest.App) error
}

// API serves the reserved management tool set.
type API struct {
	humanMu         sync.Mutex
	registrationMu  sync.Mutex
	admissions      *discovery.Admissions
	client          kubernetes.Interface
	table           *discovery.Table
	store           *keys.Store
	agents          *keys.AgentKeys
	humans          *keys.HumanKeys
	creds           CredentialReloader
	internalBaseURL string
}

// AuthorizedAgent identifies one agent instance that should hold a key.
//
// Tier is a property of the agent instance itself (e.g. hlctl's Admin-tier
// Cluster Agent singleton), not of the registering app's own manifest tool
// tiers -- register_app mints/ensures a key matching this field directly,
// independent of whatever tool tiers the app declares (homelab-api2mcp#4).
// Tier is optional and defaults to manifest.TierUser for backward
// compatibility with callers sent before this field existed.
type AuthorizedAgent struct {
	AgentInstance string        `json:"agentInstance" jsonschema:"Agent instance name"`
	Namespace     string        `json:"namespace" jsonschema:"Agent namespace identifying the owner; authoritative keys are stored in the gateway namespace"`
	Tier          manifest.Tier `json:"tier,omitempty" jsonschema:"Tier the agent instance itself holds: user or admin; defaults to user if omitted"`
}

// RegisterAppParams declares a management-tool registration call.
type RegisterAppParams struct {
	APIVersion       int                         `json:"apiVersion,omitempty"`
	Owner            *manifest.RegistrationOwner `json:"owner,omitempty"`
	Expected         *RegistrationExpected       `json:"expected,omitempty"`
	Assets           map[string]string           `json:"assets,omitempty"`
	Namespace        string                      `json:"namespace" jsonschema:"Namespace owning the app ConfigMap"`
	ConfigMapName    string                      `json:"configMapName,omitempty" jsonschema:"Optional explicit ConfigMap name; defaults to <app>-mcp2rest"`
	Manifest         manifest.App                `json:"manifest" jsonschema:"Full manifest.App payload to validate and persist"`
	AuthorizedAgents []AuthorizedAgent           `json:"authorizedAgents,omitempty" jsonschema:"Agent instances that must each hold a key matching their own declared tier"`
}

// RegisterAppResult reports what register_app changed.
type RegisterAppResult struct {
	APIVersion      int                         `json:"apiVersion,omitempty"`
	AppName         string                      `json:"appName,omitempty"`
	Namespace       string                      `json:"namespace,omitempty"`
	ConfigMapName   string                      `json:"configMapName,omitempty"`
	Owner           *manifest.RegistrationOwner `json:"owner,omitempty"`
	CreatedKeys     []KeyRecord                 `json:"createdKeys,omitempty"`
	UID             string                      `json:"uid,omitempty"`
	ResourceVersion string                      `json:"resourceVersion,omitempty"`
	Generation      string                      `json:"generation,omitempty"`
	Diagnostics     []string                    `json:"diagnostics,omitempty"`
	Error           *RegistrationFailure        `json:"error,omitempty"`
}

// ListAppsResult wraps list_apps' array payload in an object. The MCP
// spec requires every tool outputSchema to be an object schema even when
// the primary payload is array-shaped -- a bare array/null union at the
// top level fails strict client-side schema validation and can abort an
// MCP client's entire connection to this server, not just this one tool
// (see homelab-api2mcp#3).
type ListAppsResult struct {
	Apps []*manifest.App `json:"apps"`
}

// ListKeysResult wraps list_keys' array payload in an object, for the
// same reason as ListAppsResult (homelab-api2mcp#3).
type ListKeysResult struct {
	Keys []KeyRecord `json:"keys"`
}

// DeregisterAppParams removes an app's registration ConfigMap.
type DeregisterAppParams struct {
	APIVersion          int                         `json:"apiVersion,omitempty"`
	Owner               *manifest.RegistrationOwner `json:"owner,omitempty"`
	Expected            *RegistrationExpected       `json:"expected,omitempty"`
	DrainTimeoutSeconds *int                        `json:"drainTimeoutSeconds,omitempty"`
	Namespace           string                      `json:"namespace" jsonschema:"Namespace owning the app ConfigMap"`
	AppName             string                      `json:"appName" jsonschema:"Registered app name"`
	ConfigMapName       string                      `json:"configMapName,omitempty" jsonschema:"Optional explicit ConfigMap name; defaults to <app>-mcp2rest"`
}

// DeregisterAppResult reports whether the app ConfigMap existed.
type DeregisterAppResult struct {
	APIVersion    int                         `json:"apiVersion,omitempty"`
	AppName       string                      `json:"appName,omitempty"`
	Namespace     string                      `json:"namespace,omitempty"`
	ConfigMapName string                      `json:"configMapName,omitempty"`
	Owner         *manifest.RegistrationOwner `json:"owner,omitempty"`
	Expected      *RegistrationExpected       `json:"expected,omitempty"`
	Removed       bool                        `json:"removed"`
	Withdrawn     bool                        `json:"withdrawn"`
	InFlight      int                         `json:"inFlight"`
	Error         *RegistrationFailure        `json:"error,omitempty"`
}

// GetManifestParams fetches one app manifest from discovery.
type GetManifestParams struct {
	AppName string `json:"appName" jsonschema:"Registered app name"`
}

// CreateKeyParams mints a key and writes the owning Secret.
type CreateKeyParams struct {
	AgentInstance string        `json:"agentInstance" jsonschema:"Agent instance name"`
	Namespace     string        `json:"namespace" jsonschema:"Agent namespace identifying the owner, not the gateway storage namespace"`
	Tier          manifest.Tier `json:"tier" jsonschema:"Key tier: user or admin"`
}

// KeyRecord is the management-tool view of one key.
type KeyRecord struct {
	AgentInstance string        `json:"agentInstance"`
	Namespace     string        `json:"namespace,omitempty"`
	Tier          manifest.Tier `json:"tier"`
	CreatedAt     string        `json:"createdAt"`
}

// CreateKeyResult returns the newly issued raw key material and agent identity.
type CreateKeyResult struct {
	AgentInstance string        `json:"agentInstance"`
	Namespace     string        `json:"namespace"`
	Tier          manifest.Tier `json:"tier"`
	Key           string        `json:"key"`
}

// GetKeyParams requests the current raw key for one agent instance+tier.
type GetKeyParams struct {
	AgentInstance string        `json:"agentInstance" jsonschema:"Agent instance name"`
	Namespace     string        `json:"namespace" jsonschema:"Agent namespace identifying the owner, not the gateway storage namespace"`
	Tier          manifest.Tier `json:"tier" jsonschema:"Tier to fetch: user or admin"`
}

// GetKeyResult returns persisted raw key material for an agent namespace,
// instance, and tier.
//
// Admin-tier provisioners use this result to reuse an agent's credential
// when configuring its harness. The gateway retains authoritative storage;
// provisioners own delivery and must protect the returned key material.
type GetKeyResult struct {
	AgentInstance string        `json:"agentInstance"`
	Namespace     string        `json:"namespace"`
	Tier          manifest.Tier `json:"tier"`
	Key           string        `json:"key"`
}

// RevokeKeyParams revokes either one raw key or every key matching an
// agent+tier in the target Secret.
type RevokeKeyParams struct {
	Namespace     string        `json:"namespace" jsonschema:"Agent namespace identifying the owner, not the gateway storage namespace"`
	AgentInstance string        `json:"agentInstance,omitempty" jsonschema:"Agent instance name (required unless rawKey is provided)"`
	Tier          manifest.Tier `json:"tier,omitempty" jsonschema:"Tier to revoke when revoking by agentInstance+tier"`
	RawKey        string        `json:"rawKey,omitempty" jsonschema:"Raw key to revoke directly"`
}

// RevokeKeyResult reports how many keys were revoked.
type RevokeKeyResult struct {
	AgentInstance string `json:"agentInstance"`
	Namespace     string `json:"namespace"`
	Revoked       int    `json:"revoked"`
}

// RotateKeyParams rotates every key for one agent+tier.
type RotateKeyParams struct {
	AgentInstance string        `json:"agentInstance" jsonschema:"Agent instance name"`
	Namespace     string        `json:"namespace" jsonschema:"Agent namespace identifying the owner, not the gateway storage namespace"`
	Tier          manifest.Tier `json:"tier" jsonschema:"Tier to rotate"`
}

// RotateKeyResult reports the new key and how many old keys were revoked.
type RotateKeyResult struct {
	AgentInstance string        `json:"agentInstance"`
	Namespace     string        `json:"namespace"`
	Tier          manifest.Tier `json:"tier"`
	Key           string        `json:"key"`
	Revoked       int           `json:"revoked"`
}

// ReloadCacheResult reports how many apps' credentials were reloaded.
type ReloadCacheResult struct {
	Apps int `json:"apps"`
}

// New constructs the management API.
func New(client kubernetes.Interface, table *discovery.Table, store *keys.Store, agents *keys.AgentKeys, creds CredentialReloader) (*API, error) {
	switch {
	case client == nil:
		return nil, fmt.Errorf("new admin api: kubernetes client is required")
	case table == nil:
		return nil, fmt.Errorf("new admin api: discovery table is required")
	case store == nil:
		return nil, fmt.Errorf("new admin api: key store is required")
	case agents == nil:
		return nil, fmt.Errorf("new admin api: agent key repository is required")
	case creds == nil:
		return nil, fmt.Errorf("new admin api: credential reloader is required")
	default:
		api := &API{client: client, table: table, store: store, agents: agents, creds: creds, admissions: discovery.NewAdmissions()}
		for _, app := range table.List() {
			if app.Registration != nil {
				api.admissions.Observe(app.Name, app.Registration.Generation)
			}
		}
		return api, nil
	}
}

// SetInternalBaseURL records this mcp2rest instance's own in-cluster base
// URL (e.g. "http://mcp2rest.mcp2rest.svc.cluster.local:8080"), used to
// populate manifest.App.MCPInternalURL on list_apps/get_manifest
// responses. A setter rather than a New(...) constructor parameter so
// this doesn't ripple through every existing adminapi.New call site; it
// is optional -- leaving it unset (as in tests) simply omits the field.
func (a *API) SetInternalBaseURL(baseURL string) {
	a.internalBaseURL = strings.TrimSuffix(baseURL, "/")
}

// RegisterTools adds the reserved management tools to server, authorizing
// every call with the provided raw API key.
func (a *API) RegisterTools(server *mcp.Server, apiKey string) {
	a.registerRegistrationTools(server, apiKey)
	if a.humans != nil {
		a.registerHumanTools(server, apiKey)
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:         "register_app",
		OutputSchema: registrationOutputSchema(),
		Description:  "Register or update an app in this mcp2rest gateway by validating its manifest and upserting its discovery ConfigMap. Requires an admin-tier gateway key. Use to publish the app's separate MCP endpoint, not to call its API or connect a harness. Legacy calls ensure a key for each namespace-qualified authorized agent at that agent's declared tier (default user); authorizedAgents is not an app access allowlist. Installed apiVersion 1 requires a real stored admin, owner and CAS precondition, replaces the whole desired set, and never issues keys.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"apiVersion":    map[string]any{"type": "integer"},
				"owner":         map[string]any{"type": "object"},
				"expected":      map[string]any{"type": "object"},
				"assets":        map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"namespace":     map[string]any{"type": "string"},
				"configMapName": map[string]any{"type": "string"},
				"manifest":      map[string]any{"type": "object"},
				"authorizedAgents": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"agentInstance": map[string]any{"type": "string"},
							"namespace":     map[string]any{"type": "string"},
						},
						"required": []string{"agentInstance", "namespace"},
					},
				},
			},
			"required": []string{"namespace", "manifest"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, params RegisterAppParams) (*mcp.CallToolResult, any, error) {
		if params.APIVersion != 0 || params.Owner != nil || params.Expected != nil {
			if err := a.requireRegistrationAdmin(ctx, apiKey); err != nil {
				return registrationResponse(nil, err)
			}
			if err := validateRegistrationInput(req, &params); err != nil {
				return registrationResponse(nil, err)
			}
			result, err := a.RegisterApp(ctx, params)
			return registrationResponse(result, err)
		}
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, RegisterAppResult{}, err
		}
		result, err := a.RegisterApp(ctx, params)
		return nil, result, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:         "deregister_app",
		OutputSchema: registrationOutputSchema(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"apiVersion":          map[string]any{"type": "integer"},
				"namespace":           map[string]any{"type": "string"},
				"appName":             map[string]any{"type": "string"},
				"configMapName":       map[string]any{"type": "string"},
				"owner":               map[string]any{"type": "object"},
				"expected":            map[string]any{"type": "object"},
				"drainTimeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 30},
			},
			"required": []string{"namespace", "appName"},
		},
		Description: "Remove one app registration from this mcp2rest gateway by deleting its discovery ConfigMap. Requires an admin-tier gateway key. Use to stop advertising the app's gateway endpoint; this does not uninstall the app or revoke existing gateway keys.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params DeregisterAppParams) (*mcp.CallToolResult, any, error) {
		if params.APIVersion != 0 || params.Owner != nil || params.Expected != nil || params.DrainTimeoutSeconds != nil {
			if err := a.requireRegistrationAdmin(ctx, apiKey); err != nil {
				return registrationResponse(nil, err)
			}
			if err := validateRegistrationInput(req, &params); err != nil {
				return registrationResponse(nil, err)
			}
			result, err := a.DeregisterApp(ctx, params)
			return registrationResponse(result, err)
		}
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, DeregisterAppResult{}, err
		}
		result, err := a.DeregisterApp(ctx, params)
		return nil, result, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "list_apps",
		Description: "Read app registrations from this mcp2rest gateway's live discovery table. Requires an admin-tier gateway key. " +
			"Use to find declared tools, schemas, and each app's separate MCP endpoint; this does not call app APIs, connect a harness, or return an API key. " +
			"Configure a separate MCP client connection with an agent gateway key: prefer mcpInternalUrl for in-cluster access when returned; otherwise combine mcpEndpointPath with the operator-supplied gateway base URL. " +
			"Returned app tool names cannot be called on this management session. Native registrations have no local tools; discover them on their app endpoint.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListAppsResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, ListAppsResult{}, err
		}
		apps := a.table.List()
		result := make([]*manifest.App, len(apps))
		for i, app := range apps {
			// Copy before mutating -- app points at the discovery
			// table's own stored object, shared across requests.
			copied := *app
			copied.MCPEndpointPath = mcpEndpointPath(copied.Name)
			copied.MCPInternalURL = a.internalMCPURL(copied.Name)
			result[i] = &copied
		}
		return nil, ListAppsResult{Apps: result}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_manifest",
		Description: "Read one app's registered manifest from this mcp2rest gateway by app name, including declared tool descriptions, schemas, and tiers. Requires an admin-tier gateway key. " +
			"Use to inspect registration and connection details; this does not change registration, connect a harness, call app APIs, or return an API key. " +
			"Configure a separate MCP client connection with an agent gateway key: prefer mcpInternalUrl for in-cluster access when returned; otherwise combine mcpEndpointPath with the operator-supplied gateway base URL. " +
			"Returned app tool names cannot be called on this management session. Native registrations have no local tools; discover them on their app endpoint.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, params GetManifestParams) (*mcp.CallToolResult, manifest.App, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, manifest.App{}, err
		}
		app, err := a.GetManifest(ctx, params)
		return nil, app, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_key",
		Description: "Create and return a raw user- or admin-tier key for one namespace-qualified agent in this mcp2rest gateway. Requires an admin-tier gateway key. Use to provision gateway access; the new key is persisted in the gateway namespace, and the caller must protect and deliver it to the agent. Gateway keys are not app-scoped or upstream API credentials.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, params CreateKeyParams) (*mcp.CallToolResult, CreateKeyResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, CreateKeyResult{}, err
		}
		result, err := a.CreateKey(ctx, params)
		return nil, result, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_keys",
		Description: "Read agent-key metadata known to this mcp2rest gateway: agent identities, namespaces, tiers, and creation times. Requires an admin-tier gateway key. Use to audit issued gateway keys; does not return raw keys or create, rotate, or revoke them.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListKeysResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, ListKeysResult{}, err
		}
		return nil, ListKeysResult{Keys: a.ListKeys(ctx)}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_key",
		Description: "Retrieve a persisted raw key from this mcp2rest gateway for one agent namespace, instance, and tier, including after restart. Requires an admin-tier gateway key. " +
			"Use to configure a harness that needs an existing literal gateway credential; protect the returned secret. This does not create or rotate a key, and the key is not an upstream API credential.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, params GetKeyParams) (*mcp.CallToolResult, GetKeyResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, GetKeyResult{}, err
		}
		result, err := a.GetKey(ctx, params)
		return nil, result, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "revoke_key",
		Description: "Revoke gateway access in this mcp2rest gateway for one raw key or the keys matching an agent instance and tier in the supplied agent namespace. Requires an admin-tier gateway key. Use to withdraw compromised or obsolete gateway credentials; this does not revoke server-owned upstream API credentials.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, params RevokeKeyParams) (*mcp.CallToolResult, RevokeKeyResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, RevokeKeyResult{}, err
		}
		result, err := a.RevokeKey(ctx, params)
		return nil, result, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "rotate_key",
		Description: "Replace gateway credentials in this mcp2rest gateway for one agent namespace, instance, and tier, revoking the prior keys. Requires an admin-tier gateway key. Use for manual rotation; protect and deliver the returned raw key to the agent. This does not rotate server-owned upstream API credentials.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, params RotateKeyParams) (*mcp.CallToolResult, RotateKeyResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, RotateKeyResult{}, err
		}
		result, err := a.RotateKey(ctx, params)
		return nil, result, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "reload_cache",
		Description: "Reload this mcp2rest gateway's server-owned upstream credential cache from Secrets for persisted app registrations. Requires an admin-tier gateway key. Use after provisioning or rotating an app's api-keys/mcp-keys Secret; this does not rotate credentials or return their values, and does not depend on informer delivery.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ReloadCacheResult, error) {
		if err := a.requireAdmin(apiKey); err != nil {
			return nil, ReloadCacheResult{}, err
		}
		result, err := a.ReloadCache(ctx)
		return nil, result, err
	})
}

// RegisterApp validates and persists one manifest and ensures each authorized
// agent instance holds a key matching its own declared tier (defaulting to
// user when omitted), independent of which tool tiers this app's manifest
// happens to declare (homelab-api2mcp#4).
func (a *API) RegisterApp(ctx context.Context, params RegisterAppParams) (RegisterAppResult, error) {
	a.registrationMu.Lock()
	defer a.registrationMu.Unlock()
	if params.APIVersion != 0 {
		return a.registerInstalledApp(ctx, params)
	}
	if params.Owner != nil || params.Expected != nil || params.Manifest.Mode != "" || params.Manifest.MCPApps != nil || len(params.Assets) != 0 {
		return RegisterAppResult{}, registrationError("unsupported_version")
	}
	if strings.TrimSpace(params.Namespace) == "" {
		return RegisterAppResult{}, fmt.Errorf("register app: namespace is required")
	}
	app := params.Manifest
	if registered, ok := a.table.Get(app.Name); ok && registered.Registration != nil {
		return RegisterAppResult{}, registrationError("ownership_conflict")
	}
	if err := app.Validate(); err != nil {
		return RegisterAppResult{}, fmt.Errorf("register app: invalid manifest: %w", err)
	}

	configMapName := params.ConfigMapName
	if configMapName == "" {
		configMapName = defaultConfigMapName(app.Name)
	}
	cm, err := discovery.BuildConfigMap(params.Namespace, configMapName, app)
	if err != nil {
		return RegisterAppResult{}, fmt.Errorf("register app %q: build configmap: %w", app.Name, err)
	}
	if err := a.upsertConfigMap(ctx, cm); err != nil {
		return RegisterAppResult{}, fmt.Errorf("register app %q: upsert configmap: %w", app.Name, err)
	}

	createdKeys := make([]KeyRecord, 0, len(params.AuthorizedAgents))
	for _, agent := range params.AuthorizedAgents {
		tier := agent.Tier
		if tier == "" {
			tier = manifest.TierUser
		}
		if !tier.Valid() {
			return RegisterAppResult{}, fmt.Errorf("register app %q: agent %s/%s: invalid tier %q", app.Name, agent.Namespace, agent.AgentInstance, agent.Tier)
		}
		key, created, err := a.agents.Ensure(ctx, agent.AgentInstance, agent.Namespace, tier)
		if err != nil {
			return RegisterAppResult{}, fmt.Errorf("register app %q: ensure key for %s/%s: %w", app.Name, agent.Namespace, agent.AgentInstance, err)
		}
		if created {
			record, _ := a.store.LookupStored(key)
			createdKeys = append(createdKeys, formatKeyRecord(record))
		}
	}

	return RegisterAppResult{
		AppName:       app.Name,
		Namespace:     params.Namespace,
		ConfigMapName: configMapName,
		CreatedKeys:   createdKeys,
	}, nil
}

// DeregisterApp removes one registration ConfigMap. Existing keys are left in
// place until individually revoked by an admin.
func (a *API) DeregisterApp(ctx context.Context, params DeregisterAppParams) (DeregisterAppResult, error) {
	a.registrationMu.Lock()
	defer a.registrationMu.Unlock()
	if params.APIVersion != 0 {
		return a.deregisterInstalledApp(ctx, params)
	}
	if params.Owner != nil || params.Expected != nil || params.DrainTimeoutSeconds != nil {
		return DeregisterAppResult{}, registrationError("unsupported_version")
	}
	if strings.TrimSpace(params.Namespace) == "" {
		return DeregisterAppResult{}, fmt.Errorf("deregister app: namespace is required")
	}
	if strings.TrimSpace(params.AppName) == "" {
		return DeregisterAppResult{}, fmt.Errorf("deregister app: appName is required")
	}

	configMapName := params.ConfigMapName
	if configMapName == "" {
		configMapName = defaultConfigMapName(params.AppName)
	}

	existing, err := a.client.CoreV1().ConfigMaps(params.Namespace).Get(ctx, configMapName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return DeregisterAppResult{}, err
	}
	if err == nil && installedMetadata(existing.Annotations) {
		return DeregisterAppResult{}, registrationError("ownership_conflict")
	}
	err = a.client.CoreV1().ConfigMaps(params.Namespace).Delete(ctx, configMapName, metav1.DeleteOptions{})
	removed := true
	if err != nil {
		if apierrors.IsNotFound(err) {
			removed = false
		} else {
			return DeregisterAppResult{}, fmt.Errorf("deregister app %q: delete configmap: %w", params.AppName, err)
		}
	}

	return DeregisterAppResult{
		AppName:       params.AppName,
		Namespace:     params.Namespace,
		ConfigMapName: configMapName,
		Removed:       removed,
	}, nil
}

// mcpEndpointPath returns an app's own mcp2rest-proxied MCP endpoint
// path, e.g. "/metube/mcp" -- always "/" + app name + "/mcp", mirroring
// runtime.go's routing convention. Deliberately generic/app-name-driven,
// never hard-coded to any single app.
func mcpEndpointPath(appName string) string {
	return "/" + appName + "/mcp"
}

// internalMCPURL returns an app's full, ready-to-use in-cluster MCP
// endpoint URL (e.g. "http://mcp2rest.mcp2rest.svc.cluster.local:8080/
// metube/mcp"), or "" if this instance's internal base URL hasn't been
// configured (SetInternalBaseURL was never called, e.g. in unit tests).
func (a *API) internalMCPURL(appName string) string {
	if a.internalBaseURL == "" {
		return ""
	}
	return a.internalBaseURL + mcpEndpointPath(appName)
}

// GetManifest returns the live manifest from discovery.
func (a *API) GetManifest(_ context.Context, params GetManifestParams) (manifest.App, error) {
	if strings.TrimSpace(params.AppName) == "" {
		return manifest.App{}, fmt.Errorf("get manifest: appName is required")
	}
	app, ok := a.table.Get(params.AppName)
	if !ok {
		return manifest.App{}, fmt.Errorf("get manifest: app %q not found", params.AppName)
	}
	result := *app
	result.MCPEndpointPath = mcpEndpointPath(result.Name)
	result.MCPInternalURL = a.internalMCPURL(result.Name)
	return result, nil
}

// ReloadCache rebuilds upstream credentials from persisted app registrations,
// including registrations whose informer events are still pending.
func (a *API) ReloadCache(ctx context.Context) (ReloadCacheResult, error) {
	a.registrationMu.Lock()
	defer a.registrationMu.Unlock()
	apps, err := a.table.Snapshot(ctx)
	if err != nil {
		if creds, ok := a.creds.(registrationCredentials); ok {
			for _, app := range a.table.List() {
				if app.Registration != nil {
					creds.Withdraw(app.Name, app.Registration.Generation)
				}
			}
		}
		return ReloadCacheResult{}, fmt.Errorf("reload cache: %w", err)
	}
	if err := a.creds.Reload(ctx, apps); err != nil {
		return ReloadCacheResult{}, fmt.Errorf("reload cache: %w", err)
	}
	for _, app := range apps {
		if app.Registration != nil {
			a.admissions.Observe(app.Name, app.Registration.Generation)
			a.table.ApplyConfigMap(*app)
		}
	}
	return ReloadCacheResult{Apps: len(apps)}, nil
}

// CreateKey mints and persists a new key for one agent instance.
func (a *API) CreateKey(ctx context.Context, params CreateKeyParams) (CreateKeyResult, error) {
	if err := validateAgentTierParams(params.AgentInstance, params.Namespace, params.Tier, "create key"); err != nil {
		return CreateKeyResult{}, err
	}

	key, err := a.agents.Create(ctx, params.AgentInstance, params.Namespace, params.Tier)
	if err != nil {
		return CreateKeyResult{}, fmt.Errorf("create key for %s/%s: %w", params.Namespace, params.AgentInstance, err)
	}

	return CreateKeyResult{
		AgentInstance: params.AgentInstance,
		Namespace:     params.Namespace,
		Tier:          params.Tier,
		Key:           key,
	}, nil
}

// ListKeys returns every known key record without raw key material.
func (a *API) ListKeys(context.Context) []KeyRecord {
	records := a.store.List()
	out := make([]KeyRecord, 0, len(records))
	for _, record := range records {
		if record.HomelabUserID != "" {
			continue
		}
		out = append(out, formatKeyRecord(record))
	}
	return out
}

// GetKey returns a persisted key for one namespace-qualified agent and tier.
func (a *API) GetKey(ctx context.Context, params GetKeyParams) (GetKeyResult, error) {
	if err := validateAgentTierParams(params.AgentInstance, params.Namespace, params.Tier, "get key"); err != nil {
		return GetKeyResult{}, err
	}

	key, err := a.agents.Get(ctx, params.AgentInstance, params.Namespace, params.Tier)
	if err != nil {
		return GetKeyResult{}, fmt.Errorf("get key for %s/%s: %w", params.Namespace, params.AgentInstance, err)
	}
	return GetKeyResult{AgentInstance: params.AgentInstance, Namespace: params.Namespace, Tier: params.Tier, Key: key}, nil
}

// RevokeKey removes one or more keys and updates the owning Secret.
func (a *API) RevokeKey(ctx context.Context, params RevokeKeyParams) (RevokeKeyResult, error) {
	if strings.TrimSpace(params.Namespace) == "" {
		return RevokeKeyResult{}, fmt.Errorf("revoke key: namespace is required")
	}
	if params.RawKey == "" && strings.TrimSpace(params.AgentInstance) == "" {
		return RevokeKeyResult{}, fmt.Errorf("revoke key: agentInstance is required when rawKey is not provided")
	}
	if params.RawKey == "" && !params.Tier.Valid() {
		return RevokeKeyResult{}, fmt.Errorf("revoke key for agent instance %q: invalid tier %q", params.AgentInstance, params.Tier)
	}

	agentInstance, revoked, err := a.agents.Revoke(ctx, params.AgentInstance, params.Namespace, params.Tier, params.RawKey)
	if err != nil {
		return RevokeKeyResult{}, fmt.Errorf("revoke key: %w", err)
	}

	return RevokeKeyResult{
		AgentInstance: agentInstance,
		Namespace:     params.Namespace,
		Revoked:       revoked,
	}, nil
}

// RotateKey replaces every existing key for one agent instance+tier with one
// newly minted key.
func (a *API) RotateKey(ctx context.Context, params RotateKeyParams) (RotateKeyResult, error) {
	if err := validateAgentTierParams(params.AgentInstance, params.Namespace, params.Tier, "rotate key"); err != nil {
		return RotateKeyResult{}, err
	}

	key, revoked, err := a.agents.Rotate(ctx, params.AgentInstance, params.Namespace, params.Tier)
	if err != nil {
		return RotateKeyResult{}, fmt.Errorf("rotate key for %s/%s: %w", params.Namespace, params.AgentInstance, err)
	}

	return RotateKeyResult{
		AgentInstance: params.AgentInstance,
		Namespace:     params.Namespace,
		Tier:          params.Tier,
		Key:           key,
		Revoked:       revoked,
	}, nil
}

func (a *API) requireAdmin(apiKey string) error {
	// Look up before checking for an empty key: when the store has
	// auth disabled (MCP2REST_DISABLE_AUTH), Lookup succeeds
	// unconditionally, including for an empty key. Checking apiKey == ""
	// first would bypass that and always reject no-key callers even
	// with auth disabled.
	record, ok := a.store.Lookup(apiKey)
	if !ok {
		if apiKey == "" {
			return fmt.Errorf("admin key is required")
		}
		return fmt.Errorf("admin key is invalid")
	}
	if !record.Tier.Satisfies(manifest.TierAdmin) {
		return fmt.Errorf("admin tier is required")
	}
	return nil
}

func (a *API) upsertConfigMap(ctx context.Context, cm *corev1.ConfigMap) error {
	configMaps := a.client.CoreV1().ConfigMaps(cm.Namespace)
	existing, err := configMaps.Get(ctx, cm.Name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		if installedMetadata(existing.Annotations) {
			return registrationError("ownership_conflict")
		}
		_, err = configMaps.Create(ctx, cm, metav1.CreateOptions{})
		return err
	}

	existing.Labels = cm.Labels
	existing.Data = cm.Data
	_, err = configMaps.Update(ctx, existing, metav1.UpdateOptions{})
	return err
}

func defaultConfigMapName(appName string) string {
	return fmt.Sprintf("%s-mcp2rest", appName)
}

func formatKeyRecord(record keys.Record) KeyRecord {
	return KeyRecord{
		AgentInstance: record.AgentInstance,
		Namespace:     record.Namespace,
		Tier:          record.Tier,
		CreatedAt:     record.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

func validateAgentTierParams(agentInstance, namespace string, tier manifest.Tier, verb string) error {
	switch {
	case strings.TrimSpace(agentInstance) == "":
		return fmt.Errorf("%s: agentInstance is required", verb)
	case strings.TrimSpace(namespace) == "":
		return fmt.Errorf("%s for agent instance %q: namespace is required", verb, agentInstance)
	case !tier.Valid():
		return fmt.Errorf("%s for agent instance %q: invalid tier %q", verb, agentInstance, tier)
	default:
		return nil
	}
}
