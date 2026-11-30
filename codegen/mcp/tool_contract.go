// Package codegen exposes the prepared MCP tool shapes to Goa plugins.
package codegen

import (
	"goa.design/goa-ai/codegen/internal/mcpcontract"
	mcpexpr "goa.design/goa-ai/expr/mcp"
	"goa.design/goa/v3/expr"
)

// ToolContract returns the arguments and structured result used by the
// generated MCP tool. Call it during Goa generation after the MCP generator
// has prepared the service's transport bindings. Keep the returned attributes
// read-only because they can share the evaluated service's declarations.
func ToolContract(tool *mcpexpr.ToolExpr) (arguments, result *expr.AttributeExpr, err error) {
	return mcpcontract.ToolContract(tool)
}
