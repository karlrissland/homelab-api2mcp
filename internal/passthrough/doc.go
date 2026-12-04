// Package passthrough supports two upstream MCP paths. Relay calls individually
// declared tools using the official Streamable HTTP client, retaining full
// results or flattening them for legacy callers. Proxy forwards a native MCP
// HTTP endpoint, replacing client authorization with server-owned credentials.
// An opt-in MCP Apps overlay augments discovery and serves local HTML only after
// the upstream rejects a resource lookup; other native protocol bodies stay opaque.
// Gateway authentication, and tier checks for declared tools, belong to callers.
package passthrough
