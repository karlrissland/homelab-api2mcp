package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
	yaml "gopkg.in/yaml.v2"
)

const (
	// AppLabelKey marks ConfigMaps that publish mcp2rest app manifests.
	AppLabelKey = "mcp2rest.homelab.dev/app"

	// ManagedByLabelKey identifies the registration's lifecycle manager.
	ManagedByLabelKey = "app.kubernetes.io/managed-by"
	// RegistrationAPIVersionAnnotation opts a hlctl registration into the v1 contract.
	RegistrationAPIVersionAnnotation = "mcp2rest.homelab.dev/registration-api-version"
	// OwnerAnnotationPrefix contains installed registration owner identifiers.
	OwnerAnnotationPrefix = "hlctl.homelab.dev/"
	// OverlayDiagnosticAnnotation preserves a sanitized optional-overlay failure.
	OverlayDiagnosticAnnotation = "mcp2rest.homelab.dev/overlay-diagnostic"

	manifestYAMLKey = "manifest.yaml"
	manifestYMLKey  = "manifest.yml"
	manifestJSONKey = "manifest.json"
)

// Table maintains the live app routing table populated from ConfigMaps.
type Table struct {
	client   kubernetes.Interface
	informer cache.SharedIndexInformer
	synced   cache.InformerSynced

	mu          sync.RWMutex
	routes      map[string]*manifest.App
	sourceToApp map[string]string
	appToSource map[string]string
}

// New builds a routing table backed by a ConfigMap informer that watches
// all namespaces for ConfigMaps carrying AppLabelKey.
func New(client kubernetes.Interface) (*Table, error) {
	if client == nil {
		return nil, errors.New("create discovery table: client is required")
	}

	factory := informers.NewSharedInformerFactoryWithOptions(
		client,
		0,
		informers.WithNamespace(metav1.NamespaceAll),
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = AppLabelKey
		}),
	)

	table := &Table{
		client:      client,
		informer:    factory.Core().V1().ConfigMaps().Informer(),
		routes:      make(map[string]*manifest.App),
		sourceToApp: make(map[string]string),
		appToSource: make(map[string]string),
	}

	registration, err := table.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    table.onAdd,
		UpdateFunc: table.onUpdate,
		DeleteFunc: table.onDelete,
	})
	if err != nil {
		return nil, fmt.Errorf("create discovery table: add informer handler: %w", err)
	}
	table.synced = registration.HasSynced

	return table, nil
}

// Run starts the informer, waits for the initial cache sync, and keeps the
// routing table updated until ctx is canceled.
func (t *Table) Run(ctx context.Context) error {
	if ctx == nil {
		return errors.New("run discovery table: context is required")
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		t.informer.Run(ctx.Done())
	}()

	if err := t.WaitForSync(ctx); err != nil {
		if err := ctx.Err(); err != nil {
			<-runDone
			return nil
		}
		return errors.New("run discovery table: wait for cache sync: informer did not sync")
	}

	<-ctx.Done()
	<-runDone
	return nil
}

// WaitForSync waits until initial ConfigMaps have been applied to the routing
// table, not just received by the informer.
func (t *Table) WaitForSync(ctx context.Context) error {
	if !cache.WaitForCacheSync(ctx.Done(), t.synced) {
		return fmt.Errorf("wait for discovery sync: %w", ctx.Err())
	}
	return nil
}

// Snapshot reads persisted registrations directly, so an explicit credential
// reload cannot miss an app whose informer event has not been processed yet.
func (t *Table) Snapshot(ctx context.Context) ([]*manifest.App, error) {
	configMaps, err := t.client.CoreV1().ConfigMaps(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: AppLabelKey})
	if err != nil {
		return nil, fmt.Errorf("list app registrations: %w", err)
	}
	apps := make([]*manifest.App, 0, len(configMaps.Items))
	seen := make(map[string]bool, len(configMaps.Items))
	for i := range configMaps.Items {
		app, err := ParseConfigMap(&configMaps.Items[i])
		if err != nil {
			return nil, fmt.Errorf("read app registrations: %w", err)
		}
		if seen[app.Name] {
			return nil, fmt.Errorf("read app registrations: duplicate app %q", app.Name)
		}
		seen[app.Name] = true
		apps = append(apps, app)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	return apps, nil
}

// Get returns the app registered under appName.
func (t *Table) Get(appName string) (*manifest.App, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	app, ok := t.routes[appName]
	if !ok {
		return nil, false
	}

	return cloneApp(app), true
}

