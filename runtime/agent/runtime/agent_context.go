// Package runtime gives each planning activity its run context, model clients,
// prompts, and permitted tool definitions. Supplied tool specifications are copied
// when the context is built; advertising reads them without changing saved data.
package runtime

import (
	"context"
	"fmt"
	"maps"
	"slices"

	agent "goa.design/goa-ai/runtime/agent"
	"goa.design/goa-ai/runtime/agent/api"
	"goa.design/goa-ai/runtime/agent/memory"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/prompt"
	"goa.design/goa-ai/runtime/agent/reminder"
	"goa.design/goa-ai/runtime/agent/run"
	"goa.design/goa-ai/runtime/agent/telemetry"
	"goa.design/goa-ai/runtime/agent/tools"
)

// agentContextOptions configures construction of a planner.PlannerContext.
type agentContextOptions struct {
	runContext          run.Context
	runtime             *Runtime
	agentID             agent.Ident
	runID               string
	memory              memory.Reader
	sessionID           string
	labels              map[string]string
	policy              compiledToolPolicy
	turnID              string
	events              planner.PlannerEvents
	invocations         modelInvocationSink
	cache               CachePolicy
	thinking            *model.ThinkingOptions
	history             HistoryPolicy
	continuationActions []continuationAction
	unavailableTools    []tools.Ident
	advertisedSpecs     []tools.ToolSpec
	historyMessages     []*model.Message
	historyContext      *api.HistoryContext
	catalog             *RegistryCatalog
}

// simplePlannerContext is a minimal implementation of planner.PlannerContext.
type simplePlannerContext struct {
	runContext          run.Context
	rt                  *Runtime
	agent               agent.Ident
	runID               string
	turnID              string
	mem                 memory.Reader
	sessionID           string
	labels              map[string]string
	policy              compiledToolPolicy
	ev                  planner.PlannerEvents
	invocations         modelInvocationSink
	cache               CachePolicy
	thinking            *model.ThinkingOptions
	history             HistoryPolicy
	continuationActions []continuationAction
	unavailableTools    []tools.Ident
	advertisedSpecs     []tools.ToolSpec
	historyMessages     []*model.Message
	historyContext      *api.HistoryContext
	catalog             *RegistryCatalog
}

func newAgentContext(opts agentContextOptions) planner.PlannerContext {
	var advertisedSpecs []tools.ToolSpec
	if opts.advertisedSpecs != nil {
		advertisedSpecs = cloneToolSpecs(opts.advertisedSpecs)
	}
	return &simplePlannerContext{
		runContext:          opts.runContext,
		rt:                  opts.runtime,
		agent:               opts.agentID,
		runID:               opts.runID,
		turnID:              opts.turnID,
		mem:                 opts.memory,
		sessionID:           opts.sessionID,
		labels:              cloneLabels(opts.labels),
		policy:              opts.policy,
		ev:                  opts.events,
		invocations:         opts.invocations,
		cache:               opts.cache,
		thinking:            opts.thinking,
		history:             opts.history,
		continuationActions: opts.continuationActions,
		unavailableTools:    opts.unavailableTools,
		advertisedSpecs:     advertisedSpecs,
		historyMessages:     opts.historyMessages,
		historyContext:      opts.historyContext,
		catalog:             opts.catalog,
	}
}

// conversationID returns the GenAI conversation identifier for a run. Sessioned
// runs use the stable session ID; one-shot runs use their run ID because the run
// is the complete user/model exchange.
func conversationID(sessionID, runID string) string {
	if sessionID != "" {
		return sessionID
	}
	return runID
}

func (c *simplePlannerContext) ID() agent.Ident            { return c.agent }
func (c *simplePlannerContext) RunID() string              { return c.runID }
func (c *simplePlannerContext) Memory() memory.Reader      { return c.mem }
func (c *simplePlannerContext) Logger() telemetry.Logger   { return c.rt.logger }
func (c *simplePlannerContext) Metrics() telemetry.Metrics { return c.rt.metrics }
func (c *simplePlannerContext) Tracer() telemetry.Tracer   { return c.rt.tracer }
func (c *simplePlannerContext) State() planner.AgentState  { return noopAgentState{} }
func (c *simplePlannerContext) AdvertisedToolDefinitions() []*model.ToolDefinition {
	specs := c.advertisedSpecs
	if specs == nil {
		specs = c.rt.ToolSpecsForAgent(c.agent)
	}
	// Keep filtered entries separate so repeated and concurrent calls read the
	// complete saved specifications without overwriting any entries.
	visible := make([]tools.ToolSpec, 0, len(specs))
	for _, spec := range specs {
		if !plannerToolVisible(spec, c.policy, c.unavailableTools, c.rt.toolConfirmation) {
			continue
		}
		visible = append(visible, spec)
	}
	var definitions []*model.ToolDefinition
	if c.catalog != nil {
		definitions = advertisedDefinitions(visible, c.policy, c.catalog.definitions)
	} else {
		definitions = c.rt.advertisedToolDefinitions(visible, c.policy)
	}
	registration, ok := c.rt.agentByID(c.agent)
	if !ok {
		panic(fmt.Sprintf("runtime: planner context has no registered agent %q", c.agent))
	}
	for _, definition := range definitions {
		if c.catalog != nil {
			if _, static := registration.Definition.specByName[tools.Ident(definition.Name)]; !static {
				continue
			}
		}
		_, definition.Deferred = registration.Definition.deferredTools[tools.Ident(definition.Name)]
	}
	for _, action := range c.continuationActions {
		if slices.Contains(c.unavailableTools, action.modelName) ||
			!c.policy.allowsTool(action.spec.Name, toolPolicyFactsFromSpec(action.spec)) {
			continue
		}
		selected := action.definition
		definition := *selected
		definition.Search.Terms = maps.Clone(selected.Search.Terms)
		definition.Name = action.modelName.String()
		definition.Description = action.description
		definition.NoArguments = true
		definition.Deferred = false
		definitions = append(definitions, &definition)
	}
	return definitions
}
func (c *simplePlannerContext) ModelClient(id string) (model.Client, bool) {
	return c.configuredModelClient(id, false)
}

