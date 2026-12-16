package bedrock

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
)

// ergoInferenceProfileARN uses the AWS documentation's example account ID.
const ergoInferenceProfileARN = "arn:aws:bedrock:us-west-2:111122223333:inference-profile/us.amazon.ergo-1.0"

// TestConverseEncodesThinking covers how the unary and streaming SDK inputs
// carry the modes and effort resolved for the requested model.
func TestConverseEncodesThinking(t *testing.T) {
	for _, test := range []struct {
		name, modelID string
		thinking      *model.ThinkingOptions
		fields        string
		effort        model.ThinkingEffort
	}{
		{name: "absent", modelID: "us.anthropic.claude-opus-4-8"},
		{
			name:     "provider default",
			modelID:  "us.anthropic.claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
		},
		{
			name:     "adaptive with effort",
			modelID:  "us.anthropic.claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
			fields:   `{"thinking":{"type":"adaptive"}}`,
			effort:   model.ThinkingEffortHigh,
		},
		{
			name:     "adaptive with summaries and default effort",
			modelID:  "us.anthropic.claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
			fields:   `{"thinking":{"type":"adaptive","display":"summarized"}}`,
		},
		{
			name:     "disabled",
			modelID:  "us.anthropic.claude-opus-4-8",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			fields:   `{"thinking":{"type":"disabled"}}`,
		},
		{
			name:     "between tools",
			modelID:  "us.anthropic.claude-sonnet-5-5",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortNone},
			fields:   `{"thinking":{"type":"between_tools"}}`,
		},
		{
			name:     "Ergo default",
			modelID:  "global.amazon.ergo-1.0",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
		},
		{
			name:     "Nova default",
			modelID:  "amazon.nova-2-lite-v1:0",
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortDefault},
		},
		{
			name:     "Ergo profile ARN carries xhigh",
			modelID:  ergoInferenceProfileARN,
			thinking: &model.ThinkingOptions{Effort: model.ThinkingEffortXHigh},
			effort:   model.ThinkingEffortXHigh,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &provider{highModel: test.modelID}
			req := forcedChoiceRequest(t, model.ToolChoiceModeTool)
			req.ModelClass = model.ModelClassHighReasoning
			req.Thinking = test.thinking
			parts, err := client.prepareRequest(req)
			require.NoError(t, err)

			unary, err := client.buildConverseInput(parts, req)
			require.NoError(t, err)
			stream, err := client.buildConverseStreamInput(parts, req)
			require.NoError(t, err)

			require.NotNil(t, unary.ToolConfig)
			require.NotNil(t, stream.ToolConfig)
			assert.IsType(t, &brtypes.ToolChoiceMemberTool{}, unary.ToolConfig.ToolChoice)
			assert.Equal(t, unary.ToolConfig.ToolChoice, stream.ToolConfig.ToolChoice)
			assert.Equal(t, unary.AdditionalModelRequestFields, stream.AdditionalModelRequestFields)
			assert.Equal(t, unary.OutputConfig, stream.OutputConfig)
			if test.fields == "" {
				assert.Nil(t, unary.AdditionalModelRequestFields)
			} else {
				require.NotNil(t, unary.AdditionalModelRequestFields)
				raw, err := unary.AdditionalModelRequestFields.MarshalSmithyDocument()
				require.NoError(t, err)
				assert.JSONEq(t, test.fields, string(raw))
			}
			if test.effort == "" {
				assert.Nil(t, unary.OutputConfig)
			} else {
				require.NotNil(t, unary.OutputConfig)
				assert.Equal(t, string(test.effort), aws.ToString(unary.OutputConfig.Effort))
				assert.Nil(t, unary.OutputConfig.TextFormat)
			}
		})
	}
}

