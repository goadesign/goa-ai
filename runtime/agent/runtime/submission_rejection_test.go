// These tests prove that a durably accepted registered root refused for a
// missing required label settles as one pre-start failure without submitting
// work, and that an execution the engine already holds keeps its own outcome.
package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	genrunterminal "goa.design/goa-ai/registry/gen/runterminal"
	"goa.design/goa-ai/runtime/agent/engine"
	"goa.design/goa-ai/runtime/agent/internal/startrecipe"
	"goa.design/goa-ai/runtime/agent/session"
	storageinmem "goa.design/goa-ai/runtime/agent/storage/inmem"
)

type (
	// unsubmittedEngine reports that no execution exists and fails the test
	// through its counter if the runtime tries to submit one.
	unsubmittedEngine struct {
		engine.Engine
		queryErr        error
		starts, queries int
	}

	// rejectionReplyStore records every rejection attempt. It can lose the
	// reply of a stored write or report a started Run, as a host store might.
	rejectionReplyStore struct {
		*storageinmem.Store
		attempts  []genrunterminal.UnstartedExecutionTerminal
		lostReply bool
		started   bool
		runLoads  int
	}
)

func (e *unsubmittedEngine) StartWorkflow(context.Context, engine.WorkflowStartRequest) (engine.WorkflowHandle, error) {
	e.starts++
	return nil, errors.New("a rejected request must not be submitted")
}

func (e *unsubmittedEngine) QueryRunCompletion(context.Context, string) (engine.RunCompletion, error) {
	e.queries++
	return engine.RunCompletion{}, e.queryErr
}

func (s *rejectionReplyStore) RecordUnstartedExecutionTerminal(ctx context.Context, command genrunterminal.UnstartedExecutionTerminal) (genrunterminal.UnstartedExecutionTerminalResult, error) {
	s.attempts = append(s.attempts, command)
	if s.started {
		return genrunterminal.UnstartedExecutionTerminalResult{Result: genrunterminal.NewUnstartedExecutionTerminalDecisionStarted(&genrunterminal.StartedExecution{})}, nil
	}
	result, err := s.Store.RecordUnstartedExecutionTerminal(ctx, command)
	if err == nil && s.lostReply {
		s.lostReply = false
		return genrunterminal.UnstartedExecutionTerminalResult{}, errors.New("reply lost after commit")
	}
	return result, err
}

func (s *rejectionReplyStore) LoadRun(ctx context.Context, runID string) (session.RunMeta, error) {
	s.runLoads++
	return s.Store.LoadRun(ctx, runID)
}

func TestSubmissionRejectionSettlesUnsubmittableRoot(t *testing.T) {
	for _, sessionID := range []string{"", "session"} {
		t.Run("session="+sessionID, func(t *testing.T) {
			resolved, invocation := labeledRootFixture()
			backend := &unsubmittedEngine{queryErr: engine.ErrWorkflowNotFound}
			store := &earlyTerminalCaptureStore{Store: storageinmem.New()}
			if sessionID != "" {
				_, err := store.CreateSession(t.Context(), sessionID, time.Now().UTC())
				require.NoError(t, err)
			}
			rt := New(store, WithEngine(backend), WithToolWorkflowQueue("service-worker"))
			ensure := func() error {
				if sessionID == "" {
					return rt.EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil)
				}
				return rt.EnsureToolOperationCompletion(t.Context(), sessionID, "registry", resolved, invocation, nil, nil)
			}
			var err error
			if sessionID == "" {
				_, err = rt.StartOneShotToolOperation(t.Context(), "registry", resolved, invocation, nil, nil)
			} else {
				_, err = rt.StartToolOperation(t.Context(), sessionID, "registry", resolved, invocation, nil, nil)
			}
			require.ErrorIs(t, err, ErrMissingLabels)
			require.ErrorIs(t, rt.ValidateOneShotToolOperation("registry", resolved, invocation, nil, nil), ErrMissingLabels)

			_, err = rt.prepareRegisteredRootRequest(sessionID, "registry", resolved, invocation, nil, nil)
			var rejected *submissionRejection
			require.ErrorAs(t, err, &rejected)
			expected, err := startrecipe.SnapshotRequest(rejected.request)
			require.NoError(t, err)

			require.NoError(t, ensure())
			require.NotNil(t, store.terminal)
			first := *store.terminal
			_, rejection := first.Time.AsSubmissionRejection()
			assert.True(t, rejection)
			assert.Equal(t, expected.Digest[:], first.RequestDigest)
			failure, failed := first.Outcome.AsFailed()
			require.True(t, failed)
			assert.False(t, failure.Retryable)
			assert.Contains(t, *failure.DebugMessage, `requires label "tenant"`)

			// A repeated repair keeps the first stored outcome, and a later
			// execution cannot claim the destination.
			require.NoError(t, ensure())
			replay, err := store.Store.RecordUnstartedExecutionTerminal(t.Context(), first)
			require.NoError(t, err)
			_, replayed := replay.Result.AsReplayed()
			assert.True(t, replayed)
			assert.Zero(t, backend.starts)
			assert.Equal(t, 2, backend.queries)
		})
	}
}

