# Installed registration and MCP Apps contracts v1

These are gateway source contracts for #9 and #8. Source support is not a
released image, live rollout or joint Hub/producer acceptance. Use one active
gateway. Existing unversioned platform/agent registrations retain their legacy
behavior; do not use that compatibility path to manage an installed-v1 object.

## Protected preflight

Call `registration_capabilities({})` on `/mcp` using a real stored admin key.
The debugging authentication bypass does not authorize installed management.
The result is:

```json
{
  "apiVersion": 1,
  "contracts": {"registration": 1, "mcpApps": 1},
  "limits": {
    "registrationDataBytes": 786432,
    "htmlBytes": 131072,
    "resourceResponseBytes": 262144
  }
}
```

Check this before lifecycle/credential/registration writes. Missing capability,
authorization failure, incompatible values or transport uncertainty blocks the
producer. Never mutate to probe support. The returned contracts describe source
behavior, not image provenance or upstream application readiness.

## Whole desired registration

`register_app` accepts:

```json
{
  "apiVersion": 1,
  "namespace": "example",
  "configMapName": "example-mcp2rest",
  "expected": {"state": "absent"},
  "owner": {
    "app": "example",
    "instance": "",
    "namespaceUID": "<namespace-uid>",
    "release": "example",
    "installationUID": "<installation-uid>",
    "registrationID": "main"
  },
  "manifest": {
    "name": "example",
    "mode": "native",
    "upstreamMCPURL": "http://example.example.svc.cluster.local/mcp",
    "upstreamCredentialEnv": "token",
    "mcpApps": {
      "schemaVersion": 1,
      "resources": [{
        "id": "entities",
        "uri": "ui://example/entities",
        "mimeType": "text/html;profile=mcp-app",
        "assetKey": "mcp-app-entities.html",
        "tools": ["read_entities"]
      }]
    }
  },
  "assets": {
    "mcp-app-entities.html": "<!DOCTYPE html><html>...</html>"
  }
}
```

For updates, replace `expected` with exactly
`{"uid":"<configmap-uid>","resourceVersion":"<resource-version>","generation":"<opaque-token>"}`.
Ownership is immutable. Namespace UID is checked against the actual namespace.
Other installation coordinates are authenticated producer assertions, not a
gateway claim of independently verified Helm ownership. Global registration
names cannot be shared by different source ConfigMaps, including within one
namespace. No `authorizedAgents` are accepted in installed-v1 calls; no key is
ensured or issued.

`mode:"native"` requires an upstream MCP URL and no local tools.
`mode:"mapped"` requires nonempty validated tools and cannot fall back to native.
Mapped public tool names, upstream call names and schemas remain distinct and
exact. The proxy does not infer a different connector, prefix or backend.

The one ConfigMap contains `manifest.yaml` and the declared
`mcp-app-<id>.html` data entries. Its discovery label is
`mcp2rest.homelab.dev/app`. Installed metadata includes
`app.kubernetes.io/managed-by: hlctl`, annotation
`mcp2rest.homelab.dev/registration-api-version: "1"` and
`hlctl.homelab.dev/{app,instance,namespace-uid,release,installation-uid,registration-id}`.

Registration returns `{apiVersion,appName,namespace,configMapName,owner,uid,
resourceVersion,generation}`. This acknowledges storage, not
activation. `generation` is provider-opaque and bound to the returned UID and
resourceVersion; consumers must return it unchanged, never calculate it from
manifest content. Recreating identical content is a different generation.

Refreshes submit the complete desired assets/mappings. Omitting `mcpApps` and
sending `assets:{}` removes the overlay; old manually appended data is not
preserved. Explicitly submitted invalid UI, undeclared assets, unknown fields,
invalid base manifests, ownership conflicts and over-budget registrations
reject before storage writes. There are no earlier installed-v1 wire aliases.
Discovery of an out-of-band corrupted optional overlay can omit it visibly
with `mcp_apps_invalid` while retaining ordinary tools; that recovery behavior
does not make an invalid registration request successful.

Assets are UTF-8 prebuilt HTML5, bounded to 128 KiB decoded per resource. The
786432-byte aggregate budget counts all ConfigMap data keys and values,
including the serialized manifest and every asset. Escaped resource responses
must also fit the 262144-byte bound. The gateway does not build, template,
rewrite, sanitize or execute the HTML. Self-contained artifact quality and
safe bridge behavior belong to the author and host respectively.