// List returns all discovered apps sorted by name.
func (t *Table) List() []*manifest.App {
	t.mu.RLock()
	defer t.mu.RUnlock()

	apps := make([]*manifest.App, 0, len(t.routes))
	for _, app := range t.routes {
		apps = append(apps, cloneApp(app))
	}

	sort.Slice(apps, func(i, j int) bool {
		return apps[i].Name < apps[j].Name
	})

	return apps
}

// ParseConfigMap decodes a labeled ConfigMap into a validated manifest.App.
func ParseConfigMap(cm *corev1.ConfigMap) (*manifest.App, error) {
	if cm == nil {
		return nil, errors.New("parse configmap: configmap is required")
	}

	labelValue, ok := cm.Labels[AppLabelKey]
	if !ok || labelValue == "" {
		return nil, fmt.Errorf("parse configmap %s/%s: missing label %q", cm.Namespace, cm.Name, AppLabelKey)
	}

	sourceKey, rawManifest, err := selectManifestSource(cm)
	if err != nil {
		return nil, fmt.Errorf("parse configmap %s/%s: %w", cm.Namespace, cm.Name, err)
	}

	app, err := decodeManifest(sourceKey, rawManifest)
	if err != nil {
		return nil, fmt.Errorf("parse configmap %s/%s: decode %q: %w", cm.Namespace, cm.Name, sourceKey, err)
	}

	if app.Name != labelValue {
		return nil, fmt.Errorf(
			"parse configmap %s/%s: manifest name %q does not match label %s=%q",
			cm.Namespace,
			cm.Name,
			app.Name,
			AppLabelKey,
			labelValue,
		)
	}

	app.Namespace = cm.Namespace
	if err := app.Validate(); err != nil {
		return nil, fmt.Errorf("parse configmap %s/%s: validate manifest: %w", cm.Namespace, cm.Name, err)
	}
	owner, err := ReadOwner(cm)
	if err != nil {
		return nil, fmt.Errorf("parse configmap %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	if len(cm.BinaryData) != 0 && (owner != nil || app.Mode != "" || app.MCPApps != nil || len(app.Diagnostics) != 0 || hasMCPAppAssets(cm.Data)) {
		return nil, errors.New("parse configmap: registration binaryData is not supported")
	}
	if owner != nil {
		if app.Mode == "" {
			return nil, errors.New("parse configmap: v1 registration requires an explicit mode")
		}
		if cm.UID == "" || cm.ResourceVersion == "" {
			return nil, errors.New("parse configmap: v1 registration requires persisted UID and resourceVersion")
		}
		if configMapDataBytes(cm.Data) > manifest.RegistrationDataBytes {
			return nil, fmt.Errorf("parse configmap: registration data exceeds the size limit: %w", manifest.ErrLimitExceeded)
		}
		app.Registration = &manifest.RegistrationIdentity{
			Owner: *owner, UID: string(cm.UID), ResourceVersion: cm.ResourceVersion,
			ConfigMapName: cm.Name,
			Generation:    manifest.RegistrationGeneration(string(cm.UID), cm.ResourceVersion),
		}
	}
	assets := make(map[string]string)
	for key, value := range cm.Data {
		if key != sourceKey {
			assets[key] = value
		}
	}
	if app.MCPApps != nil || len(app.Diagnostics) != 0 || hasMCPAppAssets(assets) || (owner != nil && len(assets) != 0) {
		overlayErr := app.ValidateMCPApps(assets)
		if configMapDataBytes(cm.Data) > manifest.RegistrationDataBytes {
			overlayErr = manifest.ErrLimitExceeded
		} else if len(app.Diagnostics) != 0 && overlayErr == nil {
			overlayErr = manifest.ErrAssetInvalid
		}
		if overlayErr != nil {
			app.UIDiagnostics = app.MCPAppsDiagnostics(overlayErr)
			app.MCPApps = nil
			app.Assets = nil
			app.Diagnostics = []string{manifest.MCPAppsDiagnostic}
		} else {
			app.Assets = assets
		}
	}
	if cm.Annotations[OverlayDiagnosticAnnotation] == manifest.MCPAppsDiagnostic && len(app.Diagnostics) == 0 {
		app.Diagnostics = []string{manifest.MCPAppsDiagnostic}
		app.UIDiagnostics = app.MCPAppsDiagnostics(manifest.ErrAssetInvalid)
	}

	return app, nil
}

// BuildConfigMap encodes app into a discovery-compatible ConfigMap.
func BuildConfigMap(namespace, name string, app manifest.App) (*corev1.ConfigMap, error) {
	if namespace == "" {
		return nil, errors.New("build configmap: namespace is required")
	}
	if name == "" {
		return nil, errors.New("build configmap: name is required")
	}
	if err := app.Validate(); err != nil {
		return nil, fmt.Errorf("build configmap %s/%s: validate manifest: %w", namespace, name, err)
	}
	if err := app.ValidateMCPApps(app.Assets); err != nil {
		return nil, fmt.Errorf("build configmap %s/%s: %w", namespace, name, err)
	}

	encoded, err := encodeManifest(app)
	if err != nil {
		return nil, fmt.Errorf("build configmap %s/%s: %w", namespace, name, err)
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			Labels: map[string]string{
				AppLabelKey: app.Name,
			},
		},
		Data: map[string]string{
			manifestYAMLKey: string(encoded),
		},
	}
	for key, value := range app.Assets {
		cm.Data[key] = value
	}
	if app.Registration != nil {
		if app.Mode == "" {
			return nil, errors.New("build configmap: v1 registration requires an explicit mode")
		}
		if err := SetOwner(cm, app.Registration.Owner); err != nil {
			return nil, fmt.Errorf("build configmap: %w", err)
		}
	}
	if (app.Mode != "" || app.Registration != nil || app.MCPApps != nil) && configMapDataBytes(cm.Data) > manifest.RegistrationDataBytes {
		return nil, fmt.Errorf("build configmap: registration data exceeds the size limit: %w", manifest.ErrLimitExceeded)
	}
	return cm, nil
}

