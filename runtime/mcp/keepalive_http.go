// Package mcp keeps silent HTTP responses active with server-sent event
// comments. Progress and subscription responses share this worker; each response
// decides when a comment may be written and owns the lock that orders its bytes.
package mcp

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

type (
	// responseKeepalive owns the comment worker and terminal write cleanup for one
	// HTTP response. Responses bracket every network write with beginWrite and
	// endWrite so termination can release a peer that stopped reading.
	responseKeepalive struct {
		writer http.ResponseWriter

		mu           sync.Mutex
		writing      bool
		terminated   bool
		interruptErr error
	}
)

// keepaliveInterval separates comments on a silent event stream. It controls
// connection activity, never the duration of service work.
const keepaliveInterval = 15 * time.Second

// sendKeepalives calls comment at each interval until the handler stops, the
// request ends, or a comment cannot be delivered.
func sendKeepalives(ctx context.Context, interval time.Duration, comment func(context.Context) error, stopped <-chan struct{}, done chan<- struct{}, cancel context.CancelCauseFunc) {
	defer close(done)
	timer := time.NewTicker(interval)
	defer timer.Stop()
	for {
		select {
		case <-stopped:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := comment(ctx); err != nil {
				cancel(err)
				return
			}
		}
	}
}

// serve runs next while a worker calls comment at each interval, then joins the
// worker before finish writes the final response. A failed comment cancels the
// context shared by next and finish, never the caller's, so a waiting handler can stop.
func (k *responseKeepalive) serve(ctx context.Context, interval time.Duration, comment func(context.Context) error, next func(context.Context), finish func(context.Context) error) (err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopped, done := make(chan struct{}), make(chan struct{})
	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		k.interrupt()
		close(interrupted)
	})
	completed := false
	joined := false
	defer func() {
		// A panic must release a blocked comment write before joining its worker.
		// Ordinary completion retains the HTTP server's existing write deadline.
		if !completed {
			k.interrupt()
		}
		if !joined {
			close(stopped)
			<-done
		}
		if !stopInterrupt() {
			<-interrupted
		}
		err = errors.Join(err, k.interruptErr)
	}()
	go sendKeepalives(ctx, interval, comment, stopped, done, cancel)
	next(ctx)
	close(stopped)
	<-done
	joined = true
	err = finish(ctx)
	completed = true
	return err
}

// writeComment sends and flushes one comment. SSE clients ignore colon lines.
// The caller holds its response lock and has started the event stream.
func (k *responseKeepalive) writeComment() error {
	if _, err := k.writer.Write([]byte(":\n\n")); err != nil {
		return err
	}
	return http.NewResponseController(k.writer).Flush()
}

// beginWrite marks the network write before cancellation can interrupt it.
// The separate lock lets cancellation release a writer holding the message lock.
func (k *responseKeepalive) beginWrite() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.terminated {
		return context.Canceled
	}
	k.writing = true
	return nil
}

func (k *responseKeepalive) endWrite() {
	k.mu.Lock()
	k.writing = false
	k.mu.Unlock()
}

// interrupt expires only an active terminal write. It never changes a healthy
// response's deadline or restores a deadline chosen by the HTTP server. Custom
// writers must support write deadlines to interrupt a blocked network write.
func (k *responseKeepalive) interrupt() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.terminated {
		return
	}
	k.terminated = true
	if k.writing {
		k.interruptErr = http.NewResponseController(k.writer).SetWriteDeadline(time.Now())
	}
}