Apps request IDs must be strings of at most 256 decoded UTF-8 bytes or
interoperable safe integers. Validation reserves worst-case JSON escaping,
the response envelope and SSE framing, not just raw HTML or ID length.
Mapped Apps endpoints bound POST bodies to 1 MiB. Unsupported IDs or oversized
mapped requests fail before dispatch; legacy endpoints without an overlay
retain their existing handling.

## Admission, credentials and status

After storage, call `reload_cache` and then:

```json
{
  "apiVersion": 1,
  "namespace": "example",
  "appName": "example",
  "owner": {
    "app": "example",
    "instance": "",
    "namespaceUID": "<namespace-uid>",
    "release": "example",
    "installationUID": "<installation-uid>",
    "registrationID": "main"
  },
  "expected": {
    "uid": "<returned-uid>",
    "resourceVersion": "<returned-resource-version>",
    "generation": "<returned-generation>"
  }
}
```

`registration_status` is read-only. It returns `apiVersion`, the requested
`owner` and `expected`, `state`, `credentialCacheReady`, `withdrawn`, `inFlight`,
and, only for the same owner, observed `uid`, `resourceVersion`, `generation`.
It can additionally return `reasonCode` and `uiDiagnostics:[{resourceId,code}]`.
An empty diagnostic resourceId denotes an invalid overlay as a whole.
Create preflight/lost-ack inspection can use `expected:{state:"absent"}` with
the full owner; withdrawal cannot.

- `absent`: authoritative storage observation, not an absent informer entry.
- `pending`: the requested generation exists but is not admitted/ready.
- `active`: that owner/generation is the runtime route and the configured
  credentials have been loaded for it.
- `unavailable`: this exact generation cannot currently be used.
- `foreign` / `ownership_conflict`: different owner/installation or source.
- `recreated` / `generation_conflict`: same owner but a different UID.
- `changed` / `generation_conflict`: same UID but a different revision/token,
  or a same-owner present object when absence was expected.

Replacement observations are successful reads, not mutation acknowledgements;
foreign owner/payload/identity is never disclosed. Absence is authoritative
storage/global-route absence, not proof that local streams have drained:
`withdrawn:false,inFlight:1` can coexist with `state:"absent"`. Status never
cancels work or repairs state. It does not independently establish upstream
health or useful tool results.

Installed credentials are cached with the exact registration generation.
Configured missing credentials reject calls, including mapped tools; they
cannot silently reach upstream anonymously. Failed reload withdraws installed
credential readiness, even if a legacy cache snapshot is retained internally.
No call may borrow another registration's credential. Secret edits are not
watched: the producer must withdraw old routes before incompatible secret
replacement and explicitly reload. Unreported out-of-band edits are not
instantly detected.

Mapped passthrough returns the complete upstream MCP result, including
`content`, `structuredContent`, `_meta` and `isError`. Application refusal is
not converted to successful text. Mapped tool tiers apply both to discovery
and guessed direct invocation. Native still has only its existing valid-key
gateway boundary and upstream-owned permissions.

## Native Apps overlay

Without local UI mappings, native forwarding stays opaque. With mappings, the
gateway decorates exact matching `tools/list` entries with
`_meta.ui.resourceUri` and ensures initialize advertises `resources: {}`.
The host's UI-extension advertisement passes through; the gateway does not
add a server UI-extension advertisement. Tool calls remain upstream-owned.
JSON and SSE responses are correlated to the original request ID; unrelated
events and upstream session headers are preserved.

Existing UI associations are never overwritten. Invalid, duplicate or missing
optional local targets omit that association with safe resourceId/code
diagnostics in `result._meta["io.github.karlrissland/mcp2rest/mcpApps"]`;
ordinary/upstream-owned tools
remain available. Native discovery validates paginated targets with bounded
upstream reads using the same session and server-owned credentials; it does not
execute tools or change the advertised upstream page/cursor.

Each configured `ui://<registration>/<resource-id>` URI is reserved for the
gateway-owned static asset. A matching `resources/read` returns the cached HTML
directly as a JSON MCP resource response after gateway authentication,
registration admission and configured credential-readiness checks. No upstream
request, missing-resource error classification or Liquid render is needed for
that read. Duplicate local URIs/tool mappings and URIs outside the registration's
namespace reject at registration; producers must not assign these reserved URIs
to upstream-owned resources. There is no upstream resource-ownership probe.
Other resource reads, tool execution, upstream failures and session operations
remain upstream-owned and are forwarded unchanged.
`resources/list` stays upstream-owned and is not required for local reads.

