// Package openai provides raw and validated OpenAI Responses API adapters. Raw
// providers are available for provider-side middleware; ordinary constructors
// return the opaque model.Client validation boundary.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	openaisdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"

	"goa.design/goa-ai/features/model/internal/outputvalidation"
	"goa.design/goa-ai/runtime/agent/model"
)

type (
	// ResponsesClient captures the subset of the official OpenAI client used by
	// the adapter. It is satisfied by `*responses.ResponseService`.
	ResponsesClient interface {
		New(ctx context.Context, body responses.ResponseNewParams, opts ...option.RequestOption) (res *responses.Response, err error)
		NewStreaming(ctx context.Context, body responses.ResponseNewParams, opts ...option.RequestOption) (stream *ssestream.Stream[responses.ResponseStreamEventUnion])
	}

	// Options configures optional OpenAI adapter behavior.
	Options struct {
		// Client is the OpenAI Go SDK v3 Responses API client used by New and
		// NewProvider. NewBedrock and NewBedrockProvider construct their own
		// SDK client and require this field to be absent.
		Client ResponsesClient

		// DefaultModel is the default model identifier used when Request.Model is
		// empty and no explicit model class override is selected.
		DefaultModel string

		// HighModel is the model identifier used when Request.ModelClass is
		// ModelClassHighReasoning and Request.Model is empty.
		HighModel string

		// SmallModel is the model identifier used when Request.ModelClass is
		// ModelClassSmall and Request.Model is empty.
		SmallModel string

		// MaxCompletionTokens is the default completion cap used when
		// Request.MaxTokens is zero.
		MaxCompletionTokens int

		// Temperature is the default sampling temperature used when
		// Request.Temperature is zero and reasoning is not requested.
		Temperature float32

		transport transport
	}

	// provider translates canonical model requests to the OpenAI Responses API.
	provider struct {
		transport  transport
		exactTools bool

		defaultModel string
		highModel    string
		smallModel   string

		maxCompletionTokens int
		temperature         float32
		// bedrock selects Bedrock's request and capability restrictions.
		// The constructor separately selects the fixed tool-schema encoder.
		bedrock bool
	}

	// preparedRequest carries the provider-ready request plus the reversible
	// tool projection state needed to translate tool calls back to canonical
	// goa-ai names and payloads.
	preparedRequest struct {
		request            responses.ResponseNewParams
		codec              *toolCodec
		resolvedModelID    string
		resolvedModelClass model.ModelClass
		structuredOutput   *model.StructuredOutput
		outputProjection   *strictSchemaProjection
		search             *toolSearch
	}

	// responseStream is the minimal streaming surface needed by the adapter.
	responseStream interface {
		Next() bool
		Current() responses.ResponseStreamEventUnion
		Err() error
		Close() error
	}

	// transport abstracts the provider-facing unary and streaming calls so the
	// adapter can test translation logic without constructing SDK clients.
	transport interface {
		Complete(ctx context.Context, request responses.ResponseNewParams) (*responses.Response, error)
		Stream(ctx context.Context, request responses.ResponseNewParams) responseStream
	}

	// sdkTransport is the production transport backed by the official OpenAI
	// Responses API client.
	sdkTransport struct {
		client ResponsesClient
	}
)

const (
	openAIProviderName = "openai"
	openAIServerError  = "server_error"
)

// New builds a validated OpenAI-backed model client.
func New(opts Options) (model.Client, error) {
	raw, err := NewProvider(opts)
	if err != nil {
		return nil, err
	}
	return model.NewClient(raw)
}

// NewProvider builds the raw OpenAI provider used beneath model.NewClient.
// Callers should use this constructor only to install provider-side middleware
// before final canonical output validation.
func NewProvider(opts Options) (model.Provider, error) {
	return newProvider(opts, false)
}

// NewFromAPIKey constructs a validated client using the default OpenAI HTTP
// client.
func NewFromAPIKey(apiKey, defaultModel string) (model.Client, error) {
	raw, err := NewProviderFromAPIKey(apiKey, defaultModel)
	if err != nil {
		return nil, err
	}
	return model.NewClient(raw)
}

// NewProviderFromAPIKey constructs a raw provider using the default OpenAI HTTP
// client.
func NewProviderFromAPIKey(apiKey, defaultModel string) (model.Provider, error) {
	if apiKey == "" {
		return nil, errors.New("openai: api key is required")
	}
	client := openaisdk.NewClient(option.WithAPIKey(apiKey))
	service := client.Responses
	return NewProvider(Options{
		Client:       &service,
		DefaultModel: defaultModel,
	})
}

