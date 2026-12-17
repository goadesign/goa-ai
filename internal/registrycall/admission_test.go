// These tests reject malformed registry timestamps, preserve the independent
// execution and retention deadlines supplied by a valid generated response, and
// bound how long one result read waits.
package registrycall

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/toolregistry"
)

func TestDecodeAdmissionRejectsMalformedRegistryResponses(t *testing.T) {
	for _, test := range []struct {
		name       string
		deadline   string
		expiration string
		want       string
	}{
		{"execution time", "not-a-time", "2030-01-02T03:04:05Z", "registry execution deadline"},
		{"expiration time", "2030-01-02T03:04:04Z", "not-a-time", "registry result expiration"},
		{"independent deadlines", "2030-01-02T03:04:04Z", "2030-01-02T03:04:05Z", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			ref, err := decodeAdmission(&genregistry.CallToolResult{
				ToolUseID:             "tool-use-1",
				RegistrationToken:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				ExecutionDeadline:     test.deadline,
				ResultStreamExpiresAt: test.expiration,
			})
			if test.want != "" {
				require.ErrorContains(t, err, test.want)
				assert.Empty(t, ref.ToolUseID)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, time.Date(2030, 1, 2, 3, 4, 4, 0, time.UTC), ref.ExecutionDeadline)
			assert.Equal(t, time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), ref.ResultStreamExpiresAt)
		})
	}
}

// TestResultReadDeadline proves the read bound: one transport budget past the
// later of the read start and the execution deadline, capped by retention.
func TestResultReadDeadline(t *testing.T) {
	deadline := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	budget := toolregistry.ResultStreamTransportBudget
	for _, test := range []struct {
		name      string
		start     time.Time
		retention time.Time
		want      time.Time
	}{
		{"read before the deadline", deadline.Add(-time.Minute), deadline.Add(time.Hour), deadline.Add(budget)},
		{"read just after the deadline", deadline.Add(time.Second), deadline.Add(time.Hour), deadline.Add(time.Second + budget)},
		{"late replay beyond one budget", deadline.Add(10 * budget), deadline.Add(time.Hour), deadline.Add(11 * budget)},
		{"capped near retention", deadline.Add(time.Minute), deadline.Add(time.Minute + time.Second), deadline.Add(time.Minute + time.Second)},
		{"retention already passed", deadline.Add(time.Hour), deadline.Add(time.Minute), deadline.Add(time.Minute)},
	} {
		t.Run(test.name, func(t *testing.T) {
			ref := toolregistry.ToolCallRef{ExecutionDeadline: deadline, ResultStreamExpiresAt: test.retention}
			assert.Equal(t, test.want, resultReadDeadline(test.start, ref))
		})
	}
}