Native POST bodies above 1 MiB and batch requests remain opaque and receive no
augmentation. Unsupported IDs on inspected overlay requests fail explicitly;
arbitrary calls remain opaque. Relevant JSON responses and
pre-correlation SSE events have a 1 MiB inspection bound; oversized or
unsupported-encoding responses fail forwarding rather than being silently
truncated. Local JSON resource responses include the envelope and actual ID
in the 262144-byte response budget.

## Withdrawal

`deregister_app` takes `apiVersion:1`, namespace, appName, optional configMapName,
the exact owner, and `expected:{uid,resourceVersion,generation}`.
Optional `drainTimeoutSeconds` is an integer from 1 through 30, default 30.

The gateway fences admissions independently of informer lag, cancels and waits
for locally admitted requests/streams, invalidates the generation's credential
cache, deletes the exact ConfigMap with Kubernetes preconditions and confirms
its absence. Success is `{apiVersion,appName,namespace,configMapName,owner,
expected,removed,withdrawn:true,inFlight:0}`. Already-absent storage can return
`removed:false` only after global replacement checks and local drain
confirmation. A final replacement observation under gateway mutation exclusion
prevents acknowledging a detected replacement as absence.

The local drain timeout is at most **30 seconds**, also bounded by caller cancellation.
Timeout returns `drain_timeout` and leaves the runtime fence
closed. It does not acknowledge teardown. The producer must retain its journal
and resolve the outcome rather than deleting backing resources. Clients use
a 45-second withdrawal HTTP timeout within their existing 60-second cleanup
context; other management calls keep 30-second timeouts. Earlier transport or
context loss is uncertain and can follow a committed mutation.

`inFlight:0` describes local gateway work only. Cancellation cannot undo an
already accepted/completed upstream operation. This is not a multi-replica
fence or an atomic transaction across several registrations. A successful
delete survives restart through authoritative absence; an unsuccessful
withdrawal must not be interpreted as a durable deletion.

## Failure handling and RBAC

Handled installed-management failures return `isError:true`, a nil handler
error, and structuredContent containing **only**
`{apiVersion:1,error:{code,message:"registration: <code>"}}`. Text content
contains the same fixed code-derived message. Output schemas admit this failure
or the normal success, without empty success-shaped payload fields.
Codes are `invalid_arguments`, `unsupported_version`, `unauthorized`,
`unsupported_topology`, `ownership_conflict`, `generation_conflict`,
`credential_unavailable`, `asset_invalid`, `asset_collision`, `limit_exceeded`,
`persistence_failed`, `runtime_unavailable`, and `drain_timeout`.
Input-schema/transport failures may occur before the handler and are also
hard failures. A timeout may have committed; reread exact ownership and
generation, never issue keys or overwrite a replacement as recovery.

In addition to existing permissions, installed management requires the
`manifests/rbac/registration-clusterrole.yaml` permissions: ConfigMap
get/list/create/update/delete and namespace get. Provisioners own binding;
this source change does not apply RBAC or deploy anything.

## MCP Apps overlay

The overlay references exact same-registration public tools. Shared mapped
resources require identical tool tiers and every read checks that tier.
Unauthenticated or lower-tier callers cannot enumerate/read privileged local
resources. A UI reference is not permission or proof that a tool is read-only.
Catalog's approved Assist read backend remains separate from community admin.

Apps-aware hosts discover nested `_meta.ui.resourceUri` and fetch the exact
same-endpoint resource using `resources/read`; local resources return one
`text/html;profile=mcp-app` content entry. The HTML is not appended to tool
results. The host owns rendering and iframe communication. Required ordinary
table/text fallback remains.

An unconfigured native registration remains transparent. Configured native
overlays preserve unrelated metadata, capabilities, result envelopes, sessions
and JSON/SSE behavior. Existing upstream UI associations are retained. Configured
local resource URIs are explicitly gateway-owned and served directly, not
fallbacks inferred from upstream errors. Configuration collisions reject before
publication; the reserved local URIs must not also identify upstream resources.
Reads outside those exact configured URIs remain opaque, including upstream
authorization/transport/other errors.

This contract does not authorize credential changes, live rollout, helper
actuation or a new Hub display kind. Joint acceptance still needs selected
compatible CLI/gateway/Hub artifacts, normal catalog provisioning and a real
authenticated read rendered in the isolated Hub frame.
