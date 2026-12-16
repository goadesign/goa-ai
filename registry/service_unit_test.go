package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientspulse "goa.design/goa-ai/features/stream/pulse/clients/pulse"
	mockpulse "goa.design/goa-ai/features/stream/pulse/clients/pulse/mocks"
	"goa.design/goa-ai/internal/tooloperation"
	genregistrypb "goa.design/goa-ai/registry/gen/grpc/registry/pb"
	genregistryserver "goa.design/goa-ai/registry/gen/grpc/registry/server"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/mcp"
	"goa.design/goa-ai/runtime/toolregistry"
	toolcontract "goa.design/goa-ai/runtime/toolregistry/contract"
	goa "goa.design/goa/v3/pkg"
	streamopts "goa.design/pulse/streaming/options"
)

const (
	testActiveRegistrationToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	generatedValidationToolset  = "test.toolset"
)

type (
	// recordingCallAdmissions captures the provider token selected by CallTool.
	recordingCallAdmissions struct {
		registrationToken string
		attached          *callAdmission
		initializations   int
	}

	// unitStreamManager records admitted publication without Redis.
	unitStreamManager struct {
		message       toolregistry.ToolCallMessage
		publishErrors []error
		publications  int
	}

	// unitHealthTracker reports healthy provider routing without background work.
	unitHealthTracker struct{}

	// admissionHealthTracker returns one exact health result to CheckAdmission.
	admissionHealthTracker struct {
		token  string
		health ToolsetHealth
		err    error
	}
)

func TestGeneratedCallToolRejectsMissingWireProtocolVersion(t *testing.T) {
	t.Parallel()

	toolset := generatedValidationToolset
	tool := "test.toolset.lookup"
	runID := "run-1"
	sessionID := "session-1"
	toolCallID := "call-1"
	wireProtocolVersion := int32(toolregistry.WireProtocolVersion)
	request := &genregistrypb.CallToolRequest{
		Toolset:     &toolset,
		Tool:        &tool,
		PayloadJson: []byte(`{}`),
		Meta: &genregistrypb.ToolCallMeta{
			RunId:      &runID,
			SessionId:  &sessionID,
			ToolCallId: &toolCallID,
		},
	}
	require.Error(t, genregistryserver.ValidateCallToolRequest(request))

	request.WireProtocolVersion = &wireProtocolVersion
	require.NoError(t, genregistryserver.ValidateCallToolRequest(request))
}

func TestGeneratedRetryToolRequiresAdmissionFence(t *testing.T) {
	t.Parallel()

	toolset := generatedValidationToolset
	tool := "test.toolset.lookup"
	runID := "run-1"
	sessionID := "session-1"
	toolCallID := "call-1"
	wireProtocolVersion := int32(toolregistry.WireProtocolVersion)
	expectedRegistrationToken := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	request := &genregistrypb.RetryToolRequest{
		Toolset:             &toolset,
		Tool:                &tool,
		PayloadJson:         []byte(`{}`),
		WireProtocolVersion: &wireProtocolVersion,
		Meta: &genregistrypb.ToolCallMeta{
			RunId:      &runID,
			SessionId:  &sessionID,
			ToolCallId: &toolCallID,
		},
	}
	require.Error(t, genregistryserver.ValidateRetryToolRequest(request))

	request.ExpectedRegistrationToken = &expectedRegistrationToken
	require.NoError(t, genregistryserver.ValidateRetryToolRequest(request))
}

// registerPayloadWithSchemaFingerprint adds the generated identity that the
// production provider sends with the exact schemas in payload.
func registerPayloadWithSchemaFingerprint(payload *genregistry.RegisterPayload) *genregistry.RegisterPayload {
	payload.SchemaFingerprint = schemaFingerprintForTest(&genregistry.Toolset{
		Name:        payload.Name,
		Description: payload.Description,
		Version:     payload.Version,
		Tags:        payload.Tags,
		Tools:       payload.Tools,
	})
	return payload
}

// schemaFingerprintForTest builds identities for known valid test declarations.
// A malformed declaration is a test construction error, not a valid fingerprint.
func schemaFingerprintForTest(toolset *genregistry.Toolset) string {
	fingerprint, err := toolcontract.Fingerprint(toolset)
	if err != nil {
		panic(err)
	}
	return fingerprint
}

