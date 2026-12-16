package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

func TestAnthropicOutputLimited(t *testing.T) {
	tests := []struct {
		name   string
		reason sdk.StopReason
		want   bool
	}{
		{name: "maximum output tokens", reason: sdk.StopReasonMaxTokens, want: true},
		{name: "context window", reason: sdk.StopReasonModelContextWindowExceeded, want: true},
		{name: "natural end", reason: sdk.StopReasonEndTurn},
		{name: "tool use", reason: sdk.StopReasonToolUse},
		{name: "refusal", reason: sdk.StopReasonRefusal},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response, err := translateResponse(&sdk.Message{
				StopReason: test.reason,
				Content: []sdk.ContentBlockUnion{{
					Type: "text",
					Text: "answer",
				}},
			}, nil)

			require.NoError(t, err)
			require.Equal(t, test.want, response.OutputLimited)
		})
	}
}

// mustAnthropicToolInput compiles a static test schema.
func mustAnthropicToolInput(t *testing.T, schema rawjson.Message) model.ToolInput {
	t.Helper()
	input, err := model.AdvertisedToolInputFromSchema(schema)
	require.NoError(t, err)
	return input
}

// mustAnthropicUsage decodes a JSON usage payload into sdk.Usage so SDK JSON
// presence metadata matches a real Anthropic wire response.
func mustAnthropicUsage(t *testing.T, raw string) sdk.Usage {
	t.Helper()
	var usage sdk.Usage
	require.NoError(t, json.Unmarshal([]byte(raw), &usage))
	return usage
}

type (
	// stubMessagesClient records the last request per Messages endpoint and
	// replays canned responses.
	stubMessagesClient struct {
		lastParams      sdk.MessageNewParams
		lastCountParams sdk.MessageCountTokensParams
		countCalls      int
		resp            *sdk.Message
		countResp       *sdk.MessageTokensCount
		err             error
		countErr        error

		stream *ssestream.Stream[sdk.MessageStreamEventUnion]
	}

	// noopDecoder terminates a stream immediately for streaming stubs.
	noopDecoder struct{}

	closeTrackingDecoder struct {
		closed   bool
		closeErr error
	}

	// roundTripFunc adapts a function to http.RoundTripper so tests can
	// observe the wire request a real SDK client produces.
	roundTripFunc func(*http.Request) (*http.Response, error)
)

func TestTranslateResponsePreservesThinkingInOneAssistantMessage(t *testing.T) {
	resp, err := translateResponse(&sdk.Message{
		StopReason: sdk.StopReasonToolUse,
		Content: []sdk.ContentBlockUnion{
			{Type: "thinking", Thinking: "reasoning", Signature: "sig"},
			{Type: "text", Text: "answer"},
			{Type: "tool_use", ID: "call-1", Name: "lookup", Input: json.RawMessage(`{"id":"a"}`)},
		},
	}, map[string]string{"lookup": "svc.lookup"})

	require.NoError(t, err)
	require.Len(t, resp.Content, 1)
	require.Equal(t, []model.Part{
		model.ThinkingPart{Text: "reasoning", Signature: "sig", Final: true},
		model.TextPart{Text: "answer"},
		model.ToolUsePart{ID: "call-1", Name: "svc.lookup", Input: rawjson.Message(`{"id":"a"}`)},
	}, resp.Content[0].Parts)
}

func TestTranslateResponseAssignsDenseThinkingIndexes(t *testing.T) {
	resp, err := translateResponse(&sdk.Message{
		StopReason: sdk.StopReasonEndTurn,
		Content: []sdk.ContentBlockUnion{
			{Type: "text", Text: "before"},
			{Type: "thinking", Thinking: "first", Signature: "sig-1"},
			{Type: "text", Text: "between"},
			{Type: "redacted_thinking", Data: "opaque"},
		},
	}, nil)

	require.NoError(t, err)
	assert.Equal(t, 0, resp.Content[0].Parts[1].(model.ThinkingPart).Index)
	assert.Equal(t, 1, resp.Content[0].Parts[3].(model.ThinkingPart).Index)
}

func TestTranslateResponsePreservesOmittedThinkingDisplay(t *testing.T) {
	resp, err := translateResponse(&sdk.Message{
		StopReason: sdk.StopReasonToolUse,
		Content: []sdk.ContentBlockUnion{
			{Type: "thinking", Signature: "sig"},
			{Type: "tool_use", ID: "call-1", Name: "lookup", Input: json.RawMessage(`{"id":"a"}`)},
		},
	}, map[string]string{"lookup": "svc.lookup"})

	require.NoError(t, err)
	require.Equal(t, []model.Part{
		model.ThinkingPart{Signature: "sig", Final: true},
		model.ToolUsePart{ID: "call-1", Name: "svc.lookup", Input: rawjson.Message(`{"id":"a"}`)},
	}, resp.Content[0].Parts)
}