// Complete renders a unary response using the configured OpenAI client.
func (c *provider) Complete(ctx context.Context, req *model.Request) (*model.Response, error) {
	contract, err := model.NewRequestContract(req)
	if err != nil {
		return nil, err
	}
	prepared, err := c.prepareRequest(req)
	if err != nil {
		return nil, err
	}
	for {
		resp, err := c.transport.Complete(ctx, prepared.request)
		if err != nil {
			err = wrapOpenAIError("responses.create", err)
			if prepared.search != nil && prepared.search.usageObserved {
				err = model.RetainIncompleteUsage(err, prepared.search.usage)
			}
			return nil, err
		}
		var usage model.TokenUsage
		var rejectedUsage *model.TokenUsage
		reported := openAIResponseUsageReported(resp)
		observed := openAIResponseUsageObserved(resp)
		usageComplete := reported
		if prepared.search != nil && prepared.search.usageObserved {
			copied := prepared.search.usage
			rejectedUsage = &copied
			usageComplete = false
		}
		if resp != nil {
			var usageErr error
			usage, usageErr = translateUsage(
				resp.Usage,
				chooseModelID(resp.Model, prepared.resolvedModelID),
				prepared.resolvedModelClass,
			)
			if usageErr != nil {
				if resp.Status == responses.ResponseStatusFailed || resp.Error.Message != "" {
					failure := providerErrorFromResponseFailure(
						"responses.create",
						string(resp.Error.Code),
						resp.Error.Message,
						errors.New(resp.Error.Message),
					)
					if rejectedUsage != nil {
						failure = model.RetainIncompleteUsage(failure, *rejectedUsage)
					}
					return nil, errors.Join(failure, usageErr)
				}
				rejected := contract.RejectProviderOutput(outputvalidation.RequiredKind(usageErr), rejectedUsage, usageErr)
				if rejected.Usage() != nil {
					return nil, model.RetainIncompleteUsage(rejected, *rejected.Usage())
				}
				return nil, rejected
			}
			if observed && prepared.search == nil {
				copied := usage
				rejectedUsage = &copied
			}
		}
		if prepared.search != nil {
			var prior *model.TokenUsage
			if prepared.search.usageObserved {
				copied := prepared.search.usage
				prior = &copied
			}
			if err := prepared.search.account(usage, reported, observed); err != nil {
				rejected := contract.RejectProviderOutput(outputvalidation.RequiredKind(err), prior, err)
				if rejected.Usage() != nil {
					return nil, model.RetainIncompleteUsage(rejected, *rejected.Usage())
				}
				return nil, rejected
			}
			usage = prepared.search.usage
			usageComplete = prepared.search.usageReported
			if prepared.search.usageObserved {
				copied := usage
				rejectedUsage = &copied
			}
		}
		rejectWithUsage := func(cause error) error {
			rejected := contract.RejectProviderOutput(outputvalidation.RequiredKind(cause), rejectedUsage, cause)
			if !usageComplete && rejected.Usage() != nil {
				return model.RetainIncompleteUsage(rejected, *rejected.Usage())
			}
			return rejected
		}
		response, err := translateResponse(
			resp, prepared.codec, prepared.resolvedModelID, prepared.resolvedModelClass,
			prepared.structuredOutput, prepared.outputProjection, prepared.search,
		)
		if err != nil {
			if _, providerFailure := model.AsProviderError(err); providerFailure {
				if rejectedUsage != nil {
					if !usageComplete {
						return nil, model.RetainIncompleteUsage(err, *rejectedUsage)
					}
					return nil, model.RetainUsage(err, *rejectedUsage)
				}
				return nil, err
			}
			return nil, rejectWithUsage(err)
		}
		if prepared.search == nil {
			return response, nil
		}
		if !prepared.search.finishRound(response) {
			if err := prepared.search.complete(response); err != nil {
				return nil, rejectWithUsage(err)
			}
			return response, nil
		}
		if err := prepared.search.continueRequest(&prepared.request, resp); err != nil {
			return nil, rejectWithUsage(err)
		}
	}
}