// validRegisterPayloadForSchemaAdmission returns one fully bound registration
// payload for service boundary tests.
func validRegisterPayloadForSchemaAdmission(name string) *genregistry.RegisterPayload {
	description := "schema admission test toolset"
	version := genregistry.SemVer("1.0.0")
	return registerPayloadWithSchemaFingerprint(&genregistry.RegisterPayload{
		Name:                  name,
		Description:           &description,
		Version:               &version,
		Tags:                  []string{"schema"},
		ProviderID:            name + "/provider-a",
		ProviderIncarnationID: testIncarnationA,
		AdmissionRevision:     testAdmissionRevisionA,
		WireProtocolVersion:   toolregistry.WireProtocolVersion,
		Tools: []*genregistry.ToolSchema{{
			Name:                   "lookup",
			PayloadSchema:          []byte(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
			ExecutionPayloadSchema: []byte(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
			ResultSchema:           []byte(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]}`),
		}},
	})
}

func TestGeneratedCheckAdmissionRequiresExpectedToken(t *testing.T) {
	t.Parallel()

	name := generatedValidationToolset
	expectedRegistrationToken := testActiveRegistrationToken
	request := &genregistrypb.CheckAdmissionRequest{
		Name: &name,
	}
	require.Error(t, genregistryserver.ValidateCheckAdmissionRequest(request))

	request.ExpectedRegistrationToken = &expectedRegistrationToken
	require.NoError(t, genregistryserver.ValidateCheckAdmissionRequest(request))
}

func TestRegisterRejectsSchemaIdentityDriftBeforeCreatingStream(t *testing.T) {
	t.Parallel()

	payload := validRegisterPayloadForSchemaAdmission("test.toolset")
	payload.SchemaFingerprint = testStaleToken
	_, err := (&Service{validator: newSchemaValidator()}).Register(t.Context(), payload)

	require.Error(t, err)
	var serviceErr *goa.ServiceError
	require.ErrorAs(t, err, &serviceErr)
	assert.Equal(t, "validation_error", serviceErr.Name)
	require.ErrorContains(t, err, "schema fingerprint does not match")
}

func TestRegisterRejectsDuplicateToolNamesBeforeCreatingStream(t *testing.T) {
	t.Parallel()

	payload := validRegisterPayloadForSchemaAdmission("test.toolset")
	duplicate := *payload.Tools[0]
	payload.Tools = append(payload.Tools, &duplicate)
	payload.SchemaFingerprint = testActiveRegistrationToken
	_, err := (&Service{validator: newSchemaValidator()}).Register(t.Context(), payload)

	require.Error(t, err)
	var serviceErr *goa.ServiceError
	require.ErrorAs(t, err, &serviceErr)
	assert.Equal(t, "validation_error", serviceErr.Name)
	require.ErrorContains(t, err, "duplicate tool schema name")
}

func TestCallToolRejectsMismatchedWireProtocolBeforeDependencies(t *testing.T) {
	t.Parallel()

	for _, version := range []int{0, toolregistry.WireProtocolVersion + 1} {
		_, err := (&Service{}).CallTool(context.Background(), &genregistry.CallToolPayload{
			WireProtocolVersion: version,
		})
		require.Error(t, err)

		var serviceErr *goa.ServiceError
		require.ErrorAs(t, err, &serviceErr)
		assert.Equal(t, "validation_error", serviceErr.Name)
	}
}

func TestRetryToolRejectsMismatchedWireProtocolBeforeDependencies(t *testing.T) {
	t.Parallel()

	for _, version := range []int{0, toolregistry.WireProtocolVersion + 1} {
		_, err := (&Service{}).RetryTool(context.Background(), &genregistry.RetryToolPayload{
			WireProtocolVersion: version,
		})
		require.Error(t, err)

		var serviceErr *goa.ServiceError
		require.ErrorAs(t, err, &serviceErr)
		assert.Equal(t, "validation_error", serviceErr.Name)
	}
}

func TestCheckAdmissionReportsExpectedTokenHealth(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	tests := []struct {
		name          string
		toolset       string
		expectedToken string
		activeToken   string
		health        ToolsetHealth
		healthErr     error
		ready         bool
	}{
		{
			name:          "expected token is healthy",
			toolset:       "test.toolset",
			expectedToken: testActiveRegistrationToken,
			activeToken:   testActiveRegistrationToken,
			health:        ToolsetHealth{Healthy: true},
			ready:         true,
		},
		{
			name:          "different token remains not ready",
			toolset:       "test.toolset",
			expectedToken: testStaleToken,
			activeToken:   testActiveRegistrationToken,
			health:        ToolsetHealth{Healthy: true},
		},
		{
			name:          "expected token without healthy routing remains not ready",
			toolset:       "test.toolset",
			expectedToken: testActiveRegistrationToken,
			activeToken:   testActiveRegistrationToken,
		},
		{
			name:          "missing admission is an expected not-ready result",
			toolset:       "missing.toolset",
			expectedToken: testActiveRegistrationToken,
			healthErr:     errToolsetNotFound,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			svc := &Service{
				healthTracker: admissionHealthTracker{
					token:  test.activeToken,
					health: test.health,
					err:    test.healthErr,
				},
			}
			status, err := svc.CheckAdmission(ctx, &genregistry.CheckAdmissionPayload{
				Name:                      test.toolset,
				ExpectedRegistrationToken: test.expectedToken,
			})
			require.NoError(t, err)
			assert.Equal(t, test.ready, status.Ready)
		})
	}
}

func TestCheckAdmissionReturnsOneCatalogSnapshotDuringReplacement(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Date(2026, time.August, 28, 19, 0, 0, 0, time.UTC)
	clock := newTestTimeSource(now)
	activeMap := newTestCatalogMap(clock)
	activeCatalog := newToolsetCatalog(activeMap, clock)
	active, err := activeCatalog.Register(
		ctx,
		testCatalogDefinition(t, testCatalogToolset("test.toolset", "active", nil)),
		testAdmissionRevisionA,
		"provider-a",
		testIncarnationA,
		time.Hour,
	)
	require.NoError(t, err)

	replacementMap := newTestCatalogMap(clock)
	replacementCatalog := newToolsetCatalog(replacementMap, clock)
	replacement, err := replacementCatalog.Register(
		ctx,
		testCatalogDefinition(t, testCatalogToolset("test.toolset", "replacement", nil)),
		testAdmissionRevisionB,
		"provider-b",
		testIncarnationB,
		time.Hour,
	)
	require.NoError(t, err)
	_, err = replacementCatalog.Register(
		ctx,
		testCatalogDefinition(t, testCatalogToolset("test.toolset", "replacement", nil)),
		testAdmissionRevisionB,
		"provider-c",
		testIncarnationA,
		time.Hour,
	)
	require.NoError(t, err)
	err = replacementCatalog.RecordPong(
		ctx,
		"test.toolset",
		"provider-b",
		testIncarnationB,
		replacement.RegistrationToken,
		replacement.HealthEpoch,
	)
	require.NoError(t, err)
	key := toolsetCatalogKey("test.toolset")
	replacementRaw, exists := replacementMap.Get(key)
	require.True(t, exists)

	var replaceOnce sync.Once
	activeMap.afterExactRead = func(gotKey string) {
		if gotKey != key {
			return
		}
		replaceOnce.Do(func() {
			activeMap.mu.Lock()
			activeMap.content[key] = replacementRaw
			activeMap.mu.Unlock()
		})
	}
	tracker := &healthTracker{
		catalog:            activeCatalog,
		stalenessThreshold: time.Minute,
	}
	svc := &Service{healthTracker: tracker}

	status, err := svc.CheckAdmission(ctx, &genregistry.CheckAdmissionPayload{
		Name:                      "test.toolset",
		ExpectedRegistrationToken: active.RegistrationToken,
	})
	require.NoError(t, err)
	assert.False(t, status.Ready)

	current, err := tracker.Health(ctx, "test.toolset", replacement.RegistrationToken)
	require.NoError(t, err)
	assert.Equal(t, 2, current.ProviderCount)
	assert.True(t, current.LastPong.Equal(now))
	assert.True(t, current.Healthy)
}

func TestCheckAdmissionClassifiesHealthReadFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		healthErr        error
		serviceErrorName string
	}{
		{name: "cancellation", healthErr: context.Canceled},
		{name: "deadline", healthErr: context.DeadlineExceeded},
		{
			name:             "storage failure",
			healthErr:        errors.New("health store unavailable"),
			serviceErrorName: "service_unavailable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			svc := &Service{
				healthTracker: admissionHealthTracker{err: test.healthErr},
			}
			_, err := svc.CheckAdmission(t.Context(), &genregistry.CheckAdmissionPayload{
				Name:                      "test.toolset",
				ExpectedRegistrationToken: testActiveRegistrationToken,
			})
			if test.serviceErrorName == "" {
				require.ErrorIs(t, err, test.healthErr)
				return
			}
			var serviceErr *goa.ServiceError
			require.ErrorAs(t, err, &serviceErr)
			assert.Equal(t, test.serviceErrorName, serviceErr.Name)
		})
	}
}

func TestCallToolEnsuresAdmissionWithActiveRegistrationToken(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	catalog := newToolsetCatalog(
		newTestCatalogMap(),
		newTestTimeSource(time.Unix(1_700_000_000, 0)),
	)
	toolset := &genregistry.Toolset{
		Name: "test.toolset",
		Tools: []*genregistry.ToolSchema{{
			Name:                   "lookup",
			PayloadSchema:          []byte(`{"type":"object","additionalProperties":false}`),
			ExecutionPayloadSchema: []byte(`{"type":"object","additionalProperties":false,"properties":{"query":{"type":"string"},"cursor":{"type":"string"}},"required":["query","cursor"]}`),
			ResultSchema:           []byte(`{"type":"object"}`),
		}},
	}
	runtimePayload := []byte(`{"query":"status","cursor":"next-page"}`)
	modelSchema, err := newSchemaValidator().compiledSchema(toolset.Tools[0].PayloadSchema)
	require.NoError(t, err)
	require.Error(t, validatePayload(modelSchema, runtimePayload))
	registration, err := catalog.Register(
		ctx,
		testCatalogDefinition(t, toolset),
		testAdmissionRevisionA,
		"provider-a",
		testIncarnationA,
		time.Hour,
	)
	require.NoError(t, err)

	resultStream := mockpulse.NewStream(t)
	resultStream.SetAdd(func(context.Context, string, []byte) (string, error) {
		return "1-0", nil
	})
	streamOpened := false
	resultStream.SetOpen(func(context.Context) error {
		streamOpened = true
		return nil
	})
	pulseClient := mockpulse.NewClient(t)
	pulseClient.SetStream(func(string, ...streamopts.Stream) (clientspulse.Stream, error) {
		return resultStream, nil
	})
	oldToken := strings.Repeat("b", 64)
	admissions := &recordingCallAdmissions{attached: &callAdmission{
		executionDeadline: time.Now().Add(toolregistry.MaxToolCallWait),
		registrationToken: oldToken,
	}}
	streams := &unitStreamManager{publishErrors: []error{errRoutingUnavailable}}
	svc := &Service{
		catalog:               catalog,
		validator:             newSchemaValidator(),
		streamManager:         streams,
		healthTracker:         unitHealthTracker{},
		callAdmissions:        admissions,
		pulseClient:           pulseClient,
		executionTimeout:      toolregistry.MaxToolCallWait,
		resultStreamTTL:       toolregistry.DefaultResultStreamTTL,
		providerLeaseDuration: DefaultProviderLeaseDuration,
	}

	_, err = svc.CallTool(ctx, &genregistry.CallToolPayload{
		Toolset:             toolset.Name,
		Tool:                "lookup",
		PayloadJSON:         []byte(`{"query":"status"}`),
		WireProtocolVersion: toolregistry.WireProtocolVersion,
		Meta: &genregistry.ToolCallMeta{
			RunID:      "run-1",
			SessionID:  new("session-1"),
			ToolCallID: "call-1",
		},
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "cursor")
	assert.False(t, streamOpened)
	assert.Zero(t, streams.publications)
	assert.Zero(t, admissions.initializations)

	result, err := svc.CallTool(ctx, &genregistry.CallToolPayload{
		Toolset:             toolset.Name,
		Tool:                "lookup",
		PayloadJSON:         runtimePayload,
		WireProtocolVersion: toolregistry.WireProtocolVersion,
		Meta: &genregistry.ToolCallMeta{
			RunID:      "run-1",
			SessionID:  new("session-1"),
			ToolCallID: "call-1",
		},
	})
	require.NoError(t, err)
	assert.True(t, streamOpened)
	assert.NotEqual(t, oldToken, registration.RegistrationToken)
	assert.Equal(t, 2, streams.publications)
	assert.Equal(t, 1, admissions.initializations)
	assert.Equal(t, registration.RegistrationToken, admissions.registrationToken)
	assert.Equal(t, registration.RegistrationToken, result.RegistrationToken)
	assert.Equal(t, registration.RegistrationToken, streams.message.RegistrationToken)
}

func TestNewCallExecutionDeadlineEndsByCallerDeadline(t *testing.T) {
	t.Parallel()

	const executionTimeout = 10 * time.Minute
	tests := []struct {
		name           string
		resolved       bool
		callerDeadline time.Duration
		want           time.Duration
	}{
		{name: "caller deadline first", callerDeadline: 3 * time.Minute, want: 3 * time.Minute},
		{name: "resolved caller deadline first", resolved: true, callerDeadline: 3 * time.Minute, want: 3 * time.Minute},
		{name: "execution timeout first", callerDeadline: 20 * time.Minute, want: executionTimeout},
		{name: "no caller deadline", want: executionTimeout},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			catalog := newToolsetCatalog(
				newTestCatalogMap(),
				newTestTimeSource(time.Unix(1_700_000_000, 0)),
			)
			toolset := &genregistry.Toolset{
				Name: "test.toolset",
				Tools: []*genregistry.ToolSchema{{
					Name:                   "lookup",
					PayloadSchema:          []byte(`{"type":"object"}`),
					ExecutionPayloadSchema: []byte(`{"type":"object"}`),
					ResultSchema:           []byte(`{"type":"object"}`),
				}},
			}
			registration, err := catalog.Register(
				ctx,
				testCatalogDefinition(t, toolset),
				testAdmissionRevisionA,
				"provider-a",
				testIncarnationA,
				time.Hour,
			)
			require.NoError(t, err)
			resultStream := mockpulse.NewStream(t)
			resultStream.SetOpen(func(context.Context) error { return nil })
			pulseClient := mockpulse.NewClient(t)
			pulseClient.SetStream(func(string, ...streamopts.Stream) (clientspulse.Stream, error) {
				return resultStream, nil
			})
			streams := &unitStreamManager{}
			svc := &Service{
				catalog:               catalog,
				validator:             newSchemaValidator(),
				streamManager:         streams,
				healthTracker:         unitHealthTracker{},
				callAdmissions:        &recordingCallAdmissions{},
				pulseClient:           pulseClient,
				executionTimeout:      executionTimeout,
				resultStreamTTL:       toolregistry.DefaultResultStreamTTL,
				providerLeaseDuration: DefaultProviderLeaseDuration,
			}
			callCtx := ctx
			if test.callerDeadline > 0 {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(ctx, test.callerDeadline)
				defer cancel()
			}
			meta := &genregistry.ToolCallMeta{RunID: "run-1", SessionID: new("session-1"), ToolCallID: "call-1"}
			started := time.Now()
			var result *genregistry.CallToolResult
			if test.resolved {
				result, err = svc.CallResolvedTool(callCtx, &genregistry.CallResolvedToolPayload{
					ExpectedRegistrationToken: registration.RegistrationToken,
					Toolset:                   toolset.Name,
					Tool:                      "lookup",
					PayloadJSON:               []byte(`{}`),
					WireProtocolVersion:       toolregistry.WireProtocolVersion,
					Meta:                      meta,
				})
			} else {
				result, err = svc.CallTool(callCtx, &genregistry.CallToolPayload{
					Toolset:             toolset.Name,
					Tool:                "lookup",
					PayloadJSON:         []byte(`{}`),
					WireProtocolVersion: toolregistry.WireProtocolVersion,
					Meta:                meta,
				})
			}
			require.NoError(t, err)

			// The provider receives this deadline with the published call.
			published := time.UnixMilli(streams.message.ExecutionDeadlineUnixMilli)
			assert.WithinDuration(t, started.Add(test.want), published, time.Second)
			returned, err := time.Parse(time.RFC3339Nano, result.ExecutionDeadline)
			require.NoError(t, err)
			assert.Equal(t, published.UnixMilli(), returned.UnixMilli())
		})
	}
}

func TestCallToolRejectsUnpublishedCallWithoutProvider(t *testing.T) {
	t.Parallel()

	admission := &callAdmission{
		registrationToken: strings.Repeat("a", 64),
	}
	svc := &Service{
		catalog: newToolsetCatalog(
			newTestCatalogMap(),
			newTestTimeSource(time.Unix(1_700_000_000, 0)),
		),
		callAdmissions: &recordingCallAdmissions{attached: admission},
	}

	_, err := svc.CallTool(context.Background(), &genregistry.CallToolPayload{
		Toolset:             "missing.toolset",
		Tool:                "lookup",
		PayloadJSON:         []byte(`{}`),
		WireProtocolVersion: toolregistry.WireProtocolVersion,
		Meta: &genregistry.ToolCallMeta{
			RunID:      "run-1",
			SessionID:  new("session-1"),
			ToolCallID: "call-1",
		},
	})

	var serviceErr *goa.ServiceError
	require.ErrorAs(t, err, &serviceErr)
	assert.Equal(t, "call_not_admitted", serviceErr.Name)
}

func TestPrepareToolCallIdentityRejectsMalformedJSON(t *testing.T) {
	t.Parallel()

	_, err := prepareToolCallIdentity(
		"test.toolset",
		"lookup",
		[]byte(`{`),
		&genregistry.ToolCallMeta{
			RunID:      "run-1",
			SessionID:  new("session-1"),
			ToolCallID: "call-1",
		},
	)

	var serviceErr *goa.ServiceError
	require.ErrorAs(t, err, &serviceErr)
	assert.Equal(t, "validation_error", serviceErr.Name)
}

func TestPrepareToolCallIdentityIncludesRunLabels(t *testing.T) {
	t.Parallel()

	meta := &genregistry.ToolCallMeta{
		RunID:      "run-1",
		SessionID:  new("session-1"),
		ToolCallID: "call-1",
		Labels:     map[string]string{"application": "inventory"},
	}
	prepared, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{}`), meta)
	require.NoError(t, err)
	require.Equal(t, meta.Labels, prepared.meta.Labels)

	withoutLabels := *meta
	withoutLabels.Labels = nil
	plain, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{}`), &withoutLabels)
	require.NoError(t, err)
	assert.NotEqual(t, plain.admissionDigest, prepared.admissionDigest)

	meta.Labels["application"] = "changed"
	assert.Equal(t, "inventory", prepared.meta.Labels["application"])
}

// A new host-input round may repeat the same domain arguments. Its saved number
// separates admission, while delivering that same round again keeps its identity.
func TestPrepareToolCallIdentitySeparatesInputRounds(t *testing.T) {
	t.Parallel()
	meta := &genregistry.ToolCallMeta{RunID: "run-1", SessionID: new("session-1"), ToolCallID: "call-1"}
	initial, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{"query":"same"}`), meta)
	require.NoError(t, err)
	seen := map[string]bool{initial.toolUseID: true}
	for _, round := range []uint64{1, 2, ^uint64(0)} {
		meta.ExecutionSequence = round
		operation, err := tooloperation.NewInput(&mcp.CallContinuation{})
		require.NoError(t, err)
		meta.ExecutionContinuation = tooloperation.Value(operation)
		next, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{"query":"same"}`), meta)
		require.NoError(t, err)
		replayed, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{"query":"same"}`), meta)
		require.NoError(t, err)
		assert.False(t, seen[next.toolUseID])
		seen[next.toolUseID] = true
		assert.NotEqual(t, initial.admissionDigest, next.admissionDigest)
		assert.Equal(t, next, replayed)
		assert.Equal(t, round, next.meta.ExecutionSequence)
	}
}

