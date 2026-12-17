package runtime

// Saved calls describe work that already happened. Before constructing today's
// page actions, this file removes finished historical chains and keeps an open
// earlier chain only while today's contracts can still build its next page.
// Outputs produced by this run always reach strict continuation validation.

import (
	"errors"
	"fmt"

	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/tools"
)

// selectHistoricalContinuations closes saved chains before checking current
// contracts. Outputs of this run still receive current validation, including a
// final page. Outputs from an earlier run, including those a checkpoint
// retained, completed there: a chain stays selectable only while those saved
// inputs still fit today's contracts and, for a chain this run has not
// continued, while its next page remains executable. A changed or removed
// declaration closes the chain exactly as on a later turn, even after this run
// continued it with a page accepted before the change.
func (r *Runtime) selectHistoricalContinuations(input *resolvedPlanActivityInput, outputs []*planner.ToolOutput, specs map[tools.Ident]tools.ToolSpec) ([]*planner.ToolOutput, error) {
	chains, keys, err := historicalPagingChains(outputs)
	if err != nil {
		return nil, err
	}
	eligible := make(map[string]bool, len(chains))
	for key, chain := range chains {
		head := chain[len(chain)-1]
		open := head.Bounds != nil && head.Bounds.NextCursor != nil
		var currentChain, earlier bool
		for _, output := range chain {
			if output.CallRunID != input.RunID && output.ResultRunID != input.RunID {
				earlier = true
				continue
			}
			currentChain = true
			call := ToolCall{Name: output.Name, ToolCallID: output.ToolCallID, Registry: output.Registry}
			spec, exists, err := lookupCallSpec(call, r)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, fmt.Errorf("runtime: current paging output references unregistered tool %q", output.Name)
			}
			if err := validateToolBoundsContract(spec, call, false, output.Bounds); err != nil {
				return nil, err
			}
		}
		if currentChain {
			eligible[key] = true
			if earlier && head.Registry == nil {
				_, _, eligible[key], err = historicalPagingContracts(chain, specs)
				if err != nil {
					return nil, err
				}
			}
			continue
		}
		if !open {
			continue
		}
		eligible[key] = true
		if head.Registry != nil {
			// Registered calls retain their exact old contracts. The action
			// builder checks those contracts and current authorization.
			continue
		}
		eligible[key], err = historicalPagingExecutable(chain, specs)
		if err != nil {
			return nil, err
		}
	}
	selected := make([]*planner.ToolOutput, 0, len(outputs))
	for _, output := range outputs {
		if output.Failure != nil || eligible[keys[output]] {
			selected = append(selected, output)
		}
	}
	return selected, nil
}

// historicalPagingExecutable uses the current source and page contracts to
// build the actual next request. Changed arguments make an old action unavailable;
// inconsistent saved relationships and broken codecs still return an error.
func historicalPagingExecutable(outputs []*planner.ToolOutput, specs map[tools.Ident]tools.ToolSpec) (bool, error) {
	source, continuation, fits, err := historicalPagingContracts(outputs, specs)
	if err != nil || !fits {
		return false, err
	}
	states, err := continuationStates(continuation, source, outputs)
	if err != nil {
		return false, err
	}
	for _, state := range states {
		if _, err := continuationPayload(continuation, state); err != nil {
			var mismatch continuationInputMismatch
			if errors.As(err, &mismatch) {
				return false, nil
			}
			return false, err
		}
	}
	return len(states) != 0, nil
}

// historicalPagingContracts returns today's source and page contracts for a
// saved chain. fits is false when either declaration is missing or no longer
// pages, or when a saved input no longer decodes with today's contract; broken
// declarations still return an error.
func historicalPagingContracts(outputs []*planner.ToolOutput, specs map[tools.Ident]tools.ToolSpec) (source, continuation tools.ToolSpec, fits bool, err error) {
	source, exists := specs[outputs[0].Name]
	if !exists || source.Bounds == nil || source.Bounds.Paging == nil {
		return source, continuation, false, nil
	}
	continuation, exists = specs[source.Bounds.Paging.ContinueTool]
	if !exists {
		return source, continuation, false, nil
	}
	composed, err := isComposedContinuationSpec(continuation)
	if err != nil {
		return source, continuation, false, err
	}
	if !composed && !isDedicatedContinuationSpec(continuation) {
		return source, continuation, false, nil
	}
	for _, output := range outputs {
		if !isContinuationOutput(continuation, output.Name) {
			return source, continuation, false, nil
		}
		spec := source
		if output.Name == continuation.Name {
			spec = continuation
		}
		if _, err := spec.ExecutionPayloadCodec.FromJSON(output.Payload); err != nil {
			return source, continuation, false, nil //nolint:nilerr // An old input that no longer fits closes its chain.
		}
	}
	return source, continuation, true, nil
}