// Stream renders a raw streaming response using the configured OpenAI client.
func (c *provider) Stream(ctx context.Context, req *model.Request) (model.Streamer, error) {
	contract, err := model.NewRequestContract(req)
	if err != nil {
		return nil, err
	}
	if c.bedrock && req.StructuredOutput != nil {
		return nil, fmt.Errorf("openai: Bedrock Responses streaming: %w", model.ErrStructuredOutputUnsupported)
	}
	prepared, err := c.prepareRequest(req)
	if err != nil {
		return nil, err
	}
	stream := c.transport.Stream(ctx, prepared.request)
	if stream == nil {
		return nil, errors.New("openai: stream is nil")
	}
	streamer := newOpenAIStreamer(
		ctx,
		stream,
		c.transport,
		prepared,
		contract,
	)
	return streamer, nil
}

// newProvider shares Responses translation while each public constructor
// chooses its documented provider contract, never a request-time fallback.
func newProvider(opts Options, bedrock bool) (*provider, error) {
	if opts.DefaultModel == "" {
		return nil, errors.New("openai: default model identifier is required")
	}
	if opts.MaxCompletionTokens < 0 {
		return nil, errors.New("openai: default max completion tokens cannot be negative")
	}
	if err := validateOpenAITemperature(opts.Temperature); err != nil {
		return nil, fmt.Errorf("openai: default %w", err)
	}
	tr := opts.transport
	if tr == nil {
		if opts.Client == nil {
			return nil, errors.New("openai: client is required")
		}
		tr = sdkTransport{client: opts.Client}
	}
	return &provider{
		transport:           tr,
		exactTools:          bedrock,
		defaultModel:        opts.DefaultModel,
		highModel:           opts.HighModel,
		smallModel:          opts.SmallModel,
		maxCompletionTokens: opts.MaxCompletionTokens,
		temperature:         opts.Temperature,
		bedrock:             bedrock,
	}, nil
}

func (c *provider) prepareRequest(req *model.Request) (*preparedRequest, error) {
	if req == nil {
		return nil, errors.New("openai: request is required")
	}
	if err := validateRequestBoundary(req); err != nil {
		return nil, err
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("openai: messages are required")
	}
	modelID, modelClass, err := c.resolveModel(req)
	if err != nil {
		return nil, err
	}
	if modelID == "" {
		return nil, errors.New("openai: model identifier is required")
	}
	toolDefs, codec, err := encodeTools(req.Tools, modelID, c.exactTools)
	if err != nil {
		return nil, err
	}
	input, err := c.encodeMessages(req.Messages, codec.providerNames())
	if err != nil {
		return nil, err
	}
	request := responses.ResponseNewParams{
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: input,
		},
		Model:   modelID,
		Store:   param.NewOpt(false),
		Include: []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent},
	}
	if c.bedrock {
		request.Background = param.NewOpt(false)
		request.Truncation = responses.ResponseNewParamsTruncationDisabled
		request.PromptCacheOptions = responses.ResponseNewParamsPromptCacheOptions{Mode: "explicit"}
	}
	if len(toolDefs) > 0 {
		request.Tools = toolDefs
	}
	if maxTokens := c.effectiveMaxCompletionTokens(req.MaxTokens); maxTokens > 0 {
		request.MaxOutputTokens = param.NewOpt(int64(maxTokens))
	}
	if req.Thinking.ReasoningRequested() {
		if req.Temperature > 0 {
			return nil, errors.New("openai: temperature is not supported when reasoning is requested")
		}
	} else if temperature := c.effectiveTemperature(req.Temperature); temperature > 0 {
		request.Temperature = param.NewOpt(float64(temperature))
	}
	if req.Thinking != nil {
		reasoning, err := encodeThinking(req.Thinking, modelID)
		if err != nil {
			return nil, err
		}
		request.Reasoning = reasoning
	}
	var outputProjection *strictSchemaProjection
	if req.StructuredOutput != nil {
		textConfig, projection, ok, err := encodeStructuredOutput(req.StructuredOutput, modelID)
		if err != nil {
			return nil, err
		}
		if ok {
			request.Text = textConfig
			outputProjection = projection
		}
	}
	if req.ToolChoice != nil {
		choice, ok, err := encodeToolChoice(req.ToolChoice, codec.providerNames())
		if err != nil {
			return nil, err
		}
		if ok {
			request.ToolChoice = choice
		}
	}
	search, err := prepareToolSearch(req, &request)
	if err != nil {
		return nil, err
	}
	return &preparedRequest{
		request:            request,
		codec:              codec,
		resolvedModelID:    modelID,
		resolvedModelClass: modelClass,
		structuredOutput:   req.StructuredOutput,
		outputProjection:   outputProjection,
		search:             search,
	}, nil
}

