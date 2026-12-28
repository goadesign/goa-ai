package openai

// These tests run native document inputs through the official SDK and model
// validator with local HTTP responses; they do not establish provider access.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goa.design/goa-ai/runtime/agent/model"
)

func TestBedrockResponsesS3PDF(t *testing.T) {
	t.Parallel()
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewGray(image.Rect(0, 0, 1, 1))))
	for _, strict := range []bool{false, true} {
		for _, test := range []struct{ name, filename, uri string }{
			{"drawing", "drawing.pdf", "s3://bucket/folder/drawing%20set.pdf"},
			{"drawing.pdf", "drawing.pdf", "s3://bucket/folder/drawing%20set.pdf"},
			{"drawing.v2.pdf", "drawing.v2.pdf", "s3://bucket/object-without-extension"},
		} {
			for _, operation := range []string{"count", "complete", "stream"} {
				t.Run(test.name+"/"+map[bool]string{false: "complete schemas", true: "strict schemas"}[strict]+"/"+operation, func(t *testing.T) {
					t.Parallel()
					var calls atomic.Int32
					client := newBedrockDocumentClient(t, strict, bedrockRoundTripFunc(func(request *http.Request) (*http.Response, error) {
						calls.Add(1)
						assert.Equal(t, "/openai/v1/responses", request.URL.Path)
						body, err := io.ReadAll(request.Body)
						if err != nil {
							return nil, err
						}
						assertBedrockPDFInput(t, body, test.uri, test.filename, picture.Bytes())
						return replayTestResponse(replayTestAnswer, operation == "stream"), nil
					}))
					request := &model.Request{
						ModelClass: model.ModelClassDefault,
						Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{
							model.TextPart{Text: "first"},
							model.DocumentPart{Name: test.name, Format: model.DocumentFormatPDF, URI: test.uri},
							model.ImagePart{Format: model.ImageFormatPNG, Bytes: picture.Bytes()},
							model.TextPart{Text: "last"},
						}}},
					}
					before, err := json.Marshal(request)
					require.NoError(t, err)
					if operation == "count" {
						count, err := client.CountTokens(t.Context(), request)
						require.NoError(t, err)
						assert.False(t, count.Exact)
						assert.Positive(t, count.InputTokens)
						// Each extra 300 ASCII bytes adds 100 estimated tokens.
						// Check both fields so a positive count cannot hide a lost reference.
						for _, field := range []string{"uri", "filename"} {
							messages, err := model.CloneMessages(request.Messages)
							require.NoError(t, err)
							part := messages[0].Parts[1].(model.DocumentPart)
							if field == "uri" {
								part.URI += strings.Repeat("x", 300)
							} else {
								part.Name = strings.Repeat("x", 300) + part.Name
							}
							messages[0].Parts[1] = part
							larger := *request
							larger.Messages = messages
							changed, err := client.CountTokens(t.Context(), &larger)
							require.NoError(t, err)
							assert.Equal(t, count.InputTokens+100, changed.InputTokens, field)
						}
						assert.Zero(t, calls.Load())
					} else {
						response, err := completeReplayTest(t, client, request, operation == "stream")
						require.NoError(t, err)
						require.NotNil(t, response)
						assert.EqualValues(t, 1, calls.Load())
					}
					after, err := json.Marshal(request)
					require.NoError(t, err)
					assert.Equal(t, before, after)
				})
			}
		}
	}
}