// ValidateRegistrationData bounds the serialized manifest and every supplied
// asset key and value, independently of base or optional-overlay validity.
// Call it before stripping invalid optional UI so discarded assets still count.
func ValidateRegistrationData(app manifest.App) error {
	encoded, err := encodeManifest(app)
	if err != nil {
		return fmt.Errorf("validate registration data: %w", err)
	}
	size := len(manifestYAMLKey) + len(encoded)
	for key, value := range app.Assets {
		// Count every submitted asset, including an invalid reserved-key collision.
		size += len(key) + len(value)
	}
	if size > manifest.RegistrationDataBytes {
		return fmt.Errorf("validate registration data: registration data exceeds the size limit: %w", manifest.ErrLimitExceeded)
	}
	return nil
}

func encodeManifest(app manifest.App) ([]byte, error) {
	manifestApp := cloneApp(&app)
	manifestApp.Namespace = ""
	manifestApp.MCPEndpointPath = ""
	manifestApp.MCPInternalURL = ""

	// Honor the JSON wire contract, including absent versus empty schemas,
	// when persisting the manifest as YAML.
	jsonBytes, err := json.Marshal(manifestApp)
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	var wireManifest map[string]any
	if err := json.Unmarshal(jsonBytes, &wireManifest); err != nil {
		return nil, fmt.Errorf("decode encoded manifest: %w", err)
	}
	delete(wireManifest, "namespace")
	encoded, err := yaml.Marshal(wireManifest)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	return encoded, nil
}

// ReadOwner returns validated ownership only for explicitly marked hlctl v1 registrations.
// Namespace UID authorization is the admission layer's responsibility.
func ReadOwner(cm *corev1.ConfigMap) (*manifest.RegistrationOwner, error) {
	if cm == nil {
		return nil, errors.New("read registration owner: configmap is required")
	}
	if cm.Labels[ManagedByLabelKey] != "hlctl" || cm.Annotations[RegistrationAPIVersionAnnotation] != "1" {
		return nil, nil
	}
	o := &manifest.RegistrationOwner{
		App:             cm.Annotations[OwnerAnnotationPrefix+"app"],
		Instance:        cm.Annotations[OwnerAnnotationPrefix+"instance"],
		NamespaceUID:    cm.Annotations[OwnerAnnotationPrefix+"namespace-uid"],
		Release:         cm.Annotations[OwnerAnnotationPrefix+"release"],
		InstallationUID: cm.Annotations[OwnerAnnotationPrefix+"installation-uid"],
		RegistrationID:  cm.Annotations[OwnerAnnotationPrefix+"registration-id"],
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	return o, nil
}

// SetOwner writes validated ownership and the hlctl v1 registration markers.
// ConfigMap UID and resourceVersion are assigned by Kubernetes, not this codec.
func SetOwner(cm *corev1.ConfigMap, owner manifest.RegistrationOwner) error {
	if cm == nil {
		return errors.New("set registration owner: configmap is required")
	}
	if err := owner.Validate(); err != nil {
		return err
	}
	if cm.Labels == nil {
		cm.Labels = make(map[string]string)
	}
	if cm.Annotations == nil {
		cm.Annotations = make(map[string]string)
	}
	cm.Labels[ManagedByLabelKey] = "hlctl"
	cm.Annotations[RegistrationAPIVersionAnnotation] = "1"
	cm.Annotations[OwnerAnnotationPrefix+"app"] = owner.App
	cm.Annotations[OwnerAnnotationPrefix+"instance"] = owner.Instance
	cm.Annotations[OwnerAnnotationPrefix+"namespace-uid"] = owner.NamespaceUID
	cm.Annotations[OwnerAnnotationPrefix+"release"] = owner.Release
	cm.Annotations[OwnerAnnotationPrefix+"installation-uid"] = owner.InstallationUID
	cm.Annotations[OwnerAnnotationPrefix+"registration-id"] = owner.RegistrationID
	return nil
}

func configMapDataBytes(data map[string]string) int {
	total := 0
	for key, value := range data {
		total += len(key) + len(value)
	}
	return total
}

func hasMCPAppAssets(assets map[string]string) bool {
	for key := range assets {
		if strings.HasPrefix(key, "mcp-app-") {
			return true
		}
	}
	return false
}

func (t *Table) onAdd(obj any) {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		log.Printf("discovery: ignoring add event with unexpected object type %T", obj)
		return
	}

	t.upsert(cm)
}