// validateRequestBoundary rejects request shapes that the OpenAI Responses path
// cannot represent without silent degradation.
func validateRequestBoundary(req *model.Request) error {
	if req == nil {
		return nil
	}
	if req.Cache != nil && (req.Cache.AfterSystem || req.Cache.AfterTools) {
		return errors.New("openai: request caching is not supported")
	}
	if err := validateOpenAITemperature(req.Temperature); err != nil {
		return fmt.Errorf("openai: %w", err)
	}
	return nil
}

// validateOpenAITemperature enforces the Responses API sampling range before
// request construction.
func validateOpenAITemperature(temperature float32) error {
	value := float64(temperature)
	if math.IsNaN(value) || math.IsInf(value, 0) || temperature < 0 || temperature > 2 {
		return errors.New("temperature must be between 0 and 2")
	}
	return nil
}

// resolveModel chooses the concrete provider model ID plus the logical model
// class associated with the request.
func (c *provider) resolveModel(req *model.Request) (string, model.ModelClass, error) {
	if req.Model != "" {
		return req.Model, req.ModelClass, nil
	}
	switch req.ModelClass {
	case model.ModelClassHighReasoning:
		if c.highModel != "" {
			return c.highModel, model.ModelClassHighReasoning, nil
		}
		return "", "", errors.New("openai: high-reasoning model class requested but HighModel is not configured")
	case model.ModelClassSmall:
		if c.smallModel != "" {
			return c.smallModel, model.ModelClassSmall, nil
		}
		return "", "", errors.New("openai: small model class requested but SmallModel is not configured")
	case "", model.ModelClassDefault:
		return c.defaultModel, model.ModelClassDefault, nil
	default:
		return "", "", fmt.Errorf("openai: unsupported model class %q", req.ModelClass)
	}
}

func (c *provider) effectiveMaxCompletionTokens(requested int) int {
	if requested > 0 {
		return requested
	}
	return c.maxCompletionTokens
}

func (c *provider) effectiveTemperature(requested float32) float32 {
	if requested > 0 {
		return requested
	}
	return c.temperature
}

// encodeThinking translates a validated provider-neutral ThinkingOptions value
// into OpenAI Responses reasoning parameters without remapping or dropping any
// requested setting.
func encodeThinking(opts *model.ThinkingOptions, modelID string) (shared.ReasoningParam, error) {
	if opts == nil {
		return shared.ReasoningParam{}, nil
	}
	var reasoning shared.ReasoningParam
	switch opts.Effort {
	case model.ThinkingEffortDefault:
		// Omit effort so the provider applies its own default.
	case model.ThinkingEffortNone:
		reasoning.Effort = shared.ReasoningEffortNone
	case model.ThinkingEffortMinimal:
		reasoning.Effort = shared.ReasoningEffortMinimal
	case model.ThinkingEffortLow:
		reasoning.Effort = shared.ReasoningEffortLow
	case model.ThinkingEffortMedium:
		reasoning.Effort = shared.ReasoningEffortMedium
	case model.ThinkingEffortHigh:
		reasoning.Effort = shared.ReasoningEffortHigh
	case model.ThinkingEffortXHigh:
		reasoning.Effort = shared.ReasoningEffortXhigh
	case model.ThinkingEffortMax:
		reasoning.Effort = shared.ReasoningEffortMax
	default:
		return shared.ReasoningParam{}, fmt.Errorf(
			"openai: model %q does not support thinking effort %q: %w",
			modelID,
			opts.Effort,
			model.ErrThinkingUnsupported,
		)
	}
	if opts.Summaries {
		reasoning.Summary = shared.ReasoningSummaryAuto
	}
	return reasoning, nil
}

func (t sdkTransport) Complete(ctx context.Context, request responses.ResponseNewParams) (*responses.Response, error) {
	return t.client.New(ctx, request)
}

func (t sdkTransport) Stream(ctx context.Context, request responses.ResponseNewParams) responseStream {
	return t.client.NewStreaming(ctx, request)
}

// isRateLimited reports whether err represents an OpenAI throttling response.
func isRateLimited(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, model.ErrRateLimited) {
		return true
	}
	var apiErr *openaisdk.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusTooManyRequests || strings.EqualFold(fmt.Sprint(apiErr.Code), "rate_limit_exceeded")
	}
	return false
}

