// These tests exercise comments on silent HTTP subscription streams: when they
// start and stop, and how a failed or blocked comment ends the listen request.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type (
	// blockedAfterAckWriter accepts the acknowledgment, then models a peer that
	// stops reading until a write deadline releases the pending write.
	blockedAfterAckWriter struct {
		header    http.Header
		acked     bool
		entered   chan struct{}
		released  chan struct{}
		once      sync.Once
		deadlines int
		late      bool
	}

	// failAfterAckWriter accepts the acknowledgment and rejects later bytes.
	failAfterAckWriter struct {
		header http.Header
		writes int
	}
)

const (
	listenParams   = `{"notifications":{"toolsListChanged":true}}`
	listenComplete = `{"jsonrpc":"2.0","id":"listen","result":{"resultType":"complete"}}`
)

func (w *blockedAfterAckWriter) Header() http.Header { return w.header }
func (w *blockedAfterAckWriter) WriteHeader(int)     {}
func (w *blockedAfterAckWriter) Flush()              {}
func (w *blockedAfterAckWriter) Write(data []byte) (int, error) {
	if !w.acked {
		w.acked = true
		return len(data), nil
	}
	w.once.Do(func() { close(w.entered) })
	<-w.released
	return 0, io.ErrClosedPipe
}
func (w *blockedAfterAckWriter) SetWriteDeadline(deadline time.Time) error { //nolint:unparam // ResponseController requires this error return.
	w.deadlines++
	w.late = deadline.After(time.Now())
	close(w.released)
	return nil
}

func (w *failAfterAckWriter) Header() http.Header { return w.header }
func (w *failAfterAckWriter) WriteHeader(int)     {}
func (w *failAfterAckWriter) Flush()              {}
func (w *failAfterAckWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(data), nil
}

func TestSubscriptionKeepaliveOnSilentStream(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finished <- serveSubscriptions(w, r, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(w http.ResponseWriter, r *http.Request) {
			assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
			select {
			case <-release:
			case <-r.Context().Done():
			}
			assert.NoError(t, ReportToolsChanged(r.Context()))
			_, err := io.WriteString(w, listenComplete)
			assert.NoError(t, err)
		}, time.Millisecond)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
	require.NoError(t, err)
	request.Header.Set("Accept", "text/event-stream")
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer func() { assert.NoError(t, response.Body.Close()) }()

	assert.Equal(t, "no", response.Header.Get("X-Accel-Buffering"))

	// Comments must reach the client while the source is still silent.
	reader := bufio.NewReader(response.Body)
	first, err := reader.ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, first, string(SubscriptionAcknowledged))
	for comments := 0; comments < 3; {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if line == ":\n" {
			comments++
		} else {
			require.Equal(t, "\n", line)
		}
	}
	close(release)
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.NoError(t, <-finished)

	var data []string
	for event := range strings.SplitSeq(strings.TrimSpace(string(rest)), "\n\n") {
		if strings.HasPrefix(event, "data: ") {
			data = append(data, event)
		} else {
			assert.Equal(t, ":", strings.TrimSpace(event))
		}
	}
	require.Len(t, data, 2)
	assert.Contains(t, data[0], string(SubscriptionToolsChanged))
	assert.Contains(t, data[1], `"resultType":"complete"`)
	assert.True(t, strings.HasSuffix(string(rest), data[1]+"\n\n"), "no comment may follow the final response")
}

func TestSubscriptionKeepaliveWaitsForAcknowledgment(t *testing.T) {
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
	request.Header.Set("Accept", "text/event-stream")
	writer := httptest.NewRecorder()
	rejection := `{"jsonrpc":"2.0","id":"listen","error":{"code":-32602,"message":"source denied"}}`
	err := serveSubscriptions(writer, request, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, err := io.WriteString(w, rejection)
		assert.NoError(t, err)
	}, time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, writer.Code)
	assert.Equal(t, "application/json", writer.Header().Get("Content-Type"))
	assert.Equal(t, rejection, writer.Body.String())
}

func TestSubscriptionKeepaliveFailureCancelsSource(t *testing.T) {
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
	request.Header.Set("Accept", "text/event-stream")
	writer := &failAfterAckWriter{header: make(http.Header)}
	err := serveSubscriptions(writer, request, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(_ http.ResponseWriter, r *http.Request) {
		assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
		select {
		case <-r.Context().Done():
			assert.ErrorIs(t, context.Cause(r.Context()), io.ErrClosedPipe)
			assert.ErrorIs(t, ReportToolsChanged(r.Context()), io.ErrClosedPipe)
		case <-time.After(5 * time.Second):
			t.Error("failed comment did not cancel the source")
		}
	}, time.Millisecond)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	assert.Equal(t, 2, writer.writes)
}

