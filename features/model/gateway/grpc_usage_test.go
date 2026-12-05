package gateway

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"goa.design/goa-ai/features/model/middleware"
	"goa.design/goa-ai/features/model/vertex"
	"goa.design/goa-ai/runtime/agent/model"
)

// vertexCacheUsageClient sends one unary SDK response without a measured total.
type vertexCacheUsageClient struct {
	vertex.GenerativeClient
	response *genai.GenerateContentResponse
}

func (c vertexCacheUsageClient) GenerateContent(
	context.Context,
	string,
	[]*genai.Content,
	*genai.GenerateContentConfig,
) (*genai.GenerateContentResponse, error) {
	return c.response, nil
}

// TestGRPCLimiterUsesProviderLoadBeforeBilling verifies that both middleware
// placements settle from raw usage while client calls report billed usage.
func TestGRPCLimiterUsesProviderLoadBeforeBilling(t *testing.T) {
	providerUsage := model.TokenUsage{
		InputTokens:        10_000,
		OutputTokens:       10_000,
		CacheReadTokens:    630_000,
		ReasoningTokens:    3_000,
		UnclassifiedTokens: 17,
		TotalTokens:        20_000,
	}
	billed := providerUsage
	billed.TotalTokens = 650_000 + 17
	answer := model.Message{
		Role:  model.ConversationRoleAssistant,
		Parts: []model.Part{model.TextPart{Text: "ok"}},
	}
	for _, placement := range []string{"server", "client"} {
		for _, outcome := range []string{"complete", "stream", "retained failure", "incomplete failure", "omitted total cache hit"} {
			t.Run(placement+"/"+outcome, func(t *testing.T) {
				response := &model.Response{
					Content: []model.Message{answer}, Usage: providerUsage,
					UsageReported: true, StopReason: "end_turn",
				}
				req := &model.Request{
					Model: "claude", MaxTokens: 20_000,
					Messages: []*model.Message{{
						Role:  model.ConversationRoleUser,
						Parts: []model.Part{model.TextPart{Text: "Ping"}},
					}},
				}
				contract, err := model.NewRequestContract(req)
				require.NoError(t, err)
				var terminalErr error
				switch outcome {
				case "retained failure":
					terminalErr = contract.RejectProviderOutput(
						model.OutputValidationResponseShape, &providerUsage, errors.New("invalid provider output"),
					)
				case "incomplete failure":
					terminalErr = model.RetainIncompleteUsage(errors.New("provider disconnected"), providerUsage)
				}

				onComplete := func(context.Context, *model.Request) (*model.Response, error) {
					return response, nil
				}
				want := billed
				if outcome == "omitted total cache hit" {
					req.Model = "gemini-3-flash-preview"
					want.Model = req.Model
					want.UnclassifiedTokens = 0
					want.TotalTokens = 650_000
					rawVertex, err := vertex.NewProvider(vertexCacheUsageClient{
						response: &genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content:      &genai.Content{Parts: []*genai.Part{{Text: "ok"}}},
								FinishReason: genai.FinishReasonStop,
							}},
							UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
								PromptTokenCount:        640_000,
								CachedContentTokenCount: 630_000,
								CandidatesTokenCount:    7_000,
								ThoughtsTokenCount:      3_000,
							},
						},
					}, vertex.Options{DefaultModel: req.Model})
					require.NoError(t, err)
					onComplete = rawVertex.Complete
				}

				var provider model.Provider = &grpcCaptureProvider{
					onComplete: onComplete,
					onStream: func(context.Context, *model.Request) (model.Streamer, error) {
						stream := &stubStreamer{chunks: []model.Chunk{
							model.UsageChunk{Usage: providerUsage},
						}, recvErr: terminalErr}
						if terminalErr == nil {
							stream.chunks = append(stream.chunks,
								model.TextChunk{Message: answer}, model.StopChunk{Reason: "end_turn"})
							stream.response = response
							stream.recvErr = io.EOF
						}
						return stream, nil
					},
					onCount: func(_ context.Context, req *model.Request) (model.TokenCount, error) {
						if req.MaxTokens == 1 {
							return model.TokenCount{InputTokens: 399_999}, nil
						}
						return model.TokenCount{InputTokens: 580_000}, nil
					},
				}
				limiter, err := middleware.NewUsageReconciledAdaptiveRateLimiter(
					t.Context(), nil, "", 1_000_000, 1_000_000,
				)
				require.NoError(t, err)
				if placement == "server" {
					provider, err = limiter.WrapProvider(provider)
					require.NoError(t, err)
				}
				server, err := NewServer(WithProvider(provider))
				require.NoError(t, err)
				client, err := NewGRPCClient(startBufconnGRPCGateway(t, server))
				require.NoError(t, err)
				if placement == "client" {
					client, err = limiter.Middleware()(client)
					require.NoError(t, err)
				}

				if outcome == "complete" || outcome == "omitted total cache hit" {
					got, err := client.Complete(t.Context(), req)
					require.NoError(t, err)
					assert.Equal(t, want, got.Usage)
				} else {
					stream, err := client.Stream(t.Context(), req)
					require.NoError(t, err)
					chunk, err := stream.Recv()
					require.NoError(t, err)
					assert.Equal(t, model.UsageChunk{Usage: billed}, chunk)
					for err == nil {
						_, err = stream.Recv()
					}
					if terminalErr == nil {
						require.ErrorIs(t, err, io.EOF)
						assert.Equal(t, billed, stream.Response().Usage)
					} else {
						assert.Equal(t, &billed, model.UsageFromError(err))
						assert.Equal(t, outcome == "incomplete failure", model.UsageIncompleteFromError(err))
					}
					require.NoError(t, stream.Close())
				}

				// The first call reserves 600,000 tokens. Raw completion
				// refunds all but 20,000. Raw partial evidence leaves the
				// reservation in place. Charging the billed 650,000 would
				// leave only 350,000, delaying the next 400,000 reservation.
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				_, err = client.Complete(ctx, &model.Request{Model: req.Model, Messages: req.Messages, MaxTokens: 1})
				if outcome == "omitted total cache hit" {
					// Without a total the old Vertex admission estimate counted
					// the cache-inclusive prompt. The next call still waits.
					require.ErrorIs(t, err, context.DeadlineExceeded)
					return
				}
				require.NoError(t, err)
			})
		}
	}
}