// wrapOpenAIError converts SDK errors into stable provider errors used by the
// runtime for retry and UX decisions.
func wrapOpenAIError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	providerErr := providerErrorFromSDK(operation, err)
	if errors.Is(providerErr, model.ErrRateLimited) {
		return providerErr
	}
	if isRateLimited(err) {
		return errors.Join(model.ErrRateLimited, providerErr)
	}
	return providerErr
}

func providerErrorFromSDK(operation string, err error) error {
	if err == nil {
		return nil
	}
	var (
		status int
		code   string
		msg    string
	)
	var apiErr *openaisdk.Error
	var streamErr *ssestream.StreamError
	if errors.As(err, &apiErr) {
		status = apiErr.StatusCode
		code = fmt.Sprint(apiErr.Code)
		msg = apiErr.Message
	} else if errors.As(err, &streamErr) {
		// The SDK retains nested stream errors as event bytes rather than HTTP
		// errors. Decode their fields without inventing an HTTP status.
		var envelope struct {
			Error openaisdk.Error `json:"error"`
		}
		if json.Unmarshal(streamErr.Event.Data, &envelope) == nil {
			// The SDK's response decoder can stringify non-string fields.
			// Check retained JSON types before trusting any decoded value;
			// omitted and null fields retain their existing absence behavior.
			for _, raw := range []string{
				envelope.Error.JSON.Type.Raw(),
				envelope.Error.JSON.Code.Raw(),
				envelope.Error.JSON.Message.Raw(),
				envelope.Error.JSON.Param.Raw(),
			} {
				if raw == "" || raw == "null" {
					continue
				}
				var text string
				if json.Unmarshal([]byte(raw), &text) != nil {
					return newProviderError(operation, 0, "", err.Error(), err)
				}
			}
			code = envelope.Error.Code
			msg = envelope.Error.Message
			if envelope.Error.Type == openAIServerError &&
				(code == "internal_server_error" || code == "service_unavailable") {
				if msg == "" {
					msg = err.Error()
				}
				return model.NewProviderError(openAIProviderName, operation, 0,
					model.ProviderErrorKindUnavailable, code, msg, "", true, err)
			}
		}
	}
	if msg == "" {
		msg = err.Error()
	}
	return newProviderError(operation, status, code, msg, err)
}

func providerErrorFromResponseFailure(operation string, code string, msg string, cause error) error {
	if msg == "" && cause != nil {
		msg = cause.Error()
	}
	status := inferredStatus(code)
	return newProviderError(operation, status, code, msg, cause)
}

func newProviderError(operation string, status int, code string, msg string, cause error) error {
	kind, retryable := classifyOpenAIError(status, code)
	providerErr := model.NewProviderError(
		openAIProviderName,
		operation,
		status,
		kind,
		code,
		msg,
		"",
		retryable,
		cause,
	)
	if kind == model.ProviderErrorKindRateLimited {
		return errors.Join(model.ErrRateLimited, providerErr)
	}
	return providerErr
}

func classifyOpenAIError(status int, code string) (model.ProviderErrorKind, bool) {
	normalized := strings.ToLower(code)
	switch {
	case status == http.StatusBadRequest:
		return model.ProviderErrorKindInvalidRequest, false
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return model.ProviderErrorKindAuth, false
	case status == http.StatusTooManyRequests:
		return model.ProviderErrorKindRateLimited, true
	case status >= http.StatusInternalServerError && status < 600:
		return model.ProviderErrorKindUnavailable, true
	case normalized == "rate_limit_exceeded":
		return model.ProviderErrorKindRateLimited, true
	case normalized == openAIServerError || normalized == "vector_store_timeout":
		return model.ProviderErrorKindUnavailable, true
	case normalized == "invalid_prompt" || strings.HasPrefix(normalized, "invalid_"):
		return model.ProviderErrorKindInvalidRequest, false
	default:
		return model.ProviderErrorKindUnknown, false
	}
}

func inferredStatus(code string) int {
	switch strings.ToLower(code) {
	case "rate_limit_exceeded":
		return http.StatusTooManyRequests
	case openAIServerError, "vector_store_timeout":
		return http.StatusInternalServerError
	case "invalid_prompt":
		return http.StatusBadRequest
	default:
		if strings.HasPrefix(strings.ToLower(code), "invalid_") {
			return http.StatusBadRequest
		}
		return 0
	}
}