func (c *simplePlannerContext) PlannerModelClient(id string) (planner.PlannerModelClient, bool) {
	cli, ok := c.configuredModelClient(id, true)
	if !ok {
		return nil, false
	}
	return newPlannerModelClient(cli, c.invocations), true
}

// configuredModelClient returns the runtime-managed raw model client for the
// current planner turn, with transport/policy wrappers applied but without
// PlannerEvents decoration. Only the designated planner client receives the
// agent's thinking policy: it carries the agent's own reasoning turn, while a
// client from ModelClient serves whatever auxiliary call the planner makes.
func (c *simplePlannerContext) configuredModelClient(id string, designated bool) (model.Client, bool) {
	c.rt.mu.RLock()
	m, ok := c.rt.models[id]
	c.rt.mu.RUnlock()
	if !ok || m == nil {
		return nil, false
	}
	// Thinking and cache defaults and history selection must use the same
	// complete request that the destination provider receives. Client retrieval
	// does no counting or summarization; preparation runs only on Complete or
	// Stream.
	m = c.rt.imageSourceClient(m, c.runContext)
	m = c.rt.historyStatusClient(m, c.runID, c.sessionID)
	m = c.historySummaryClient(m, id)
	var thinking *model.ThinkingOptions
	if designated {
		thinking = c.thinking
	}
	cli := newRequestConfiguredClient(m, thinking, c.cache, c.history, c.agent, c.historyMessages, c.historyContext, c.continuationActions)
	// Check and save each provider response before tracing or planner code can
	// read it. This also keeps concurrent model calls separate.
	if designated {
		cli = newDesignatedModelInvocationClient(cli, c.invocations)
	} else {
		cli = newModelInvocationClient(cli, c.invocations)
	}
	// Trace only responses that passed the model response contract. Streaming
	// traces still cover the complete accepted stream lifetime.
	cli = newTracedClient(cli, c.rt.tracer, c.rt.logger, id, telemetry.GenAIContext{
		ConversationID: conversationID(c.sessionID, c.runID),
		AgentID:        string(c.agent),
		AgentName:      string(c.agent),
	}, c.rt.captureGenAIMessages)
	return cli, true
}

// historySummaryClient attaches a request-scoped decorator to the model call
// context so HistoryPolicy summary calls run through the current planner
// turn's invocation journal and telemetry tracer.
func (c *simplePlannerContext) historySummaryClient(client model.Client, id string) model.Client {
	if c.history == nil {
		return client
	}
	genAI := telemetry.GenAIContext{
		ConversationID: conversationID(c.sessionID, c.runID),
		AgentID:        string(c.agent),
		AgentName:      string(c.agent),
	}
	decorate := historySummaryClientDecorator(func(summaryClient model.Client) model.Client {
		summaryClient = newSummaryModelInvocationClient(summaryClient, c.invocations)
		return newTracedClient(summaryClient, c.rt.tracer, c.rt.logger, id, genAI, c.rt.captureGenAIMessages)
	})
	wrapped, err := model.WithRequestPreparation(client, func(ctx context.Context, request *model.Request) (context.Context, *model.Request, error) {
		return context.WithValue(ctx, historySummaryClientDecoratorKey{}, decorate), request, nil
	})
	if err != nil {
		// WithRequestPreparation only rejects an unvalidated model.Client or a nil
		// callback; registered runtime models are validated on registration.
		panic(err)
	}
	return wrapped
}

// RenderPrompt resolves and renders a prompt for the current run scope.
func (c *simplePlannerContext) RenderPrompt(ctx context.Context, id prompt.Ident, data any) (*prompt.PromptContent, error) {
	scope := prompt.Scope{
		SessionID: c.sessionID,
		Labels:    cloneLabels(c.labels),
	}
	events := c.ev.(*runtimePlannerEvents)
	renderContext := prompt.WithRenderRecorder(ctx, events.prompts)
	return c.rt.PromptRegistry.Render(renderContext, id, scope, data)
}

func (c *simplePlannerContext) AddReminder(r reminder.Reminder) {
	if c.rt == nil {
		return
	}
	c.rt.addReminder(c.runID, r)
}

func (c *simplePlannerContext) RemoveReminder(id string) {
	if c.rt == nil || id == "" {
		return
	}
	c.rt.removeReminder(c.runID, id)
}

// noopAgentState implements planner.AgentState with no persistence.
type noopAgentState struct{}

func (noopAgentState) Get(string) (any, bool) { return nil, false }
func (noopAgentState) Set(string, any)        {}
func (noopAgentState) Keys() []string         { return nil }