// Repeated delivery of a Task operation reuses one immutable admission. A new
// observation has a new sequence even when it reads the same Task identifier.
func TestPrepareToolCallIdentitySeparatesTaskOperations(t *testing.T) {
	meta := &genregistry.ToolCallMeta{RunID: "run", SessionID: new("session"), ToolCallID: "call", ExecutionSequence: 1}
	get, err := tooloperation.NewTaskGet("")
	require.NoError(t, err)
	update, err := tooloperation.NewTaskUpdate("", map[string]json.RawMessage{})
	require.NoError(t, err)
	cancellation, err := tooloperation.NewTaskCancel("")
	require.NoError(t, err)
	for _, operation := range []*tooloperation.Continuation{get, update, cancellation} {
		meta.ExecutionContinuation = tooloperation.Value(operation)
		first, err := prepareToolCallIdentity("remote.tools", "lookup", []byte(`{}`), meta)
		require.NoError(t, err)
		repeated, err := prepareToolCallIdentity("remote.tools", "lookup", []byte(`{}`), meta)
		require.NoError(t, err)
		assert.Equal(t, first, repeated)
		meta.ExecutionSequence++
		later, err := prepareToolCallIdentity("remote.tools", "lookup", []byte(`{}`), meta)
		require.NoError(t, err)
		assert.NotEqual(t, first.toolUseID, later.toolUseID)
		assert.NotEqual(t, first.admissionDigest, later.admissionDigest)
	}
	meta.ExecutionSequence = 1
	meta.ExecutionContinuation = tooloperation.Value(get)
	read, err := prepareToolCallIdentity("remote.tools", "lookup", []byte(`{}`), meta)
	require.NoError(t, err)
	meta.ExecutionContinuation = tooloperation.Value(cancellation)
	cancel, err := prepareToolCallIdentity("remote.tools", "lookup", []byte(`{}`), meta)
	require.NoError(t, err)
	assert.Equal(t, read.toolUseID, cancel.toolUseID)
	assert.NotEqual(t, read.admissionDigest, cancel.admissionDigest)
}

