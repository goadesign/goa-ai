// These tests send native JSON Schema through the Messages and counting SDKs.
// A closed HTTP fixture returns typed JSON and AWS EventStream without network calls.
package bedrock

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream/eventstreamapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	anthropicprovider "goa.design/goa-ai/features/model/anthropic"
	"goa.design/goa-ai/runtime/agent/completion"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

type nativeStructuredResult struct {
	Answer string `json:"answer"`
}

func TestAnthropicBedrockNativeStructuredOutputSDK(t *testing.T) {
	t.Parallel()
	spec := completion.Spec[nativeStructuredResult]{
		Name:   "answer",
		Schema: rawjson.Message(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`),
		Codec: tools.JSONCodec[nativeStructuredResult]{
			ToJSON: func(value nativeStructuredResult) ([]byte, error) { return json.Marshal(value) },
			FromJSON: func(data []byte) (nativeStructuredResult, error) {
				var value nativeStructuredResult
				err := json.Unmarshal(data, &value)
				return value, err
			},
		},
	}
	for _, test := range []struct {
		modelID, foundation string
		class               model.ModelClass
	}{
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", "anthropic.claude-sonnet-4-5-20250929-v1:0", model.ModelClassDefault},
		{"global.anthropic.claude-opus-4-6-v1", "anthropic.claude-opus-4-6-v1", model.ModelClassSmall},
		{"global.anthropic.claude-sonnet-5", "anthropic.claude-sonnet-5", model.ModelClassDefault},
		{"us.anthropic.claude-opus-5", "anthropic.claude-opus-5", model.ModelClassHighReasoning},
	} {
		t.Run(test.modelID, func(t *testing.T) {
			t.Parallel()
			var bodies []map[string]json.RawMessage
			var paths []string
			events := nativeStructuredEvents(t, test.modelID)
			transport := searchHTTPTransport(func(request *http.Request) (*http.Response, error) {
				payload, err := io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(payload, &body); err != nil {
					return nil, err
				}
				bodies = append(bodies, body)
				paths = append(paths, request.URL.Path)
				contentType := "application/json"
				var content []byte
				switch {
				case request.URL.Host == "bedrock-mantle.us-east-1.api.aws" && request.URL.Path == "/anthropic/v1/messages/count_tokens":
					content = []byte(`{"input_tokens":17}`)
				case request.URL.Host == "bedrock-runtime.us-west-2.amazonaws.com" && request.URL.Path == "/model/"+test.modelID+"/invoke":
					content = fmt.Appendf(nil, `{"id":"msg_structured","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"{\"answer\":\"yes\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":17,"output_tokens":5}}`, test.modelID)
				case request.URL.Host == "bedrock-runtime.us-west-2.amazonaws.com" && request.URL.Path == "/model/"+test.modelID+"/invoke-with-response-stream":
					content = events
					contentType = "application/vnd.amazon.eventstream"
				default:
					return nil, fmt.Errorf("unexpected fixture destination %s", request.URL.Redacted())
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(bytes.NewReader(content)), Request: request}, nil
			})
			countSDK := sdk.NewClient(option.WithBaseURL("https://bedrock-mantle.us-east-1.api.aws/anthropic"), option.WithAPIKey("test"), option.WithHTTPClient(&http.Client{Transport: transport}), option.WithMaxRetries(0))
			counter, err := anthropicprovider.New(&countSDK.Messages, anthropicprovider.Options{DefaultModel: test.foundation, ToolExamplesInSchema: true})
			require.NoError(t, err)
			client, err := NewAnthropic(aws.Config{Region: "us-west-2", Credentials: testCredentialsProvider{}}, counter,
				AnthropicOptions{DefaultModel: test.modelID, HighModel: test.modelID, SmallModel: test.modelID, MaxTokens: 128},
				option.WithHTTPClient(&http.Client{Transport: transport}), option.WithMaxRetries(0))
			require.NoError(t, err)
			request := &model.Request{ModelClass: test.class,
				Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{model.TextPart{Text: "Return answer as yes."}}}},
			}
			countRequest := *request
			countRequest.StructuredOutput = &model.StructuredOutput{Name: string(spec.Name), Schema: spec.Schema}
			count, err := client.CountTokens(t.Context(), &countRequest)
			require.NoError(t, err)
			assert.Equal(t, 17, count.InputTokens)
			assert.True(t, count.Exact)
			assert.Equal(t, test.foundation, count.Model)
			assert.Equal(t, test.class, count.ModelClass)
			response, err := completion.Complete(t.Context(), client, request, spec)
			require.NoError(t, err)
			assert.Equal(t, nativeStructuredResult{Answer: "yes"}, response.Value)
			stream, err := completion.Stream(t.Context(), client, request, spec)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, stream.Close()) })
			completions := 0
			for {
				chunk, err := stream.Recv()
				if err == io.EOF { //nolint:errorlint // Only literal EOF completes the stream.
					break
				}
				require.NoError(t, err)
				if _, ok := chunk.(model.CompletionChunk); ok {
					completions++
				}
			}
			value, ready := stream.Value()
			require.True(t, ready)
			assert.Equal(t, nativeStructuredResult{Answer: "yes"}, value)
			assert.Equal(t, 1, completions)
			require.Len(t, bodies, 3, "counting and each inference method send one request")
			assert.JSONEq(t, fmt.Sprintf("%q", test.foundation), string(bodies[0]["model"]))
			assert.True(t, strings.HasSuffix(paths[1], "/invoke"))
			assert.True(t, strings.HasSuffix(paths[2], "/invoke-with-response-stream"))
			for _, body := range bodies {
				var output struct {
					Format struct {
						Type   string          `json:"type"`
						Schema json.RawMessage `json:"schema"`
					} `json:"format"`
				}
				require.NoError(t, json.Unmarshal(body["output_config"], &output))
				assert.Equal(t, "json_schema", output.Format.Type)
				assert.JSONEq(t, string(spec.Schema), string(output.Format.Schema))
				assert.NotContains(t, body, "tools")
				assert.NotContains(t, body, "tool_choice")
			}
			assert.Nil(t, request.StructuredOutput, "typed completion preparation preserves the caller's request")
		})
	}
}

// nativeStructuredEvents encodes one text result using Bedrock's actual stream framing.
func nativeStructuredEvents(t *testing.T, modelID string) []byte {
	t.Helper()
	events := []string{
		fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_structured","type":"message","role":"assistant","content":[],"model":%q,"stop_reason":null,"usage":{"input_tokens":17,"output_tokens":0}}}`, modelID),
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"answer\":\"yes\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		`{"type":"message_stop"}`,
	}
	var wire bytes.Buffer
	for _, event := range events {
		payload, err := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString([]byte(event))})
		require.NoError(t, err)
		message := eventstream.Message{Payload: payload}
		message.Headers.Set(eventstreamapi.MessageTypeHeader, eventstream.StringValue(eventstreamapi.EventMessageType))
		message.Headers.Set(eventstreamapi.EventTypeHeader, eventstream.StringValue("chunk"))
		require.NoError(t, eventstream.NewEncoder().Encode(&wire, message))
	}
	return wire.Bytes()
}