func TestBedrockResponsesRejectsInvalidS3PDFs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*model.DocumentPart)
		want   string
	}{
		{"format", func(p *model.DocumentPart) { p.Format = model.DocumentFormatTXT }, "openai: S3 document inputs require PDF format"},
		{"missing format", func(p *model.DocumentPart) { p.Format = "" }, "openai: S3 document inputs require PDF format"},
		{"extension", func(p *model.DocumentPart) { p.Name = "drawing.txt" }, "openai: S3 PDF filename must end in .pdf"},
		{"version as extension", func(p *model.DocumentPart) { p.Name = "drawing.v2" }, "openai: S3 PDF filename must end in .pdf"},
		{"missing bucket", func(p *model.DocumentPart) { p.URI = "s3:///drawing.pdf" }, "openai: S3 document uri requires a bucket and object key"},
		{"missing key", func(p *model.DocumentPart) { p.URI = "s3://bucket/" }, "openai: S3 document uri requires a bucket and object key"},
		{"opaque", func(p *model.DocumentPart) { p.URI = "s3:bucket/drawing.pdf" }, "openai: S3 document uri requires a bucket and object key"},
		{"credentials", func(p *model.DocumentPart) { p.URI = "s3://user:private-marker@bucket/drawing.pdf" }, "openai: S3 document uri cannot include credentials, a port, a query or a fragment"},
		{"port", func(p *model.DocumentPart) { p.URI = "s3://bucket:443/drawing.pdf" }, "openai: S3 document uri cannot include credentials, a port, a query or a fragment"},
		{"query", func(p *model.DocumentPart) { p.URI = "s3://bucket/drawing.pdf?versionId=private-marker" }, "openai: S3 document uri cannot include credentials, a port, a query or a fragment"},
		{"empty query", func(p *model.DocumentPart) { p.URI = "s3://bucket/drawing.pdf?" }, "openai: S3 document uri cannot include credentials, a port, a query or a fragment"},
		{"fragment", func(p *model.DocumentPart) { p.URI = "s3://bucket/drawing.pdf#private-marker" }, "openai: S3 document uri cannot include credentials, a port, a query or a fragment"},
		{"empty fragment", func(p *model.DocumentPart) { p.URI = "s3://bucket/drawing.pdf#" }, "openai: S3 document uri cannot include credentials, a port, a query or a fragment"},
		{"foreign scheme", func(p *model.DocumentPart) { p.URI = "gs://bucket/drawing.pdf" }, "openai: document uri scheme is not supported"},
		{"invalid uri", func(p *model.DocumentPart) { p.URI = "s3://bucket:private-marker/drawing.pdf" }, "openai: invalid document uri"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			client := newBedrockDocumentClient(t, false, bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("invalid input must not reach HTTP")
			}))
			part := model.DocumentPart{Name: "drawing", Format: model.DocumentFormatPDF, URI: "s3://bucket/drawing.pdf"}
			test.change(&part)
			request := &model.Request{ModelClass: model.ModelClassDefault, Messages: []*model.Message{{
				Role: model.ConversationRoleUser,
				Parts: []model.Part{
					model.DocumentPart{Name: "first", Format: model.DocumentFormatPDF, URI: "s3://bucket/first.pdf"},
					part,
				},
			}}}
			for _, operation := range []string{"count", "complete", "stream"} {
				t.Run(operation, func(t *testing.T) {
					var err error
					if operation == "count" {
						_, err = client.CountTokens(t.Context(), request)
					} else {
						_, err = completeReplayTest(t, client, request, operation == "stream")
					}
					require.EqualError(t, err, test.want)
					assert.NotContains(t, err.Error(), "private-marker")
				})
			}
			assert.Zero(t, calls.Load())
		})
	}
}

func TestResponsesDocumentInputsPreserveExistingForms(t *testing.T) {
	for _, bedrock := range []bool{false, true} {
		for _, part := range []model.DocumentPart{
			{Name: "document", Format: model.DocumentFormatPDF, URI: "https://example.invalid/document.pdf"},
			{Name: "document", Format: model.DocumentFormatPDF, URI: "http://example.invalid/document.pdf"},
			{Name: "document", Format: model.DocumentFormatPDF, URI: "data:application/pdf;base64,AQI="},
			{Name: "document", Format: model.DocumentFormatPDF, Bytes: []byte{1, 2}},
			{Name: "document", Format: model.DocumentFormatTXT, Text: "exact text"},
			{Name: "document", Format: model.DocumentFormatTXT, Chunks: []string{"first", "second"}},
		} {
			for _, streaming := range []bool{false, true} {
				client := newReplayTestClient(t, bedrock, Options{}, bedrockRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					var body struct {
						Input []struct {
							Content []struct {
								FileURL  string `json:"file_url"`
								FileData string `json:"file_data"`
								Filename string `json:"filename"`
							} `json:"content"`
						} `json:"input"`
					}
					require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
					require.Len(t, body.Input, 1)
					require.Len(t, body.Input[0].Content, 1)
					file := body.Input[0].Content[0]
					assert.Equal(t, part.URI, file.FileURL)
					assert.Equal(t, documentFilename(part), file.Filename)
					if part.URI == "" {
						data, err := documentBytes(part)
						require.NoError(t, err)
						assert.Equal(t, base64.StdEncoding.EncodeToString(data), file.FileData)
					}
					return replayTestResponse(replayTestAnswer, streaming), nil
				}))
				_, err := completeReplayTest(t, client, &model.Request{Messages: []*model.Message{{
					Role: model.ConversationRoleUser, Parts: []model.Part{part},
				}}}, streaming)
				require.NoError(t, err)
			}
		}
	}
}