func TestCompleteRejectsMissingToolCallIDWithUsage(t *testing.T) {
	stub := &stubMessagesClient{resp: &sdk.Message{
		Content: []sdk.ContentBlockUnion{{
			Type:  "tool_use",
			Name:  "lookup",
			Input: json.RawMessage(`{"id":"a"}`),
		}},
		StopReason: sdk.StopReasonToolUse,
		Usage:      mustAnthropicUsage(t, `{"input_tokens":7,"output_tokens":2}`),
	}}
	client, err := New(stub, Options{DefaultModel: "claude-test", MaxTokens: 64})
	require.NoError(t, err)

	response, err := client.Complete(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "look up a"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "lookup",
			Description: "Look up a value.",
			Input:       mustAnthropicToolInput(t, rawjson.Message(`{"type":"object"}`)),
		}},
	})

	require.Nil(t, response)
	var validationErr *model.OutputValidationError
	require.ErrorAs(t, err, &validationErr)
	require.ErrorContains(t, errors.Unwrap(validationErr), "response tool use block missing ID")
	require.Equal(t, &model.TokenUsage{
		Model:        "claude-test",
		InputTokens:  7,
		OutputTokens: 2,
		TotalTokens:  9,
	}, validationErr.Usage())
}

// TestCompleteReportsCacheAndReasoningUsage verifies the Anthropic usage
// mapping through the model client: input_tokens already excludes cached
// input, so the three input counts stay apart, the total covers all four
// billing counts, and thinking_tokens is reported as the reasoning part of
// output. The counts are from a live response with thinking text omitted.
func TestCompleteReportsCacheAndReasoningUsage(t *testing.T) {
	stub := &stubMessagesClient{resp: &sdk.Message{
		Content:    []sdk.ContentBlockUnion{{Type: "text", Text: "ok"}},
		StopReason: sdk.StopReasonEndTurn,
		Usage: mustAnthropicUsage(t, `{
			"input_tokens": 31,
			"cache_creation_input_tokens": 19691,
			"cache_read_input_tokens": 7,
			"output_tokens": 428,
			"output_tokens_details": {"thinking_tokens": 363}
		}`),
	}}
	client, err := NewProvider(stub, Options{DefaultModel: "claude-test", MaxTokens: 128})
	require.NoError(t, err)
	wrapped, err := model.NewClient(client)
	require.NoError(t, err)

	response, err := wrapped.Complete(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "hello"}},
		}},
	})

	require.NoError(t, err)
	assert.Equal(t, model.TokenUsage{
		Model:            "claude-test",
		InputTokens:      31,
		CacheReadTokens:  7,
		CacheWriteTokens: 19691,
		OutputTokens:     428,
		ReasoningTokens:  363,
		TotalTokens:      31 + 7 + 19691 + 428,
	}, response.Usage)
}

func TestTranslateResponsePreservesTextCitations(t *testing.T) {
	resp, err := translateResponse(&sdk.Message{
		StopReason: sdk.StopReasonEndTurn,
		Content: []sdk.ContentBlockUnion{{
			Type: "text",
			Text: "supported answer",
			Citations: []sdk.TextCitationUnion{{
				Type:           "char_location",
				CitedText:      "source excerpt",
				DocumentIndex:  2,
				DocumentTitle:  "Manual",
				FileID:         "file-1",
				StartCharIndex: 10,
				EndCharIndex:   20,
			}},
		}},
	}, nil)

	require.NoError(t, err)
	require.Equal(t, []model.Part{model.CitationsPart{
		Text: "supported answer",
		Citations: []model.Citation{{
			Title:         "Manual",
			Source:        "file-1",
			SourceContent: []string{"source excerpt"},
			Location: model.CitationLocation{
				DocumentChar: &model.DocumentCharLocation{
					DocumentIndex: 2,
					Start:         10,
					End:           20,
				},
			},
		}},
	}}, resp.Content[0].Parts)
}

func TestTranslateResponsePreservesRedactedThinking(t *testing.T) {
	resp, err := translateResponse(&sdk.Message{
		StopReason: sdk.StopReasonEndTurn,
		Content: []sdk.ContentBlockUnion{{
			Type: "redacted_thinking",
			Data: "opaque",
		}},
	}, nil)

	require.NoError(t, err)
	require.Equal(t, []model.Part{
		model.ThinkingPart{Redacted: []byte("opaque"), Final: true},
	}, resp.Content[0].Parts)
}

func (s *stubMessagesClient) New(_ context.Context, body sdk.MessageNewParams, _ ...option.RequestOption) (*sdk.Message, error) {
	s.lastParams = body
	return s.resp, s.err
}

func (s *stubMessagesClient) NewStreaming(_ context.Context, body sdk.MessageNewParams, _ ...option.RequestOption) *ssestream.Stream[sdk.MessageStreamEventUnion] {
	s.lastParams = body
	if s.stream == nil {
		dec := &noopDecoder{}
		s.stream = ssestream.NewStream[sdk.MessageStreamEventUnion](dec, nil)
	}
	return s.stream
}

func (s *stubMessagesClient) CountTokens(_ context.Context, body sdk.MessageCountTokensParams, _ ...option.RequestOption) (*sdk.MessageTokensCount, error) {
	s.countCalls++
	s.lastCountParams = body
	return s.countResp, s.countErr
}

func (n *noopDecoder) Event() ssestream.Event { return ssestream.Event{} }
func (n *noopDecoder) Next() bool             { return false }
func (n *noopDecoder) Close() error           { return nil }
func (n *noopDecoder) Err() error             { return nil }

