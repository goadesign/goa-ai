// Package runtime preserves the accepted encoding for independent service retries.
// A missing format keeps the original full declaration and its exact bytes.
package runtime

// ServiceBindingCompactV1 selects the first compact service execution encoding.
const ServiceBindingCompactV1 = "compact_v1"

// WithServiceBinding selects the saved service execution format for a root.
// Use the same value for validation, submission and completion repair.
// An empty value keeps the original direct declaration encoding.
func WithServiceBinding(format string) RunOption {
	return serviceBindingOption(format)
}

// apply retains the format outside the workflow input until request construction.
func (option serviceBindingOption) apply(start *runStart) {
	start.serviceBinding = string(option)
}