func TestResponsesDocumentURIErrorsExcludeSource(t *testing.T) {
	for _, bedrock := range []bool{false, true} {
		client := newReplayTestClient(t, bedrock, Options{}, bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("invalid input must not reach HTTP")
		}))
		for _, address := range []string{"https://bucket:private-marker/document.pdf", "https://private-marker/%zz"} {
			request := &model.Request{Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{
				model.DocumentPart{Name: "document", Format: model.DocumentFormatPDF, URI: address},
			}}}}
			for _, streaming := range []bool{false, true} {
				_, err := completeReplayTest(t, client, request, streaming)
				require.EqualError(t, err, "openai: invalid document uri")
				for cause := err; cause != nil; cause = errors.Unwrap(cause) {
					assert.NotContains(t, cause.Error(), "private-marker")
					encoded, err := json.Marshal(cause)
					require.NoError(t, err)
					assert.NotContains(t, string(encoded), "private-marker")
				}
			}
		}
	}
}

func TestDirectResponsesRejectsS3PDF(t *testing.T) {
	client := newReplayTestClient(t, false, Options{}, bedrockRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("S3 input must not reach direct OpenAI")
	}))
	request := &model.Request{Messages: []*model.Message{{Role: model.ConversationRoleUser, Parts: []model.Part{
		model.DocumentPart{Name: "document", Format: model.DocumentFormatPDF, URI: "s3://bucket/document.pdf"},
	}}}}
	for _, streaming := range []bool{false, true} {
		_, err := completeReplayTest(t, client, request, streaming)
		require.EqualError(t, err, "openai: S3 document inputs require Bedrock Responses")
	}
	_, err := client.CountTokens(t.Context(), request)
	require.ErrorIs(t, err, model.ErrTokenCountingUnsupported)
}

func newBedrockDocumentClient(t *testing.T, strict bool, transport http.RoundTripper) model.Client {
	t.Helper()
	create := NewBedrockProvider
	if strict {
		create = NewBedrockStrictProvider
	}
	raw, err := create(t.Context(), "us-west-2", credentials.NewStaticCredentialsProvider("test", "test", "test"),
		Options{DefaultModel: bedrockTestModel}, option.WithMaxRetries(0), option.WithHTTPClient(&http.Client{Transport: transport}))
	require.NoError(t, err)
	client, err := model.NewClient(raw)
	require.NoError(t, err)
	return client
}

func assertBedrockPDFInput(t *testing.T, body []byte, uri, filename string, imageBytes []byte) {
	t.Helper()
	var wire struct {
		Store bool `json:"store"`
		Input []struct {
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				FileURL  string `json:"file_url"`
				Filename string `json:"filename"`
				ImageURL string `json:"image_url"`
			} `json:"content"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal(body, &wire))
	assert.False(t, wire.Store)
	require.Len(t, wire.Input, 1)
	parts := wire.Input[0].Content
	require.Len(t, parts, 4)
	assert.Equal(t, "first", parts[0].Text)
	assert.Equal(t, "input_file", parts[1].Type)
	assert.Equal(t, uri, parts[1].FileURL)
	assert.Equal(t, filename, parts[1].Filename)
	assert.Equal(t, "input_image", parts[2].Type)
	assert.Equal(t, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(imageBytes), parts[2].ImageURL)
	assert.Equal(t, "last", parts[3].Text)
	assert.NotContains(t, string(body), "file_data")
}
