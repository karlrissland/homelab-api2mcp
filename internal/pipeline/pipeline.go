// Package pipeline defines the ordered request-stage chain for locally
// declared app tools.
//
// RuntimeStages combines metrics, logging, authentication, tier authorization,
// tool resolution, rendering or per-tool MCP relay, and response handling.
// Management tools and whole native MCP endpoints use separate dispatch paths.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
	"github.com/karlrissland/homelab-api2mcp/internal/render"
)

const (
	metricsStageName        = "metrics"
	loggingStageName        = "logging"
	authnStageName          = "authn"
	authzStageName          = "authz"
	toolResolveStageName    = "tool-resolve"
	renderRequestStageName  = "render-request"
	upstreamCallStageName   = "upstream-call"
	renderResponseStageName = "render-response"
	respondStageName        = "respond"
)

var (
	// ErrMissingAPIKey reports that a call did not include an API key.
	ErrMissingAPIKey = errors.New("missing API key")
	// ErrInvalidAPIKey reports that a call used an unknown API key.
	ErrInvalidAPIKey = errors.New("invalid API key")
	// ErrUnauthenticated reports that a later stage ran before authn
	// populated the caller identity.
	ErrUnauthenticated = errors.New("caller not authenticated")
	// ErrToolNotFound reports that the requested tool does not exist on
	// the target app.
	ErrToolNotFound = errors.New("tool not found")
	// ErrTierForbidden reports that the caller's tier does not satisfy the
	// requested tool's required tier.
	ErrTierForbidden = errors.New("caller tier does not satisfy tool tier")
	// ErrPassthroughNotSupported reports that a declared passthrough tool was
	// called through an executor with no relay configured.
	ErrPassthroughNotSupported = errors.New("passthrough tools are not yet supported")
	// ErrNilCallContext reports misuse of the executor API.
	ErrNilCallContext = errors.New("nil call context")
)

// CallContext carries per-request state as it moves through the pipeline.
//
// The shape stays intentionally simple so a future stage can be backed by
// a sandboxed WASM module without redesigning the execution contract.
type CallContext struct {
	APIKey   string
	App      manifest.App
	ToolName string
	Args     map[string]any
	// CallerUsername is the per-tool-call end-user identity supplied by
	// the agent on whose behalf it is acting. It is independent of the
	// authenticated API key, which is minted per agent instance.
	CallerUsername string

	Caller        Caller
	Tool          manifest.Tool
	RenderContext render.Context
	RenderResult  render.Result
	ResultContent string
	MCPResult     *mcp.CallToolResult

	finalizers []func(error)
}

// Caller is the authenticated identity for the current request.
type Caller struct {
	AgentInstance string
	HomelabUserID string
	Tier          manifest.Tier
}

// KeyRecord describes the caller identity bound to one API key.
type KeyRecord struct {
	AgentInstance string
	HomelabUserID string
	Tier          manifest.Tier
}

// Stage is one ordered unit of request handling in the pipeline.
type Stage interface {
	Name() string
	Handle(ctx context.Context, call *CallContext) error
}

// StageFunc adapts a function into a Stage.
type StageFunc func(ctx context.Context, call *CallContext) error

type namedStage struct {
	name string
	fn   StageFunc
}

// NewStage builds a named stage from a function.
func NewStage(name string, fn StageFunc) Stage {
	return namedStage{name: name, fn: fn}
}

func (s namedStage) Name() string {
	return s.name
}

func (s namedStage) Handle(ctx context.Context, call *CallContext) error {
	return s.fn(ctx, call)
}

// PlaceholderStage returns a named no-op stage, used by DefaultStages.
func PlaceholderStage(name string) Stage {
	return NewStage(name, func(context.Context, *CallContext) error {
		return nil
	})
}

// StageError wraps a stage failure with the stage name so callers can
// tell exactly where the pipeline stopped.
type StageError struct {
	Stage string
	Err   error
}

func (e *StageError) Error() string {
	return fmt.Sprintf("stage %q: %v", e.Stage, e.Err)
}

// Unwrap returns the underlying stage error.
func (e *StageError) Unwrap() error {
	return e.Err
}

// Executor runs a call through an ordered list of stages.
type Executor struct {
	stages []Stage
}

// NewExecutor builds an executor from the provided ordered stage list.
func NewExecutor(stages ...Stage) *Executor {
	cloned := make([]Stage, len(stages))
	copy(cloned, stages)
	return &Executor{stages: cloned}
}

// Run executes each stage in order and stops at the first error.
func (e *Executor) Run(ctx context.Context, call *CallContext) error {
	var err error

	if call == nil {
		return ErrNilCallContext
	}
	defer func() {
		call.runFinalizers(err)
	}()

	for _, stage := range e.stages {
		if handleErr := stage.Handle(ctx, call); handleErr != nil {
			err = &StageError{Stage: stage.Name(), Err: handleErr}
			return err
		}
	}
	return err
}

// DefaultStages returns the minimal authentication/authorization stage chain.
//
// Its execution and response stages are placeholders. Production dispatch uses
// RuntimeStages to wire rendering, upstream calls, and response handling.
func DefaultStages(keys map[string]KeyRecord) []Stage {
	return []Stage{
		NewAuthenticationStage(keys),
		NewAuthorizationStage(),
		NewToolResolveStage(),
		PlaceholderStage(renderRequestStageName),
		PlaceholderStage(upstreamCallStageName),
		PlaceholderStage(renderResponseStageName),
		PlaceholderStage(respondStageName),
	}
}

// RuntimeStages returns the real runtime execution chain backed by a
// dynamic key lookup, internal/render, optional passthrough relay, and an
// optional upstream credential resolver (internal/upstreamcreds). A nil
// resolver is valid and simply resolves every credential to "".
func RuntimeStages(lookup KeyLookup, renderer ToolRenderer, relay PassthroughRelay, resolver CredentialResolver, metrics *Metrics, logger *slog.Logger) []Stage {
	return []Stage{
		NewMetricsStage(metrics),
		NewLoggingStage(logger),
		NewAuthenticationStageFromLookup(lookup),
		NewAuthorizationStage(),
		NewToolResolveStage(),
		NewRenderRequestStage(resolver),
		NewUpstreamCallStage(renderer, relay),
		NewRenderResponseStage(),
		NewRespondStage(),
	}
}

func resolveTool(app manifest.App, toolName string) (manifest.Tool, error) {
	tool, ok := app.FindTool(toolName)
	if !ok {
		return manifest.Tool{}, fmt.Errorf("%w: app %q does not expose tool %q", ErrToolNotFound, app.Name, toolName)
	}
	return tool, nil
}

func (c *CallContext) addFinalizer(fn func(error)) {
	if fn == nil {
		return
	}
	c.finalizers = append(c.finalizers, fn)
}

func (c *CallContext) runFinalizers(err error) {
	for _, fn := range c.finalizers {
		fn(err)
	}
}