func (*closeTrackingDecoder) Event() ssestream.Event { return ssestream.Event{} }
func (*closeTrackingDecoder) Next() bool             { return false }
func (d *closeTrackingDecoder) Close() error {
	d.closed = true
	return d.closeErr
}
func (*closeTrackingDecoder) Err() error { return nil }

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestComplete_TextOnly(t *testing.T) {
	stub := &stubMessagesClient{}
	cl, err := New(stub, Options{
		DefaultModel: "claude-3.5-sonnet",
		MaxTokens:    128,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := &model.Request{
		Messages: []*model.Message{
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{
					model.TextPart{Text: "hello"},
				},
			},
		},
	}

	stub.resp = &sdk.Message{
		Content: []sdk.ContentBlockUnion{
			{
				Type: "text",
				Text: "world",
			},
		},
		StopReason: sdk.StopReasonEndTurn,
		Usage:      mustAnthropicUsage(t, `{"input_tokens":10,"output_tokens":5}`),
	}

	resp, err := cl.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(resp.Content) != 1 {
		t.Fatalf("expected 1 content message, got %d", len(resp.Content))
	}
	if got := resp.Content[0].Parts[0].(model.TextPart).Text; got != "world" {
		t.Fatalf("unexpected text %q", got)
	}
	if resp.StopReason != string(sdk.StopReasonEndTurn) {
		t.Fatalf("unexpected stop reason %q", resp.StopReason)
	}
	if resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 5 || resp.Usage.TotalTokens != 15 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestCompleteStreamsWhenOutputLimitExceedsNonStreamingTransport(t *testing.T) {
	var requestBody []byte
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var err error
		requestBody, err = io.ReadAll(req.Body)
		require.NoError(t, err)
		body := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}
	sdkClient := sdk.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL("https://anthropic.test"),
		option.WithHTTPClient(httpClient),
	)
	client, err := New(&sdkClient.Messages, Options{
		DefaultModel: "claude-sonnet-5",
		MaxTokens:    32768,
	})
	require.NoError(t, err)

	response, err := client.Complete(t.Context(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "hello"}},
		}},
	})

	require.NoError(t, err)
	require.NotNil(t, response)
	assert.Equal(t, []model.Part{model.TextPart{Text: "world"}}, response.Content[0].Parts)
	assert.Equal(t, 10, response.Usage.InputTokens)
	assert.Equal(t, 5, response.Usage.OutputTokens)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(requestBody, &payload))
	assert.Equal(t, true, payload["stream"])
	assert.EqualValues(t, 32768, payload["max_tokens"])
}

func TestCountTokensRejectsInvalidRequestBeforeProviderCall(t *testing.T) {
	request := func(schema rawjson.Message) *model.Request {
		return &model.Request{
			Messages: []*model.Message{{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "count this"}},
			}},
			StructuredOutput: &model.StructuredOutput{Name: "result", Schema: schema},
		}
	}
	tests := []struct {
		name    string
		request *model.Request
		wantErr bool
	}{
		{name: "nil request", wantErr: true},
		{name: "unsupported model class", request: &model.Request{ModelClass: "unsupported"}, wantErr: true},
		{name: "missing structured schema", request: request(nil), wantErr: true},
		{name: "malformed structured schema", request: request(rawjson.Message(`{"type":`)), wantErr: true},
		{
			name:    "semantically invalid structured schema",
			request: request(rawjson.Message(`{"type":"not-a-json-type"}`)),
			wantErr: true,
		},
		{name: "valid structured schema", request: request(rawjson.Message(`{"type":"object"}`))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stubMessagesClient{countResp: &sdk.MessageTokensCount{InputTokens: 3}}
			raw, err := NewProvider(stub, Options{
				DefaultModel: "anthropic.claude-sonnet-5",
				MaxTokens:    128,
			})
			require.NoError(t, err)
			counter, ok := raw.(model.TokenCounter)
			require.True(t, ok)

			_, err = counter.CountTokens(context.Background(), tt.request)

			if tt.wantErr {
				require.Error(t, err)
				assert.Zero(t, stub.countCalls)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, stub.countCalls)
		})
	}
}

func TestCountTokensUsesCanonicalAnthropicRequest(t *testing.T) {
	stub := &stubMessagesClient{
		countResp: &sdk.MessageTokensCount{InputTokens: 42},
	}
	client, err := New(stub, Options{
		DefaultModel: "anthropic.claude-sonnet-5",
		MaxTokens:    128,
	})
	require.NoError(t, err)

	count, err := client.CountTokens(context.Background(), &model.Request{
		ModelClass: model.ModelClassDefault,
		Messages: []*model.Message{
			{
				Role:  model.ConversationRoleSystem,
				Parts: []model.Part{model.TextPart{Text: "system"}},
			},
			{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "hello"}},
			},
			{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{
					model.ThinkingPart{Text: "reasoning", Signature: "sig", Final: true},
					model.TextPart{Text: "answer"},
				},
			},
		},
		Tools: []*model.ToolDefinition{{
			Name:        "lookup",
			Description: "Look up a value.",
			Input: mustAnthropicToolInput(t, rawjson.Message(
				`{"type":"object","properties":{"id":{"type":"string"}}}`,
			)),
		}},
		Cache: &model.CacheOptions{
			AfterSystem: true,
			AfterTools:  true,
		},
	})

	require.NoError(t, err)
	assert.Equal(t, model.TokenCount{
		Model:       "anthropic.claude-sonnet-5",
		ModelClass:  model.ModelClassDefault,
		InputTokens: 42,
		Exact:       true,
	}, count)
	assert.Equal(t, sdk.Model("anthropic.claude-sonnet-5"), stub.lastCountParams.Model)
	require.Len(t, stub.lastCountParams.Messages, 2)
	require.Len(t, stub.lastCountParams.Messages[1].Content, 2)
	assert.NotNil(t, stub.lastCountParams.Messages[1].Content[0].OfThinking)
	assert.NotNil(t, stub.lastCountParams.Messages[1].Content[1].OfText)
	require.Len(t, stub.lastCountParams.System.OfTextBlockArray, 1)
	assert.Equal(t, "ephemeral", string(stub.lastCountParams.System.OfTextBlockArray[0].CacheControl.Type))
	require.Len(t, stub.lastCountParams.Tools, 1)
	assert.Equal(t, "ephemeral", string(stub.lastCountParams.Tools[0].OfTool.CacheControl.Type))
}