func (t *Table) onUpdate(_, newObj any) {
	cm, ok := newObj.(*corev1.ConfigMap)
	if !ok {
		log.Printf("discovery: ignoring update event with unexpected object type %T", newObj)
		return
	}

	t.upsert(cm)
}

func (t *Table) onDelete(obj any) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		log.Printf("discovery: ignoring delete event with no cache key: %v", err)
		return
	}

	t.removeBySource(key)
}

func (t *Table) upsert(cm *corev1.ConfigMap) {
	if _, ok := cm.Labels[AppLabelKey]; !ok {
		return
	}

	app, err := ParseConfigMap(cm)
	if err != nil {
		log.Printf("discovery: skipping invalid manifest from %s/%s: %v", cm.Namespace, cm.Name, err)
		t.removeBySource(cacheKey(cm))
		return
	}

	sourceKey := cacheKey(cm)

	t.mu.Lock()
	defer t.mu.Unlock()

	if existingAppName, ok := t.sourceToApp[sourceKey]; ok && existingAppName != app.Name {
		delete(t.routes, existingAppName)
		delete(t.appToSource, existingAppName)
		delete(t.sourceToApp, sourceKey)
	}

	if existingSource, ok := t.appToSource[app.Name]; ok && existingSource != sourceKey {
		log.Printf(
			"discovery: skipping manifest from %s/%s: app %q already provided by %s",
			cm.Namespace,
			cm.Name,
			app.Name,
			existingSource,
		)
		return
	}

	t.routes[app.Name] = cloneApp(app)
	t.sourceToApp[sourceKey] = app.Name
	t.appToSource[app.Name] = sourceKey
}

func (t *Table) removeBySource(sourceKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	appName, ok := t.sourceToApp[sourceKey]
	if !ok {
		return
	}

	delete(t.sourceToApp, sourceKey)
	delete(t.appToSource, appName)
	delete(t.routes, appName)
}

func cacheKey(cm *corev1.ConfigMap) string {
	return fmt.Sprintf("%s/%s", cm.Namespace, cm.Name)
}

func selectManifestSource(cm *corev1.ConfigMap) (string, string, error) {
	switch {
	case cm.Data == nil:
		return "", "", errors.New("configmap data is empty")
	case cm.Data[manifestYAMLKey] != "":
		return manifestYAMLKey, cm.Data[manifestYAMLKey], nil
	case cm.Data[manifestYMLKey] != "":
		return manifestYMLKey, cm.Data[manifestYMLKey], nil
	case cm.Data[manifestJSONKey] != "":
		return manifestJSONKey, cm.Data[manifestJSONKey], nil
	case len(cm.Data) == 1:
		for key, value := range cm.Data {
			return key, value, nil
		}
	}

	return "", "", fmt.Errorf(
		"expected %q, %q, %q, or a single manifest entry",
		manifestYAMLKey,
		manifestYMLKey,
		manifestJSONKey,
	)
}