func TestSubscriptionKeepaliveJoinsBlockedWriteOnTermination(t *testing.T) {
	for _, panicHandler := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "panic"}[panicHandler], func(t *testing.T) {
			writer := &blockedAfterAckWriter{header: make(http.Header), entered: make(chan struct{}), released: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
			request.Header.Set("Accept", "text/event-stream")
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() {
					if panicHandler {
						assert.Equal(t, "handler panic", recover())
					}
				}()
				err := serveSubscriptions(writer, request, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(_ http.ResponseWriter, r *http.Request) {
					assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
					<-writer.entered
					if panicHandler {
						panic("handler panic")
					}
					cancel()
					<-r.Context().Done()
				}, time.Millisecond)
				if !panicHandler {
					assert.ErrorIs(t, err, io.ErrClosedPipe)
				}
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("comment worker was not joined")
			}
			assert.Equal(t, 1, writer.deadlines)
			assert.False(t, writer.late, "the deadline must expire the pending write at once")
		})
	}
}

func TestSubscriptionCancellationReleasesBlockedMessage(t *testing.T) {
	for _, final := range []bool{false, true} {
		t.Run(map[bool]string{false: "notification", true: "final response"}[final], func(t *testing.T) {
			writer := &blockedAfterAckWriter{header: make(http.Header), entered: make(chan struct{}), released: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
			request.Header.Set("Accept", "text/event-stream")
			done := make(chan error, 1)
			go func() {
				// The long interval leaves the source's own message as the blocked write.
				done <- serveSubscriptions(writer, request, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(w http.ResponseWriter, r *http.Request) {
					assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
					if !final {
						assert.ErrorIs(t, ReportToolsChanged(r.Context()), io.ErrClosedPipe)
						return
					}
					_, err := io.WriteString(w, listenComplete)
					assert.NoError(t, err)
				}, time.Hour)
			}()
			select {
			case <-writer.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the message was never written")
			}
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, io.ErrClosedPipe)
			case <-time.After(5 * time.Second):
				t.Fatal("cancellation did not release the blocked write")
			}
			assert.Equal(t, 1, writer.deadlines)
			assert.False(t, writer.late, "the deadline must expire the pending write at once")
		})
	}
}

// The exported functions own the interval, so this test drives them on a fake
// clock instead of passing a short interval to the private helpers.
func TestKeepaliveInterval(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(http.ResponseWriter, *http.Request) error
	}{
		{name: "subscription", serve: func(w http.ResponseWriter, r *http.Request) error {
			return ServeSubscriptions(w, r, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(w http.ResponseWriter, r *http.Request) {
				assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
				time.Sleep(46 * time.Second)
				_, err := io.WriteString(w, listenComplete)
				assert.NoError(t, err)
			})
		}},
		{name: "progress", serve: func(w http.ResponseWriter, r *http.Request) error {
			return ServeProgress(w, r, json.RawMessage(`{}`), func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(46 * time.Second)
				_, err := io.WriteString(w, listenComplete)
				assert.NoError(t, err)
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
				request.Header.Set("Accept", "text/event-stream")
				writer := httptest.NewRecorder()
				require.NoError(t, tc.serve(writer, request))
				assert.Equal(t, 3, strings.Count(writer.Body.String(), ":\n\n"))
			})
		})
	}
}

// Cancellation must leave the server's write deadline alone unless a write is
// pending, both right after a message and right after a comment.
func TestSubscriptionQuietCancellationPreservesWriteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		quiet time.Duration
	}{
		{name: "after acknowledgment", quiet: time.Second},
		{name: "after comments", quiet: 2*keepaliveInterval + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", nil)
				request.Header.Set("Accept", "text/event-stream")
				writer := &deadlineRecordingWriter{ResponseRecorder: httptest.NewRecorder()}
				err := ServeSubscriptions(writer, request, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(_ http.ResponseWriter, r *http.Request) {
					assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
					time.Sleep(tc.quiet)
					cancel()
				})
				require.ErrorIs(t, err, context.Canceled)
				assert.Zero(t, writer.replacements)
			})
		})
	}
}

// A source may ignore a failed report and keep waiting. The next comment must
// end that wait with the original failure and write nothing more.
func TestSubscriptionKeepaliveReportsEarlierFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		request.Header.Set("Accept", "text/event-stream")
		writer := &failAfterAckWriter{header: make(http.Header)}
		err := ServeSubscriptions(writer, request, json.RawMessage(`"listen"`), json.RawMessage(listenParams), func(_ http.ResponseWriter, r *http.Request) {
			assert.NoError(t, AcknowledgeSubscription(r.Context(), SubscriptionFilter{ToolsListChanged: true}))
			assert.ErrorIs(t, ReportToolsChanged(r.Context()), io.ErrClosedPipe)
			<-r.Context().Done()
			assert.ErrorIs(t, context.Cause(r.Context()), io.ErrClosedPipe)
		})
		require.ErrorIs(t, err, io.ErrClosedPipe)
		assert.Equal(t, 2, writer.writes)
	})
}