func TestSubmissionRejectionKeepsOtherOutcomes(t *testing.T) {
	resolved, invocation := labeledRootFixture()
	rt := New(newTestStore(), WithToolWorkflowQueue("service-worker"))
	_, err := rt.prepareRegisteredRootRequest("", "registry", resolved, invocation, nil, nil)
	var rejected *submissionRejection
	require.ErrorAs(t, err, &rejected)
	refused, err := startrecipe.SnapshotRequest(rejected.request)
	require.NoError(t, err)
	labeled, err := rt.prepareRegisteredRootRequest("", "registry", resolved, invocation, map[string]string{"tenant": "one"}, nil)
	require.NoError(t, err)
	accepted, err := startrecipe.SnapshotRequest(labeled)
	require.NoError(t, err)
	closedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("engine holds another request", func(t *testing.T) {
		backend := &completionOnlyEngine{completion: engine.RunCompletion{Status: engine.RunStatusFailed, StartRequestDigest: accepted.Digest, CompletedAt: closedAt, WorkflowError: errors.New("provider failed")}}
		store := &earlyTerminalCaptureStore{Store: storageinmem.New()}
		err := New(store, WithEngine(backend), WithToolWorkflowQueue("service-worker")).EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil)
		require.ErrorIs(t, err, engine.ErrWorkflowStartConflict)
		assert.Nil(t, store.terminal)
		assert.Zero(t, backend.starts)
	})
	t.Run("engine holds the refused request", func(t *testing.T) {
		backend := &completionOnlyEngine{completion: engine.RunCompletion{Status: engine.RunStatusFailed, StartRequestDigest: refused.Digest, CompletedAt: closedAt, WorkflowError: errors.New("closed before workflow entry")}}
		store := &earlyTerminalCaptureStore{Store: storageinmem.New()}
		err := New(store, WithEngine(backend), WithToolWorkflowQueue("service-worker")).EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil)
		require.NoError(t, err)
		require.NotNil(t, store.terminal)
		_, closure := store.terminal.Time.AsEngineClosure()
		assert.True(t, closure, "the engine's outcome stays authoritative")
	})
	t.Run("engine query fails", func(t *testing.T) {
		backend := &unsubmittedEngine{queryErr: errors.New("engine unavailable")}
		store := &earlyTerminalCaptureStore{Store: storageinmem.New()}
		err := New(store, WithEngine(backend), WithToolWorkflowQueue("service-worker")).EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil)
		require.ErrorContains(t, err, "engine unavailable")
		assert.Nil(t, store.terminal)
	})
	t.Run("other validation failure", func(t *testing.T) {
		_, changed := labeledRootFixture()
		changed.Arguments = []byte(`{"value":"not a number"}`)
		backend := &unsubmittedEngine{queryErr: engine.ErrWorkflowNotFound}
		store := &earlyTerminalCaptureStore{Store: storageinmem.New()}
		err := New(store, WithEngine(backend), WithToolWorkflowQueue("service-worker")).EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, changed, nil, nil)
		require.ErrorContains(t, err, "registered arguments")
		require.NotErrorIs(t, err, ErrMissingLabels)
		assert.Nil(t, store.terminal)
		assert.Zero(t, backend.queries)
	})
}

// A retry after a lost reply receives the first stored decision, including its
// decision time, rather than replacing it with the retry's time.
func TestSubmissionRejectionKeepsFirstDecisionAfterLostReply(t *testing.T) {
	resolved, invocation := labeledRootFixture()
	store := &rejectionReplyStore{Store: storageinmem.New(), lostReply: true}
	rt := New(store, WithEngine(&unsubmittedEngine{queryErr: engine.ErrWorkflowNotFound}), WithToolWorkflowQueue("service-worker"))
	require.ErrorContains(t, rt.EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil), "reply lost")
	time.Sleep(time.Millisecond)
	require.NoError(t, rt.EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil))
	require.Len(t, store.attempts, 2)
	first, _ := store.attempts[0].Time.AsSubmissionRejection()
	retry, _ := store.attempts[1].Time.AsSubmissionRejection()
	require.NotEqual(t, first, retry)
	result, err := store.Store.RecordUnstartedExecutionTerminal(t.Context(), store.attempts[1])
	require.NoError(t, err)
	winner, existing := result.Result.AsExisting()
	require.True(t, existing)
	kept, _ := winner.Time.AsSubmissionRejection()
	assert.Equal(t, first, kept)
}

// A host store that reports a started Run for a rejection never lets the
// refused request complete that Run.
func TestSubmissionRejectionNeverCompletesStartedRun(t *testing.T) {
	resolved, invocation := labeledRootFixture()
	store := &rejectionReplyStore{Store: storageinmem.New(), started: true}
	rt := New(store, WithEngine(&unsubmittedEngine{queryErr: engine.ErrWorkflowNotFound}), WithToolWorkflowQueue("service-worker"))
	err := rt.EnsureOneShotToolOperationCompletion(t.Context(), "registry", resolved, invocation, nil, nil)
	require.ErrorIs(t, err, session.ErrRunConflict)
	assert.Len(t, store.attempts, 1)
	assert.Zero(t, store.runLoads, "the started Run is never loaded for completion")
}

// labeledRootFixture returns a registered service root whose retained contract
// requires the "tenant" label.
func labeledRootFixture() (*genregistry.ResolvedToolset, *genregistry.RegisteredInvocation) {
	resolved, invocation := registeredRootFixture()
	resolved.Toolset.Tools[0].ConsumerContract.RequiredLabels = []string{"tenant"}
	return resolved, invocation
}
