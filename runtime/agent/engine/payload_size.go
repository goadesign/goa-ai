// Workflow codecs return a typed size error before they submit or save bytes.
package engine

import "fmt"

// PayloadSizeError reports an encoded record above its physical byte allowance.
type PayloadSizeError struct {
	// Limit is the inclusive byte allowance for this record.
	Limit int
}

// Error returns the size contract rejected by the workflow codec.
func (e *PayloadSizeError) Error() string {
	return fmt.Sprintf("workflow codec: payloads exceed maximum aggregate size %d bytes", e.Limit)
}