func TestCountTokensMapsCanonicalToolUseID(t *testing.T) {
	stub := &stubMessagesClient{
		countResp: &sdk.MessageTokensCount{InputTokens: 42},
	}
	client, err := New(stub, Options{DefaultModel: "anthropic.claude-sonnet-5"})
	require.NoError(t, err)

	_, err = client.CountTokens(context.Background(), &model.Request{
		Messages: []*model.Message{
			{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "start"}},
			},
			{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{model.ToolUsePart{
					ID:    "run/turn/attempt-1/tool/0",
					Name:  "lookup",
					Input: rawjson.Message(`{}`),
				}},
			},
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{model.ToolResultPart{
					ToolUseID: "run/turn/attempt-1/tool/0",
					Content:   "done",
				}},
			},
		},
	})

	require.NoError(t, err)
	require.Len(t, stub.lastCountParams.Messages, 3)
	require.Equal(t, "t1", stub.lastCountParams.Messages[1].Content[0].OfToolUse.ID)
	require.Equal(t, "t1", stub.lastCountParams.Messages[2].Content[0].OfToolResult.ToolUseID)
}

// Counting is exempt from completion policy: a client that relies on
// per-request MaxTokens for completions (Options.MaxTokens unset) must still
// count, because the count API carries no max_tokens at all.
func TestCountTokensWithoutDefaultMaxTokens(t *testing.T) {
	stub := &stubMessagesClient{
		countResp: &sdk.MessageTokensCount{InputTokens: 7},
	}
	client, err := New(stub, Options{DefaultModel: "anthropic.claude-sonnet-5"})
	require.NoError(t, err)

	count, err := client.CountTokens(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "hello"}},
		}},
	})

	require.NoError(t, err)
	assert.Equal(t, 7, count.InputTokens)
	assert.True(t, count.Exact)
}

// A tool-less count request must omit the tools field entirely, exactly as
// the equivalent completion does — gateways may treat "tools": [] and an
// absent field differently.
func TestCountTokensOmitsEmptyTools(t *testing.T) {
	stub := &stubMessagesClient{
		countResp: &sdk.MessageTokensCount{InputTokens: 7},
	}
	client, err := New(stub, Options{DefaultModel: "anthropic.claude-sonnet-5"})
	require.NoError(t, err)

	_, err = client.CountTokens(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "hello"}},
		}},
	})

	require.NoError(t, err)
	assert.Nil(t, stub.lastCountParams.Tools)
}

func TestCountTokensEnablesToolExamplesBeta(t *testing.T) {
	var (
		beta string
		body []byte
	)
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		beta = req.Header.Get("anthropic-beta")
		var err error
		body, err = io.ReadAll(req.Body)
		require.NoError(t, err)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"input_tokens":42}`)),
		}, nil
	})}
	sdkClient := sdk.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL("https://anthropic.test"),
		option.WithHTTPClient(httpClient),
	)
	client, err := New(&sdkClient.Messages, Options{
		DefaultModel: "anthropic.claude-sonnet-5",
		MaxTokens:    128,
	})
	require.NoError(t, err)
	spec := tools.TypeSpec{
		Name:                     "ReportsConcurrentPayload",
		Schema:                   tools.RawJSON(`{"type":"object","properties":{"minimum":{"type":"integer","const":9007199254740993},"ratios":{"type":"array","items":{"type":"number"}}},"required":["minimum","ratios"],"example":{"minimum":9007199254740993,"ratios":[0.25,2]}}`),
		SchemaWithoutRootExample: tools.RawJSON(`{"type":"object","properties":{"minimum":{"type":"integer","const":9007199254740993},"ratios":{"type":"array","items":{"type":"number"}}},"required":["minimum","ratios"]}`),
		ExampleJSON:              tools.RawJSON(`{"minimum":9007199254740993,"ratios":[0.25,2]}`),
		Codec: tools.JSONCodec[any]{
			FromJSON: func(data []byte) (any, error) {
				var value any
				err := json.Unmarshal(data, &value)
				return value, err
			},
		},
	}
	definition := model.ToolDefinitionFromSpec(tools.ToolSpec{
		Name:        "reports.concurrent",
		Description: "Check concurrent reports",
		Payload:     spec,
	})

	_, err = client.CountTokens(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "hello"}},
		}},
		Tools: []*model.ToolDefinition{definition},
	})

	require.NoError(t, err)
	assert.Equal(t, "tool-examples-2025-10-29", beta)
	var request struct {
		Tools []struct {
			InputSchema   json.RawMessage   `json:"input_schema"`
			InputExamples []json.RawMessage `json:"input_examples"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(body, &request))
	require.Len(t, request.Tools, 1)
	require.Len(t, request.Tools[0].InputExamples, 1)
	require.JSONEq(t,
		`{"type":"object","properties":{"minimum":{"type":"integer","const":9007199254740993},"ratios":{"type":"array","items":{"type":"number"}}},"required":["minimum","ratios"]}`,
		string(request.Tools[0].InputSchema),
	)
	require.JSONEq(t,
		`{"minimum":9007199254740993,"ratios":[0.25,2]}`,
		string(request.Tools[0].InputExamples[0]),
	)
}

