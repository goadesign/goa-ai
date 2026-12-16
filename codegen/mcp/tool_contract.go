package codegen

import (
	"fmt"

	"goa.design/goa-ai/codegen/internal/mcpcontract"
	mcpexpr "goa.design/goa-ai/expr/mcp"
	"goa.design/goa-ai/internal/mcpinput"
	"goa.design/goa/v3/expr"
)

// ToolShape describes prepared tool values and ownership of the call lifecycle.
type ToolShape struct {
	// Arguments describes the values a caller sends in the MCP request.
	Arguments *expr.AttributeExpr
	// StructuredResult describes the domain value returned on completion.
	StructuredResult *expr.AttributeExpr
	// TaskExchange requires the caller to follow a task until completion.
	TaskExchange bool
}

// ToolContract returns the arguments and structured result used by the
// generated MCP tool. Call it during Goa generation after the MCP generator
// has prepared the service's transport bindings.
//
// URL-bound values, credentials, and the continuation supplied by the host
// are excluded from the arguments. Projected named arguments and structured
// results have their own identities so a caller can also declare the full types.
// When the service selects one of several result views at runtime, the result
// is a tagged union with "type" naming the view and "value" carrying its fields.
// Results made entirely of content and metadata yield an empty structured result.
//
// Errors report invalid argument or result projections, including invalid
// examples, result views, or exchange declarations. Treat the returned
// attributes as read-only because some fields share the authored declarations.
func ToolContract(tool *mcpexpr.ToolExpr) (ToolShape, error) {
	arguments, err := mcpinput.ClientArguments(tool.Method)
	if err != nil {
		return ToolShape{}, fmt.Errorf("tool %q arguments: %w", tool.Name, err)
	}
	result, err := mcpcontract.ClientResult(tool)
	if err != nil {
		return ToolShape{}, err
	}
	_, task := tool.Method.Meta[mcpinput.TaskExchangeMetaKey]
	return ToolShape{
		Arguments: arguments, StructuredResult: result, TaskExchange: task,
	}, nil
}
