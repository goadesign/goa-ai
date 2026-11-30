// Package mcpcontract separates authored presentation and host metadata from
// structured results. Every model consumer receives the same remaining fields
// and view selection as its structured JSON contract.
package mcpcontract

import (
	"fmt"

	mcpexpr "goa.design/goa-ai/expr/mcp"
	"goa.design/goa-ai/internal/mcpinput"
	"goa.design/goa/v3/expr"
)

// ToolContract selects both sides of one prepared tool for its transport and
// generated clients. Native service methods retain their original contract.
func ToolContract(tool *mcpexpr.ToolExpr) (arguments, result *expr.AttributeExpr, err error) {
	arguments, err = mcpinput.Arguments(tool.Method)
	if err != nil {
		return nil, nil, fmt.Errorf("tool %q arguments: %w", tool.Name, err)
	}
	result, err = ToolResult(tool)
	if err != nil {
		return nil, nil, err
	}
	return arguments, result, nil
}

// ToolResult returns the structured result advertised by one tool. The selected
// content and host metadata fields are absent from each selected view, so
// private values cannot enter the model through ordinary result JSON.
func ToolResult(tool *mcpexpr.ToolExpr) (*expr.AttributeExpr, error) {
	return toolResult(tool, expr.UserType.Dup)
}

// ClientResult gives filtered named structures their own Go declarations so
// one caller package can also declare the unfiltered result.
func ClientResult(tool *mcpexpr.ToolExpr) (*expr.AttributeExpr, error) {
	identity := expr.MethodResultExampleIdentity(tool.Method)
	return toolResult(tool, func(source expr.UserType, definition *expr.AttributeExpr) expr.UserType {
		return expr.NewGeneratedUserType(source.Name()+"StructuredResult", definition, identity.Member(source.ID()))
	})
}

// StructuredResult removes the authored presentation and host metadata fields
// from one completed result or selected view. All model consumers use these
// same remaining fields, examples, constraints and original type locations.
func StructuredResult(tool *mcpexpr.ToolExpr, result *expr.AttributeExpr) (*expr.AttributeExpr, error) {
	return structuredResult(tool, result, expr.UserType.Dup)
}

// toolResult selects the result on completion before applying the structural
// projection independently to each authored view.
func toolResult(
	tool *mcpexpr.ToolExpr, declare func(expr.UserType, *expr.AttributeExpr) expr.UserType,
) (*expr.AttributeExpr, error) {
	result, err := Result(tool.Method)
	if err != nil || tool.ContentField == "" && tool.MetadataField == "" {
		return result, err
	}
	if union := expr.AsUnion(result.Type); union != nil {
		selected := *union
		selected.Values = make([]*expr.NamedAttributeExpr, len(union.Values))
		for index, branch := range union.Values {
			value, err := structuredResult(tool, branch.Attribute, declare)
			if err != nil {
				return nil, err
			}
			selected.Values[index] = &expr.NamedAttributeExpr{Name: branch.Name, Attribute: value}
		}
		attribute := *result
		attribute.Type = &selected
		return &attribute, nil
	}
	selected, err := structuredResult(tool, result, declare)
	if err != nil {
		return nil, err
	}
	if len(*expr.AsObject(selected.Type)) == 0 {
		return &expr.AttributeExpr{Type: expr.Empty}, nil
	}
	return selected, nil
}

// structuredResult removes presentation and host metadata in a single pass.
func structuredResult(
	tool *mcpexpr.ToolExpr, result *expr.AttributeExpr,
	declare func(expr.UserType, *expr.AttributeExpr) expr.UserType,
) (*expr.AttributeExpr, error) {
	var names []string
	for _, name := range []string{tool.ContentField, tool.MetadataField} {
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return result, nil
	}
	return withoutFields(result, names, declare)
}