func TestEncodeToolsKeepsExamplesInSchema(t *testing.T) {
	input, err := model.ToolInputFromContract("reports.concurrent", model.ToolInputContract{
		Schema: rawjson.Message(
			`{"type":"object","properties":{"minimum":{"type":"integer"}},"required":["minimum"],"example":{"minimum":3}}`,
		),
		SchemaWithoutRootExample: rawjson.Message(
			`{"type":"object","properties":{"minimum":{"type":"integer"}},"required":["minimum"]}`,
		),
		ExampleJSON: rawjson.Message(`{"minimum":3}`),
	})
	require.NoError(t, err)

	encoded, _, _, err := encodeTools(
		t.Context(),
		[]*model.ToolDefinition{{
			Name:        "reports.concurrent",
			Description: "Check concurrent reports",
			Input:       input,
		}},
		false,
		true,
	)

	require.NoError(t, err)
	require.Len(t, encoded, 1)
	require.NotNil(t, encoded[0].OfTool)
	assert.Empty(t, encoded[0].OfTool.InputExamples)
	schema, err := json.Marshal(encoded[0].OfTool.InputSchema)
	require.NoError(t, err)
	require.JSONEq(
		t,
		`{"type":"object","properties":{"minimum":{"type":"integer"}},"required":["minimum"],"example":{"minimum":3}}`,
		string(schema),
	)
}

