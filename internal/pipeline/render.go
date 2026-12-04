package pipeline

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
	"github.com/karlrissland/homelab-api2mcp/internal/render"
)

// ToolRenderer executes rendered tools against their upstream.
type ToolRenderer interface {
	Execute(ctx context.Context, app manifest.App, tool manifest.Tool, data render.Context) (render.Result, error)
}

// PassthroughRelay calls a passthrough tool on an upstream MCP server.
type PassthroughRelay interface {
	Call(ctx context.Context, app manifest.App, tool manifest.Tool, args map[string]any, credential string) (string, error)
}

// PassthroughResultRelay preserves the full upstream MCP result envelope.
type PassthroughResultRelay interface {
	CallResult(context.Context, manifest.App, manifest.Tool, map[string]any, string) (*mcp.CallToolResult, error)
}

// GenerationCredentialResolver binds lookup to an exact persisted generation.
type GenerationCredentialResolver interface {
	CredentialFor(manifest.App, manifest.ToolType, string) string
}

// CredentialResolver resolves the upstream credential value for one tool
// call from the in-memory upstream-credential cache (internal/upstreamcreds).
// A nil resolver, or a tool with no EffectiveCredentialEnv, yields "".
type CredentialResolver interface {
	Credential(toolType manifest.ToolType, appInstance, key string) string
}

// NewRenderRequestStage builds the render-request stage.
func NewRenderRequestStage(resolver CredentialResolver) Stage {
	return NewStage(renderRequestStageName, func(_ context.Context, call *CallContext) error {
		if !call.Caller.Tier.Valid() {
			return ErrUnauthenticated
		}
		if call.Tool.Name == "" {
			return ErrToolNotFound
		}
		var credential string
		key := call.Tool.EffectiveCredentialEnv(call.App)
		if resolver != nil {
			if versioned, ok := resolver.(GenerationCredentialResolver); ok && call.App.Registration != nil {
				credential = versioned.CredentialFor(call.App, call.Tool.Type, key)
			} else if key != "" && call.App.Registration == nil {
				credential = resolver.Credential(call.Tool.Type, call.App.Name, key)
			}
		}
		if call.App.Registration != nil && key != "" && credential == "" {
			return fmt.Errorf("configured upstream credential unavailable")
		}
		call.RenderContext = render.Context{
			Args: call.Args,
			Caller: &render.Caller{
				AgentInstance: call.Caller.AgentInstance,
				Username:      call.CallerUsername,
				Tier:          call.Caller.Tier,
				AppInstance:   call.App.Name,
			},
			Credential: credential,
		}
		return nil
	})
}

// NewUpstreamCallStage builds the upstream-call stage.
func NewUpstreamCallStage(renderer ToolRenderer, relay PassthroughRelay) Stage {
	return NewStage(upstreamCallStageName, func(ctx context.Context, call *CallContext) error {
		switch call.Tool.Type {
		case manifest.ToolTypeRendered:
			if renderer == nil {
				return fmt.Errorf("upstream call stage: renderer is required")
			}
			result, err := renderer.Execute(ctx, call.App, call.Tool, call.RenderContext)
			if err != nil {
				return err
			}
			call.RenderResult = result
			return nil
		case manifest.ToolTypePassthrough:
			if relay == nil {
				return fmt.Errorf("%w: tool %q on app %q", ErrPassthroughNotSupported, call.Tool.Name, call.App.Name)
			}
			if call.App.Registration != nil {
				full, ok := relay.(PassthroughResultRelay)
				if !ok {
					return fmt.Errorf("full MCP result relay unavailable")
				}
				result, err := full.CallResult(ctx, call.App, call.Tool, call.Args, call.RenderContext.Credential)
				if err != nil {
					return err
				}
				if result == nil {
					return fmt.Errorf("upstream returned no MCP result")
				}
				call.MCPResult = result
				call.RenderResult.IsError = result.IsError
				return nil
			}
			content, err := relay.Call(ctx, call.App, call.Tool, call.Args, call.RenderContext.Credential)
			if err != nil {
				return err
			}
			call.ResultContent = content
			return nil
		default:
			return fmt.Errorf("tool %q: unsupported type %q", call.Tool.Name, call.Tool.Type)
		}
	})
}

// NewRenderResponseStage builds the render-response stage.
func NewRenderResponseStage() Stage {
	return NewStage(renderResponseStageName, func(_ context.Context, call *CallContext) error {
		if call.ResultContent == "" {
			call.ResultContent = call.RenderResult.Content
		}
		return nil
	})
}

// NewRespondStage builds the respond stage.
func NewRespondStage() Stage {
	return NewStage(respondStageName, func(_ context.Context, call *CallContext) error {
		if call.ResultContent == "" && call.RenderResult.Content != "" {
			call.ResultContent = call.RenderResult.Content
		}
		return nil
	})
}