func decodeManifest(sourceKey, rawManifest string) (*manifest.App, error) {
	if strings.EqualFold(sourceKey, manifestJSONKey) {
		return decodeManifestJSON([]byte(rawManifest))
	}

	var decoded any
	if err := yaml.Unmarshal([]byte(rawManifest), &decoded); err != nil {
		return nil, err
	}
	invalidOverlay := false
	var invalidOverlayResources []manifest.MCPAppResource
	if fields, ok := decoded.(map[any]any); ok {
		if overlay, present := fields["mcpApps"]; present {
			normalized, err := normalizeYAMLValue(overlay)
			if err != nil {
				invalidOverlayResources = yamlDiagnosticResources(overlay)
				delete(fields, "mcpApps")
				invalidOverlay = true
			} else {
				fields["mcpApps"] = normalized
			}
		}
	}

	normalized, err := normalizeYAMLValue(decoded)
	if err != nil {
		return nil, err
	}

	jsonBytes, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	app, err := decodeManifestJSON(jsonBytes)
	if err != nil {
		return nil, err
	}
	if invalidOverlay {
		app.MCPApps = &manifest.MCPApps{Resources: invalidOverlayResources}
		app.Diagnostics = []string{manifest.MCPAppsDiagnostic}
	}
	return app, nil
}

func yamlDiagnosticResources(overlay any) []manifest.MCPAppResource {
	fields, ok := overlay.(map[any]any)
	if !ok {
		return nil
	}
	items, ok := fields["resources"].([]any)
	if !ok {
		return nil
	}
	var resources []manifest.MCPAppResource
	for _, item := range items {
		if fields, ok := item.(map[any]any); ok {
			if id, ok := fields["id"].(string); ok {
				resources = append(resources, manifest.MCPAppResource{ID: id})
			}
		}
	}
	return resources
}

func decodeManifestJSON(data []byte) (*manifest.App, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	overlay, present := fields["mcpApps"]
	delete(fields, "mcpApps")
	base, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var app manifest.App
	if err := json.Unmarshal(base, &app); err != nil {
		return nil, err
	}
	if present {
		if err := json.Unmarshal(overlay, &app.MCPApps); err != nil {
			app.Diagnostics = []string{manifest.MCPAppsDiagnostic}
		}
	}
	return &app, nil
}

func cloneApp(app *manifest.App) *manifest.App {
	if app == nil {
		return nil
	}

	cloned := &manifest.App{
		Name:                  app.Name,
		Mode:                  app.Mode,
		Namespace:             app.Namespace,
		UpstreamBaseURL:       app.UpstreamBaseURL,
		UpstreamCredentialEnv: app.UpstreamCredentialEnv,
		UpstreamMCPURL:        app.UpstreamMCPURL,
		Tools:                 make([]manifest.Tool, len(app.Tools)),
		MCPEndpointPath:       app.MCPEndpointPath,
		MCPInternalURL:        app.MCPInternalURL,
	}
	if app.Registration != nil {
		identity := *app.Registration
		cloned.Registration = &identity
	}
	if app.Assets != nil {
		cloned.Assets = make(map[string]string, len(app.Assets))
		for key, value := range app.Assets {
			cloned.Assets[key] = value
		}
	}
	if app.Diagnostics != nil {
		cloned.Diagnostics = append([]string{}, app.Diagnostics...)
	}
	if app.UIDiagnostics != nil {
		cloned.UIDiagnostics = append([]manifest.MCPAppDiagnostic{}, app.UIDiagnostics...)
	}
	if app.MCPApps != nil {
		cloned.MCPApps = &manifest.MCPApps{
			SchemaVersion: app.MCPApps.SchemaVersion,
			Resources:     append([]manifest.MCPAppResource{}, app.MCPApps.Resources...),
		}
		for i, resource := range app.MCPApps.Resources {
			cloned.MCPApps.Resources[i].Tools = append([]string(nil), resource.Tools...)
		}
	}

	for i, tool := range app.Tools {
		// Resolved validators are immutable and can be shared; schema maps
		// returned to callers must remain isolated from the routing table.
		cloned.Tools[i] = tool
		cloned.Tools[i].InputSchema = cloneStringAnyMap(tool.InputSchema)
		cloned.Tools[i].ResponseSchema = cloneStringAnyMap(tool.ResponseSchema)
	}

	return cloned
}

func cloneStringAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}

	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneAny(value)
	}

	return out
}

func cloneAny(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneStringAnyMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneAny(item)
		}
		return out
	default:
		return typed
	}
}

func normalizeYAMLValue(value any) (any, error) {
	switch typed := value.(type) {
	case map[any]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			keyString, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("yaml object key has type %T, want string", key)
			}
			normalized, err := normalizeYAMLValue(item)
			if err != nil {
				return nil, err
			}
			out[keyString] = normalized
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			normalized, err := normalizeYAMLValue(item)
			if err != nil {
				return nil, err
			}
			out[key] = normalized
		}
		return out, nil
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			normalized, err := normalizeYAMLValue(item)
			if err != nil {
				return nil, err
			}
			out[i] = normalized
		}
		return out, nil
	default:
		return typed, nil
	}
}