func TestPrepareToolCallIdentityKeepsHostInputImmutable(t *testing.T) {
	t.Parallel()
	state := ""
	answer := []byte(`{ "action": "cancel" }`)
	operation, err := tooloperation.NewInput(&mcp.CallContinuation{RequestState: &state, InputResponses: map[string]json.RawMessage{"question": answer}})
	require.NoError(t, err)
	meta := &genregistry.ToolCallMeta{
		RunID: "run-1", SessionID: new("session-1"), ToolCallID: "call-1", ExecutionSequence: 1,
		ExecutionContinuation: tooloperation.Value(operation),
	}
	prepared, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{}`), meta)
	require.NoError(t, err)
	require.NotNil(t, prepared.meta.ExecutionContinuation)
	input, ok := prepared.meta.ExecutionContinuation.AsInput()
	require.True(t, ok)
	assert.Empty(t, *input.RequestState)
	assert.Equal(t, answer, []byte(input.InputResponses["question"]))
	state = "changed"
	nativeInput, ok := meta.ExecutionContinuation.Operation.AsInput()
	require.True(t, ok)
	nativeInput.State = &state
	changed, err := prepareToolCallIdentity("test.toolset", "lookup", []byte(`{}`), meta)
	require.NoError(t, err)
	assert.Equal(t, prepared.toolUseID, changed.toolUseID)
	assert.NotEqual(t, prepared.admissionDigest, changed.admissionDigest)
	clear(nativeInput.Responses["question"])
	input, ok = prepared.meta.ExecutionContinuation.AsInput()
	require.True(t, ok)
	assert.Empty(t, *input.RequestState)
	assert.Equal(t, `{ "action": "cancel" }`, string(input.InputResponses["question"])) //nolint:testifylint // The admitted answer retains exact bytes, including whitespace.
}

func TestCallAdmissionParseResultPreservesRegistrationToken(t *testing.T) {
	t.Parallel()

	const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	store := &callAdmissionStore{catalogHashKey: "registry:test:toolsets"}
	admission, err := store.parseResult(
		"test.toolset",
		"registry:test:call",
		"request-digest",
		"tool-use-1",
		[]any{
			int64(1),
			"request-digest",
			"1700000060000",
			"1700000120000",
			"0",
			"",
			token,
			"0",
			"",
			"0",
			string(outcomeUnknownPayload(token, "tool-use-1")),
			"",
			"",
			"",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, token, admission.registrationToken)
}

func TestCallAdmissionParseResultRejectsMalformedState(t *testing.T) {
	t.Parallel()

	const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base := []any{
		int64(1),
		"request-digest",
		"1700000060000",
		"1700000120000",
		"0",
		"",
		token,
		"0",
		"",
		"0",
		string(outcomeUnknownPayload(token, "tool-use-1")),
		"",
		"",
		"",
	}
	tests := []struct {
		name    string
		index   int
		value   any
		wantErr string
	}{
		{name: "deadline order", index: 3, value: "1700000060000", wantErr: "expiration does not follow"},
		{name: "noncanonical deadline", index: 2, value: "01700000060000", wantErr: "invalid execution deadline"},
		{name: "terminal state", index: 4, value: "unknown", wantErr: "invalid terminal"},
		{name: "terminal event", index: 5, value: "1-0", wantErr: "inconsistent terminal"},
		{name: "published state", index: 7, value: "unknown", wantErr: "invalid published"},
		{name: "orphan retry delay", index: 9, value: "100", wantErr: "inconsistent overload"},
		{name: "invalid outcome contract", index: 10, value: `{}`, wantErr: "outcome unknown payload"},
	}
	store := &callAdmissionStore{catalogHashKey: "registry:test:toolsets"}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := append([]any(nil), base...)
			value[test.index] = test.value

			_, err := store.parseResult(
				"test.toolset",
				"registry:test:call",
				"request-digest",
				"tool-use-1",
				value,
			)

			require.ErrorContains(t, err, test.wantErr)
		})
	}

	terminalPayload := outcomeUnknownPayload(token, "tool-use-1")
	terminalDigest := sha256.Sum256(terminalPayload)
	terminalBase := append([]any(nil), base...)
	terminalBase[4] = "1"
	terminalBase[5] = "1-0"
	terminalBase[7] = "1"
	terminalBase[11] = hex.EncodeToString(terminalDigest[:])
	terminalBase[12] = string(terminalPayload)
	terminalBase[13] = "provider"
	_, err := store.parseResult(
		"test.toolset",
		"registry:test:call",
		"request-digest",
		"tool-use-1",
		terminalBase,
	)
	require.NoError(t, err)

	for _, test := range []struct {
		name    string
		index   int
		value   any
		wantErr string
	}{
		{name: "terminal cause", index: 13, value: "unknown", wantErr: "invalid terminal cause"},
		{name: "terminal digest", index: 11, value: strings.Repeat("0", 64), wantErr: "digest does not match"},
		{name: "terminal payload", index: 12, value: `{}`, wantErr: "terminal payload"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := append([]any(nil), terminalBase...)
			value[test.index] = test.value

			_, err := store.parseResult(
				"test.toolset",
				"registry:test:call",
				"request-digest",
				"tool-use-1",
				value,
			)

			require.ErrorContains(t, err, test.wantErr)
		})
	}

	uncertainBase := append([]any(nil), base...)
	uncertainBase[4] = "1"
	uncertainBase[5] = "2-0"
	uncertainBase[7] = "1"
	uncertainBase[11] = redisTerminalDigest(terminalPayload)
	uncertainBase[12] = string(terminalPayload)
	uncertainBase[13] = "execution_deadline"
	_, err = store.parseResult(
		"test.toolset",
		"registry:test:call",
		"request-digest",
		"tool-use-1",
		uncertainBase,
	)
	require.NoError(t, err)

	uncertainBase[11] = strings.Repeat("0", 40)
	_, err = store.parseResult(
		"test.toolset",
		"registry:test:call",
		"request-digest",
		"tool-use-1",
		uncertainBase,
	)
	require.ErrorContains(t, err, "digest does not match")
}

func TestToolUseIDForCallUsesRequiredRunScopedIdentity(t *testing.T) {
	t.Parallel()

	callID := "model-call-1"
	meta := &genregistry.ToolCallMeta{
		RunID:      "run-1",
		SessionID:  new("session-1"),
		ToolCallID: callID,
	}
	assert.Equal(
		t,
		toolregistry.DeriveToolUseID(meta.RunID, callID, meta.ExecutionSequence),
		toolUseIDForCall(meta),
	)
	otherRun := *meta
	otherRun.RunID = "run-2"
	assert.NotEqual(t, toolUseIDForCall(meta), toolUseIDForCall(&otherRun))
}

func TestPublishToolOutputDeltaRejectsByteOversizeBeforeDependencies(t *testing.T) {
	t.Parallel()

	err := (&Service{}).PublishToolOutputDelta(
		context.Background(),
		&genregistry.PublishToolOutputDeltaPayload{
			Delta: strings.Repeat("é", toolregistry.MaxToolOutputDeltaBytes/2+1),
		},
	)
	require.Error(t, err)
	var serviceErr *goa.ServiceError
	require.ErrorAs(t, err, &serviceErr)
	assert.Equal(t, "validation_error", serviceErr.Name)
}

func (r *recordingCallAdmissions) Ensure(
	_ context.Context,
	toolset, toolUseID, registrationToken, digest string,
	executionTimeout, ttl time.Duration,
	_ []byte,
	_ bool,
) (callAdmission, bool, error) {
	r.registrationToken = registrationToken
	return callAdmission{
		key:               "unit:" + toolUseID,
		digest:            digest,
		executionDeadline: time.Now().Add(executionTimeout),
		expiresAt:         time.Now().Add(ttl),
		catalogField:      toolsetCatalogKey(toolset),
		registrationToken: registrationToken,
	}, true, nil
}

func (r *recordingCallAdmissions) Reject(
	_ context.Context,
	_, _, _ string,
	rejection callRejection,
	_ time.Duration,
) (callAdmission, error) {
	return callAdmission{}, &callRejectedError{rejection: rejection}
}

func (r *recordingCallAdmissions) Attach(context.Context, string, string, string) (callAdmission, error) {
	if r.attached != nil {
		return *r.attached, nil
	}
	return callAdmission{}, errCallAdmissionNotFound
}

func (r *recordingCallAdmissions) InitializeResultStream(context.Context, callAdmission, string) error {
	r.initializations++
	return nil
}

func (r *recordingCallAdmissions) RestoreTerminal(context.Context, callAdmission, string) error {
	return nil
}

func (r *recordingCallAdmissions) SettleLostClaimsForLease(context.Context, string, string) error {
	return nil
}

func (r *recordingCallAdmissions) Complete(
	context.Context,
	string, string, string, string, string, string, string,
	[]byte,
) (bool, error) {
	return true, nil
}

func (r *recordingCallAdmissions) PublishLiveEvent(
	context.Context,
	string, string, string, string, string, string, string, string,
	[]byte,
) error {
	return nil
}

func (r *recordingCallAdmissions) ReportOverload(
	context.Context,
	string, string, string, string, string, string, string,
	[]byte, []byte,
) error {
	return nil
}

func (r *recordingCallAdmissions) Claim(
	context.Context,
	string, string, string, string, string, string, string, string,
	[]byte,
) (callClaimDisposition, error) {
	return callClaimExecute, nil
}

func (m *unitStreamManager) GetOrCreateStream(context.Context, string) (clientspulse.Stream, string, error) {
	return nil, "", nil
}

func (m *unitStreamManager) PublishToolCall(context.Context, string, toolregistry.ToolCallMessage) error {
	return nil
}

func (m *unitStreamManager) PublishAdmittedToolCall(
	_ context.Context,
	_ string,
	message toolregistry.ToolCallMessage,
	_ callAdmission,
	_ string,
) error {
	m.publications++
	m.message = message
	if m.publications <= len(m.publishErrors) {
		return m.publishErrors[m.publications-1]
	}
	return nil
}

func (unitHealthTracker) Health(context.Context, string, string) (ToolsetHealth, error) {
	return ToolsetHealth{Healthy: true}, nil
}

func (unitHealthTracker) RecordPong(context.Context, string, string, string, string) error {
	return nil
}

func (unitHealthTracker) EnsurePingLoop(context.Context, string) error {
	return nil
}

func (unitHealthTracker) Close() error {
	return nil
}

// Health returns the admission state supplied by the test.
func (h admissionHealthTracker) Health(_ context.Context, _, registrationToken string) (ToolsetHealth, error) {
	if h.err != nil {
		return ToolsetHealth{}, h.err
	}
	if h.token != registrationToken {
		return ToolsetHealth{}, errToolsetNotFound
	}
	return h.health, nil
}

// RecordPong is unused because CheckAdmission only reads health.
func (admissionHealthTracker) RecordPong(context.Context, string, string, string, string) error {
	return nil
}

// EnsurePingLoop is unused because CheckAdmission does not change scheduling.
func (admissionHealthTracker) EnsurePingLoop(context.Context, string) error {
	return nil
}

// Close is unused because the test tracker owns no goroutine.
func (admissionHealthTracker) Close() error {
	return nil
}