// TestConverseRejectsUnsupportedThinking proves known refusals reach the
// caller with the resolved model and setting and without contacting AWS.
func TestConverseRejectsUnsupportedThinking(t *testing.T) {
	for _, test := range []struct {
		name, modelID, setting string
		thinking               model.ThinkingOptions
	}{
		{
			name: "Ergo none", modelID: "us.amazon.ergo-1.0", setting: `thinking effort "none"`,
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortNone},
		},
		{
			name: "Ergo minimal", modelID: "us.amazon.ergo-1.0", setting: `thinking effort "minimal"`,
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortMinimal},
		},
		{
			name: "Ergo summaries", modelID: ergoInferenceProfileARN, setting: "thinking summaries",
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortHigh, Summaries: true},
		},
		{
			name:     "Nova effort",
			modelID:  "amazon.nova-2-lite-v1:0",
			setting:  `thinking effort "low"`,
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortLow},
		},
		{
			name:     "Nova none",
			modelID:  "amazon.nova-2-lite-v1:0",
			setting:  `thinking effort "none"`,
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortNone},
		},
		{
			name:     "Nova summaries",
			modelID:  "amazon.nova-2-lite-v1:0",
			setting:  "thinking summaries",
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortDefault, Summaries: true},
		},
		{
			name:     "Claude budget-only",
			modelID:  "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			setting:  `thinking effort "high"`,
			thinking: model.ThinkingOptions{Effort: model.ThinkingEffortHigh},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			sent := errors.New("unexpected Bedrock request")
			client, err := model.NewClient(&provider{
				runtime: &errorRuntimeClient{
					converseErr:       sent,
					converseStreamErr: sent,
				},
				defaultModel: test.modelID,
			})
			require.NoError(t, err)
			req := forcedChoiceRequest(t, model.ToolChoiceModeAuto)
			req.Thinking = &test.thinking
			_, unaryErr := client.Complete(t.Context(), req)
			_, streamErr := client.Stream(t.Context(), req)
			for _, err := range []error{unaryErr, streamErr} {
				require.ErrorIs(t, err, model.ErrThinkingUnsupported)
				require.ErrorContains(t, err, test.modelID)
				require.ErrorContains(t, err, test.setting)
			}
		})
	}
}

// TestErgoConverseOmitsTemperature exercises both sources of sampling
// configuration and the profile forms that identify Ergo.
func TestErgoConverseOmitsTemperature(t *testing.T) {
	for _, test := range []struct {
		name, modelID   string
		option, request float32
		wantTemperature *float32
	}{
		{
			name:    "client temperature",
			modelID: "us.amazon.ergo-1.0",
			option:  0.25,
		},
		{
			name:    "request temperature",
			modelID: "global.amazon.ergo-1.0",
			option:  0.25,
			request: 0.5,
		},
		{
			name:    "system profile ARN",
			modelID: ergoInferenceProfileARN,
			option:  0.25,
		},
		{
			name:            "application profile ARN keeps caller temperature",
			modelID:         "arn:aws:bedrock:us-west-2:111122223333:application-inference-profile/k1c3lwu20lem",
			request:         0.5,
			wantTemperature: new(float32(0.5)),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &provider{defaultModel: test.modelID, temp: test.option}
			req := &model.Request{
				Temperature: test.request,
				MaxTokens:   8192,
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
			}
			parts, err := client.prepareRequest(req)
			require.NoError(t, err)

			input, err := client.buildConverseInput(parts, req)
			require.NoError(t, err)
			streamInput, err := client.buildConverseStreamInput(parts, req)
			require.NoError(t, err)
			require.NotNil(t, input.InferenceConfig)
			require.NotNil(t, input.InferenceConfig.MaxTokens)
			assert.EqualValues(t, req.MaxTokens, *input.InferenceConfig.MaxTokens)
			assert.Equal(t, test.wantTemperature, input.InferenceConfig.Temperature)
			assert.Equal(t, input.InferenceConfig, streamInput.InferenceConfig)
		})
	}
}

func TestFableAcceptsForcedToolChoice(t *testing.T) {
	cases := []struct {
		name       string
		toolChoice *model.ToolChoice
	}{
		{
			name:       "any",
			toolChoice: &model.ToolChoice{Mode: model.ToolChoiceModeAny},
		},
		{
			name: "specific tool",
			toolChoice: &model.ToolChoice{
				Mode: model.ToolChoiceModeTool,
				Name: "workflow.progress.complete",
			},
		},
		{
			name:       "auto",
			toolChoice: &model.ToolChoice{Mode: model.ToolChoiceModeAuto},
		},
		{
			name: "nil",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &provider{
				defaultModel: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
				highModel:    "us.anthropic.claude-fable-5",
				maxTok:       32,
			}

			req := &model.Request{
				ModelClass: model.ModelClassHighReasoning,
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "finish the task"}},
				}},
				Tools: []*model.ToolDefinition{{
					Name:        "workflow.progress.complete",
					Description: "complete the task",
					Input:       mustBedrockToolInput(t, rawjson.Message(`{"type":"object"}`)),
				}},
				ToolChoice: tc.toolChoice,
			}

			_, err := client.prepareRequest(req)
			require.NoError(t, err)
		})
	}
}