// The beta must be opt-in per request: gateways that proxy the Messages API
// (Bedrock Mantle) reject beta identifiers they do not recognize, so a tool set
// carrying no authored examples must go out with no beta header at all.
func TestToolExamplesBetaOmittedWithoutAuthoredExamples(t *testing.T) {
	cases := []struct {
		name  string
		tools []*model.ToolDefinition
	}{
		{
			name:  "no tools",
			tools: nil,
		},
		{
			name: "tool without examples",
			tools: []*model.ToolDefinition{{
				Name:        "reports.complete",
				Description: "Complete a report",
				Input: mustAnthropicToolInput(t, rawjson.Message(
					`{"type":"object","properties":{"id":{"type":"string"}}}`,
				)),
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var headers http.Header
			httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				headers = req.Header
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"input_tokens":7}`)),
				}, nil
			})}
			sdkClient := sdk.NewClient(
				option.WithAPIKey("test-key"),
				option.WithBaseURL("https://anthropic.test"),
				option.WithHTTPClient(httpClient),
			)
			client, err := New(&sdkClient.Messages, Options{
				DefaultModel: "anthropic.claude-sonnet-5",
				MaxTokens:    128,
			})
			require.NoError(t, err)

			_, err = client.CountTokens(context.Background(), &model.Request{
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
				Tools: tc.tools,
			})

			require.NoError(t, err)
			assert.Empty(t, headers.Values("anthropic-beta"))
		})
	}
}

func TestComplete_ToolUse(t *testing.T) {
	stub := &stubMessagesClient{}
	cl, err := New(stub, Options{
		DefaultModel: "claude-3.5-sonnet",
		MaxTokens:    128,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := &model.Request{
		Messages: []*model.Message{
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{
					model.TextPart{Text: "call tool"},
				},
			},
		},
		Tools: []*model.ToolDefinition{
			{
				Name:        "test.tool",
				Description: "test tool",
				Input:       mustAnthropicToolInput(t, rawjson.Message(`{"type":"object"}`)),
			},
		},
	}

	tools, canon, prov, err := encodeTools(context.Background(), req.Tools, false, false)
	if err != nil {
		t.Fatalf("encodeTools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 encoded tool, got %d", len(tools))
	}
	if len(canon) != 1 || len(prov) != 1 {
		t.Fatalf("expected name maps, got canon=%v prov=%v", canon, prov)
	}

	sanitized := canon["test.tool"]
	if sanitized == "" {
		t.Fatalf("sanitizeToolName returned empty")
	}

	stub.resp = &sdk.Message{
		Content: []sdk.ContentBlockUnion{
			{
				Type:  "tool_use",
				Name:  sanitized,
				ID:    "tool-1",
				Input: json.RawMessage(`{"x":1}`),
			},
		},
		StopReason: sdk.StopReasonToolUse,
	}

	resp, err := cl.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(resp.ToolCalls()) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(resp.ToolCalls()))
	}
	call := resp.ToolCalls()[0]
	if string(call.Name) != "test.tool" {
		t.Fatalf("unexpected tool name %q", call.Name)
	}
	if call.ID != "tool-1" {
		t.Fatalf("unexpected tool ID %q", call.ID)
	}
	if string(call.Payload) != `{"x":1}` {
		t.Fatalf("unexpected payload %s", string(call.Payload))
	}
}

// TestCompletionParamsEncodesThinking proves the adapter encodes each resolved
// Claude thinking mode with the Messages SDK types and sends the effort in
// output_config. claudecaps owns which mode a request resolves to.
func TestCompletionParamsEncodesThinking(t *testing.T) {
	request := func(thinking *model.ThinkingOptions) *model.Request {
		return &model.Request{
			Messages: []*model.Message{{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "finish the task"}},
			}},
			Thinking: thinking,
		}
	}
	tests := []struct {
		name     string
		modelID  string
		thinking *model.ThinkingOptions
		assert   func(*testing.T, *sdk.MessageNewParams)
	}{
		{
			name:    "no choice sends neither field",
			modelID: "claude-opus-4-8",
			assert: func(t *testing.T, params *sdk.MessageNewParams) {
				assert.Equal(t, sdk.ThinkingConfigParamUnion{}, params.Thinking)
				assert.Empty(t, params.OutputConfig.Effort)
			},
		},
		{
			name:     "effort with summaries",
			modelID:  "claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortXHigh, Summaries: true},
			assert: func(t *testing.T, params *sdk.MessageNewParams) {
				require.NotNil(t, params.Thinking.OfAdaptive)
				assert.Equal(t, sdk.ThinkingConfigAdaptiveDisplaySummarized, params.Thinking.OfAdaptive.Display)
				assert.Equal(t, sdk.OutputConfigEffortXhigh, params.OutputConfig.Effort)
			},
		},
		{
			name:     "effort without summaries does not ask for a display",
			modelID:  "claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortLow},
			assert: func(t *testing.T, params *sdk.MessageNewParams) {
				require.NotNil(t, params.Thinking.OfAdaptive)
				assert.Empty(t, params.Thinking.OfAdaptive.Display)
				assert.Equal(t, sdk.OutputConfigEffortLow, params.OutputConfig.Effort)
			},
		},
		{
			name:     "none disables",
			modelID:  "claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			assert: func(t *testing.T, params *sdk.MessageNewParams) {
				assert.NotNil(t, params.Thinking.OfDisabled)
				assert.Empty(t, params.OutputConfig.Effort)
			},
		},
		{
			name:     "none on sonnet 5.5",
			modelID:  "claude-sonnet-5-5",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			assert: func(t *testing.T, params *sdk.MessageNewParams) {
				assert.NotNil(t, params.Thinking.OfBetweenTools)
				assert.Empty(t, params.OutputConfig.Effort)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cl := &provider{defaultModel: test.modelID, maxTok: 4096}
			test.assert(t, completionParamsFor(t, cl, request(test.thinking)))
		})
	}
}

// TestCompletionParamsKeepsThinkingWithForcedTool covers the planner turn that
// must end in one named tool call while the agent's policy asks for reasoning.
func TestCompletionParamsKeepsThinkingWithForcedTool(t *testing.T) {
	cl := &provider{defaultModel: "claude-opus-4-7", maxTok: 4096}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "finish the task"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "workflow.progress.complete",
			Description: "complete the task",
			Input:       mustAnthropicToolInput(t, rawjson.Message(`{"type":"object"}`)),
		}},
		ToolChoice: &model.ToolChoice{
			Mode: model.ToolChoiceModeTool,
			Name: "workflow.progress.complete",
		},
		Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true},
	}
	params := completionParamsFor(t, cl, req)
	require.NotNil(t, params.Thinking.OfAdaptive)
	require.NotNil(t, params.ToolChoice.OfTool)
	assert.Equal(t, sdk.OutputConfigEffortHigh, params.OutputConfig.Effort)
}

// TestCompletionParamsRejectsUnsupportedThinking proves a local refusal names
// the adapter and model and stays identifiable to callers.
func TestCompletionParamsRejectsUnsupportedThinking(t *testing.T) {
	cl := &provider{defaultModel: "claude-sonnet-4-5-20250929", maxTok: 4096}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "finish the task"}},
		}},
		Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
	}
	enc, err := cl.encodeRequest(context.Background(), req)
	require.NoError(t, err)
	_, err = cl.completionParams(context.Background(), req, enc)
	require.ErrorIs(t, err, model.ErrThinkingUnsupported)
	require.ErrorContains(
		t,
		err,
		`anthropic: model "claude-sonnet-4-5-20250929" does not support thinking effort "high"`,
	)
}

// TestCountTokensSendsThinkingModeWithoutEffort fixes the counting contract:
// the count request carries the thinking mode and never the effort level.
func TestCountTokensSendsThinkingModeWithoutEffort(t *testing.T) {
	stub := &stubMessagesClient{countResp: &sdk.MessageTokensCount{InputTokens: 1}}
	client, err := NewProvider(stub, Options{DefaultModel: "claude-opus-4-8"})
	require.NoError(t, err)
	_, err = client.(model.TokenCounter).CountTokens(context.Background(), &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "count this"}},
		}},
		Thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortMax, Summaries: true},
	})
	require.NoError(t, err)
	require.NotNil(t, stub.lastCountParams.Thinking.OfAdaptive)
	assert.Equal(t, sdk.ThinkingConfigAdaptiveDisplaySummarized, stub.lastCountParams.Thinking.OfAdaptive.Display)
	assert.Empty(t, stub.lastCountParams.OutputConfig.Effort)
}

func TestPrepareRequestMythosPreviewRejectsForcedTool(t *testing.T) {
	cl := &provider{
		defaultModel: "claude-mythos-preview",
		maxTok:       4096,
	}
	req := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "finish the task"}},
		}},
		Tools: []*model.ToolDefinition{{
			Name:        "workflow.progress.complete",
			Description: "complete the task",
			Input:       mustAnthropicToolInput(t, rawjson.Message(`{"type":"object"}`)),
		}},
		ToolChoice: &model.ToolChoice{
			Mode: model.ToolChoiceModeTool,
			Name: "workflow.progress.complete",
		},
	}

	_, err := cl.encodeRequest(context.Background(), req)
	require.EqualError(t, err, `anthropic: model "claude-mythos-preview" does not support forced tool choice mode "tool"`)
}

// completionParamsFor runs the full encode + completion-policy pipeline the
// way Complete and Stream do, failing the test on any error.
func completionParamsFor(t *testing.T, cl *provider, req *model.Request) *sdk.MessageNewParams {
	t.Helper()
	enc, err := cl.encodeRequest(context.Background(), req)
	require.NoError(t, err)
	params, err := cl.completionParams(context.Background(), req, enc)
	require.NoError(t, err)
	return params
}

func TestComplete_RateLimited(t *testing.T) {
	stub := &stubMessagesClient{
		err: model.ErrRateLimited,
	}
	cl, err := New(stub, Options{
		DefaultModel: "claude-3.5-sonnet",
		MaxTokens:    64,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := &model.Request{
		Messages: []*model.Message{
			{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{
					model.TextPart{Text: "hi"},
				},
			},
		},
	}

	_, err = cl.Complete(context.Background(), req)
	if !errors.Is(err, model.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
}

// TestComplete_RealSDK429Classified verifies that a genuine Anthropic SDK
// error (*sdk.Error, always returned as a pointer) with StatusCode 429 is
// classified as rate-limited. Before this decorator-free classification
// existed, isRateLimited only matched errors that already wrapped
// model.ErrRateLimited, so a real SDK 429 was never detected.
func TestComplete_RealSDK429Classified(t *testing.T) {
	stub := &stubMessagesClient{
		err: &sdk.Error{StatusCode: http.StatusTooManyRequests},
	}
	cl, err := New(stub, Options{DefaultModel: "claude-3.5-sonnet", MaxTokens: 64})
	require.NoError(t, err)

	req := &model.Request{
		Messages: []*model.Message{
			{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}},
		},
	}

	_, err = cl.Complete(context.Background(), req)
	require.ErrorIs(t, err, model.ErrRateLimited)
	pe, ok := model.AsProviderError(err)
	require.True(t, ok)
	assert.Equal(t, model.ProviderErrorKindRateLimited, pe.Kind())
	assert.Equal(t, "anthropic", pe.Provider())
	assert.True(t, pe.Retryable())
}

// TestStream_EstablishmentErrorClassified verifies that a stream
// establishment failure (surfaced by ssestream.Stream.Err() immediately
// after NewStreaming) is classified via the same status-to-kind table as
// Complete, not just left as an opaque wrapped error.
func TestStream_EstablishmentErrorClassified(t *testing.T) {
	stub := &stubMessagesClient{
		stream: ssestream.NewStream[sdk.MessageStreamEventUnion](
			&noopDecoder{},
			&sdk.Error{StatusCode: http.StatusInternalServerError},
		),
	}
	cl, err := New(stub, Options{DefaultModel: "claude-3.5-sonnet", MaxTokens: 64})
	require.NoError(t, err)

	req := &model.Request{
		Messages: []*model.Message{
			{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}},
		},
	}

	streamer, err := cl.Stream(context.Background(), req)
	require.Error(t, err)
	assert.Nil(t, streamer)
	pe, ok := model.AsProviderError(err)
	require.True(t, ok)
	assert.Equal(t, model.ProviderErrorKindUnavailable, pe.Kind())
	assert.True(t, pe.Retryable())
}

func TestStream_EstablishmentErrorJoinsCloseFailure(t *testing.T) {
	closeErr := errors.New("stream close failed")
	decoder := &closeTrackingDecoder{closeErr: closeErr}
	stub := &stubMessagesClient{
		stream: ssestream.NewStream[sdk.MessageStreamEventUnion](
			decoder,
			&sdk.Error{StatusCode: http.StatusInternalServerError},
		),
	}
	client, err := New(stub, Options{DefaultModel: "claude-3.5-sonnet", MaxTokens: 64})
	require.NoError(t, err)
	request := &model.Request{Messages: []*model.Message{{
		Role:  model.ConversationRoleUser,
		Parts: []model.Part{model.TextPart{Text: "hi"}},
	}}}

	stream, err := client.Stream(t.Context(), request)

	require.Nil(t, stream)
	require.Error(t, err)
	require.ErrorIs(t, err, closeErr)
	require.True(t, decoder.closed)
}

// TestComplete_ContextCancelPassthrough verifies that a context-cancellation
// error surfaced by the SDK call passes through unclassified: cancellation
// is consumer-side flow control, not a provider failure.
func TestComplete_ContextCancelPassthrough(t *testing.T) {
	cause := fmt.Errorf("rpc: %w", context.Canceled)
	stub := &stubMessagesClient{err: cause}
	cl, err := New(stub, Options{DefaultModel: "claude-3.5-sonnet", MaxTokens: 64})
	require.NoError(t, err)

	req := &model.Request{
		Messages: []*model.Message{
			{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}},
		},
	}

	_, err = cl.Complete(context.Background(), req)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, cause, err) // returned unwrapped, exactly as surfaced
	_, ok := model.AsProviderError(err)
	assert.False(t, ok)
}

func TestComplete_RejectsStructuredOutput(t *testing.T) {
	stub := &stubMessagesClient{}
	cl, err := New(stub, Options{
		DefaultModel: "claude-3.5-sonnet",
		MaxTokens:    64,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	request := &model.Request{
		Messages: []*model.Message{
			{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "hi"}},
			},
		},
		StructuredOutput: &model.StructuredOutput{
			Name:   "draft_from_transcript",
			Schema: tools.RawJSON(`{"type":"object"}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		request,
		func(*model.Response, *model.Completion) error { return nil },
	))
	_, err = cl.Complete(context.Background(), request)
	if !errors.Is(err, model.ErrStructuredOutputUnsupported) {
		t.Fatalf("expected ErrStructuredOutputUnsupported, got %v", err)
	}
}

func TestStream_RejectsStructuredOutput(t *testing.T) {
	stub := &stubMessagesClient{}
	cl, err := New(stub, Options{
		DefaultModel: "claude-3.5-sonnet",
		MaxTokens:    64,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	request := &model.Request{
		Messages: []*model.Message{
			{
				Role:  model.ConversationRoleUser,
				Parts: []model.Part{model.TextPart{Text: "hi"}},
			},
		},
		StructuredOutput: &model.StructuredOutput{
			Name:   "draft_from_transcript",
			Schema: tools.RawJSON(`{"type":"object"}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		request,
		func(*model.Response, *model.Completion) error { return nil },
	))
	_, err = cl.Stream(context.Background(), request)
	if !errors.Is(err, model.ErrStructuredOutputUnsupported) {
		t.Fatalf("expected ErrStructuredOutputUnsupported, got %v", err)
	}
}

func TestCompleteUsesNativeStructuredOutputOnSupportedModel(t *testing.T) {
	stub := &stubMessagesClient{
		resp: &sdk.Message{
			Model:      "claude-sonnet-5",
			StopReason: sdk.StopReasonEndTurn,
			Content: []sdk.ContentBlockUnion{{
				Type: "text",
				Text: `{"answer":"yes"}`,
			}},
		},
	}
	client, err := New(stub, Options{
		DefaultModel: "claude-sonnet-5",
		MaxTokens:    64,
	})
	require.NoError(t, err)
	request := &model.Request{
		Messages: []*model.Message{{
			Role:  model.ConversationRoleUser,
			Parts: []model.Part{model.TextPart{Text: "answer"}},
		}},
		StructuredOutput: &model.StructuredOutput{
			Name:   "answer",
			Schema: rawjson.Message(`{"type":"object","properties":{"answer":{"type":"string"}}}`),
		},
	}
	require.NoError(t, model.SetCompletionValidator(
		request,
		func(*model.Response, *model.Completion) error { return nil },
	))

	_, err = client.Complete(t.Context(), request)

	require.NoError(t, err)
	schemaType, ok := stub.lastParams.OutputConfig.Format.Schema["type"].(json.RawMessage)
	require.True(t, ok)
	assert.JSONEq(t, `"object"`, string(schemaType))
}

func TestCompleteUsageCompletenessAndValidationErrorUsage(t *testing.T) {
	var partialMsg sdk.Message
	require.NoError(t, json.Unmarshal([]byte(`{
		"id":"msg_1",
		"type":"message",
		"role":"assistant",
		"model":"claude-sonnet-5",
		"stop_reason":"end_turn",
		"content":[{"type":"text","text":"{\"answer\":\"yes\"}"}],
		"usage":{"input_tokens":14}
	}`), &partialMsg))
	stub := &stubMessagesClient{resp: &partialMsg}
	client, err := New(stub, Options{DefaultModel: "claude-sonnet-5", MaxTokens: 64})
	require.NoError(t, err)
	resp, err := client.Complete(t.Context(), &model.Request{
		Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.UsageReported)
	assert.True(t, resp.UsageIncomplete)
	assert.True(t, resp.HasObservedUsage())
	assert.Equal(t, 14, resp.Usage.InputTokens)

	// Unreported usage on provider translation rejection leaves Usage() nil.
	var noUsageInvalidMsg sdk.Message
	require.NoError(t, json.Unmarshal([]byte(`{
		"id":"msg_2",
		"type":"message",
		"role":"assistant",
		"model":"claude-sonnet-5",
		"stop_reason":"end_turn",
		"content":[{"type":"unknown_block"}]
	}`), &noUsageInvalidMsg))
	stub.resp = &noUsageInvalidMsg
	req := &model.Request{
		Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "hi"}}}},
	}
	_, err = client.Complete(t.Context(), req)
	var valErr *model.OutputValidationError
	require.ErrorAs(t, err, &valErr)
	assert.Nil(t, valErr.Usage())
}