// Claude Opus 4.7 and later, as well as the Claude 5 generation (Fable), reject
// sampling parameters like temperature. The Bedrock adapter must omit
// temperature for those requests while preserving it for models that still
// support sampling controls.
func TestOpus47AndLaterOmitsTemperatureFromInferenceConfig(t *testing.T) {
	cases := []struct {
		name       string
		highModel  string
		modelClass model.ModelClass
		wantTemp   bool
	}{
		{
			name:       "default keeps temperature",
			highModel:  "us.anthropic.claude-opus-4-8",
			modelClass: model.ModelClassDefault,
			wantTemp:   true,
		},
		{
			name:       "high reasoning opus-4-8 omits temperature",
			highModel:  "us.anthropic.claude-opus-4-8",
			modelClass: model.ModelClassHighReasoning,
			wantTemp:   false,
		},
		{
			name:       "high reasoning fable-5 omits temperature",
			highModel:  "us.anthropic.claude-fable-5",
			modelClass: model.ModelClassHighReasoning,
			wantTemp:   false,
		},
		{
			name:       "small keeps temperature",
			highModel:  "us.anthropic.claude-opus-4-8",
			modelClass: model.ModelClassSmall,
			wantTemp:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &provider{
				defaultModel: "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
				highModel:    tc.highModel,
				smallModel:   "global.anthropic.claude-haiku-4-5-20251001-v1:0",
			}

			req := &model.Request{
				ModelClass:  tc.modelClass,
				Temperature: 0.2,
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
			}

			parts, err := client.prepareRequest(req)
			require.NoError(t, err)

			input, err := client.buildConverseInput(parts, req)
			require.NoError(t, err)
			if tc.wantTemp {
				require.NotNil(t, input.InferenceConfig)
				require.NotNil(t, input.InferenceConfig.Temperature)
				assert.InDelta(t, 0.2, *input.InferenceConfig.Temperature, 0.001)
				return
			}

			if input.InferenceConfig != nil {
				assert.Nil(t, input.InferenceConfig.Temperature)
			}
		})
	}
}

// TestSonnet5OmitsTemperatureOnBedrock is the regression test for the
// live-verified 400 that motivated the shared capability rule: Claude
// Sonnet 5 rejects any request carrying a non-default temperature
// ("temperature is deprecated for this model"), so the Bedrock adapter must
// never emit InferenceConfig.Temperature for it — while Sonnet 4.x keeps
// receiving the caller's value.
func TestSonnet5OmitsTemperatureOnBedrock(t *testing.T) {
	cases := []struct {
		name         string
		defaultModel string
		wantTemp     bool
	}{
		{"sonnet-5 in-region omits temperature", "anthropic.claude-sonnet-5", false},
		{"sonnet-5 us geo omits temperature", "us.anthropic.claude-sonnet-5", false},
		{"sonnet-5 global suffixed omits temperature", "global.anthropic.claude-sonnet-5-v1:0", false},
		{"sonnet-4-5 keeps temperature", "us.anthropic.claude-sonnet-4-5-20250929-v1:0", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &provider{defaultModel: tc.defaultModel}

			req := &model.Request{
				Temperature: 0.2,
				Messages: []*model.Message{{
					Role:  model.ConversationRoleUser,
					Parts: []model.Part{model.TextPart{Text: "hello"}},
				}},
			}

			parts, err := client.prepareRequest(req)
			require.NoError(t, err)

			input, err := client.buildConverseInput(parts, req)
			require.NoError(t, err)
			if tc.wantTemp {
				require.NotNil(t, input.InferenceConfig)
				require.NotNil(t, input.InferenceConfig.Temperature)
				assert.InDelta(t, 0.2, *input.InferenceConfig.Temperature, 0.001)
				return
			}
			if input.InferenceConfig != nil {
				assert.Nil(t, input.InferenceConfig.Temperature)
			}
		})
	}
}
