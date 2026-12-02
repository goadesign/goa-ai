// Package contract restores service execution schemas from saved bindings.
// Complete declarations and saved execution records use the same codec rules.
package contract

import (
	"errors"
	"fmt"
	"slices"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/toolregistry/schema"
)

// SelectExecution applies the text-only restriction to a complete declaration.
// A selected execution record must not pass through this function a second time.
func SelectExecution(spec tools.ToolSpec, textOnly bool) (tools.ToolSpec, error) {
	if !textOnly {
		return spec, nil
	}
	if spec.RequiresUI || spec.Confirmation != nil || spec.TextOnly == nil {
		return tools.ToolSpec{}, errors.New("operation requires UI or has no generated text-only contract")
	}
	return spec.ForTextOnly(), nil
}

// CompileServiceExecution restores one selected service execution contract.
// The result has no model contract and cannot be used as a catalog declaration.
func CompileServiceExecution(saved *genregistry.ServiceExecutionSelection) (tools.ToolSpec, error) {
	if saved == nil {
		return tools.ToolSpec{}, fmt.Errorf("service execution selection is required")
	}
	if err := genregistry.ValidateServiceExecutionSelectionValue(saved); err != nil {
		return tools.ToolSpec{}, fmt.Errorf("service execution selection: %w", err)
	}
	name := tools.Ident(saved.Tool)
	if name.Toolset() == "" || name.Tool() == "" {
		return tools.ToolSpec{}, fmt.Errorf("service operation %q must be qualified", name)
	}
	textOnly := saved.Mode == "text_only"
	if textOnly && saved.Confirmation != nil {
		return tools.ToolSpec{}, fmt.Errorf("text-only service execution cannot require confirmation")
	}
	if saved.Confirmation != nil && len(saved.ResultSchema) == 0 {
		return tools.ToolSpec{}, errors.New("service execution confirmation requires a result schema")
	}
	codec, err := compileExecutionCodec(saved.Tool, saved.ArgumentsSchema, saved.Bounds, textOnly)
	if err != nil {
		return tools.ToolSpec{}, fmt.Errorf("service execution arguments: %w", err)
	}
	spec := tools.ToolSpec{
		Name:                   name,
		ExecutionPayloadSchema: slices.Clone(saved.ArgumentsSchema),
		ExecutionPayloadCodec:  codec,
		Bounds:                 compileBounds(saved.Bounds),
		Confirmation:           compileConfirmation(saved.Confirmation),
	}
	if len(saved.ResultSchema) != 0 {
		spec.Result, err = compileResultType(saved.ResultSchema, saved.Bounds)
		if err != nil {
			return tools.ToolSpec{}, fmt.Errorf("service execution result: %w", err)
		}
	}
	if len(saved.ServerData) != 0 {
		contracts := make(serverDataContracts, len(saved.ServerData))
		for index, item := range saved.ServerData {
			dataType, err := contracts.add(item.Kind, item.Audience, item.NativeImage, item.Schema)
			if err != nil {
				return tools.ToolSpec{}, fmt.Errorf("service execution server_data[%d]: %w", index, err)
			}
			spec.ServerData = append(spec.ServerData, &tools.ServerDataSpec{
				Kind: item.Kind, Audience: tools.ServerDataAudience(item.Audience),
				NativeImage: item.NativeImage, Type: dataType,
			})
		}
		spec.CanonicalizeServerData = contracts.canonicalize
	}
	return spec, nil
}

// compileExecutionCodec applies the selected input schema and text-only defaults.
// A self-continuing tool uses the same cursor branches in both saved formats.
func compileExecutionCodec(name string, document []byte, bounds *genregistry.ToolBounds, textOnly bool) (tools.JSONCodec[any], error) {
	cursorField := ""
	if bounds != nil && bounds.Paging != nil {
		paging := bounds.Paging
		if paging.ContinueTool != nil && *paging.ContinueTool == name && (paging.SourceTool == nil || *paging.SourceTool == "") {
			composed, err := schema.PagingComposition(document, paging.CursorField)
			if err != nil {
				return tools.JSONCodec[any]{}, fmt.Errorf("tool %q paging execution: %w", name, err)
			}
			if composed {
				cursorField = paging.CursorField
			}
		}
	}
	if textOnly {
		return compileTextOnlyExecutionCodec(document, cursorField)
	}
	return schema.Codec(document)
}

// compileSchemaType builds the execution portion of one value type.
func compileSchemaType(document []byte) (tools.TypeSpec, error) {
	codec, err := schema.Codec(document)
	if err != nil {
		return tools.TypeSpec{}, err
	}
	return tools.TypeSpec{Schema: slices.Clone(document), Codec: codec}, nil
}

// compileResultType preserves plain and bounded result encodings.
func compileResultType(document []byte, bounds *genregistry.ToolBounds) (tools.TypeSpec, error) {
	result, err := compileSchemaType(document)
	if err != nil {
		return tools.TypeSpec{}, err
	}
	if bounds != nil {
		result.Codec, err = compileBoundedResultCodec(document, bounds)
		if err != nil {
			return tools.TypeSpec{}, err
		}
	}
	return result, nil
}

// add validates one server data kind and records its codec and audience.
func (contracts serverDataContracts) add(kind, audience string, nativeImage bool, document []byte) (tools.TypeSpec, error) {
	if nativeImage && audience != "evidence" {
		return tools.TypeSpec{}, fmt.Errorf("native image %q requires evidence audience", kind)
	}
	if _, exists := contracts[kind]; exists {
		return tools.TypeSpec{}, fmt.Errorf("repeated server data kind %q", kind)
	}
	dataType, err := compileSchemaType(document)
	if err != nil {
		return tools.TypeSpec{}, err
	}
	contracts[kind] = serverDataContract{audience: audience, codec: dataType.Codec}
	return dataType, nil
}

// compileBounds preserves the declared result and cursor contract.
func compileBounds(bounds *genregistry.ToolBounds) *tools.BoundsSpec {
	if bounds == nil {
		return nil
	}
	result := &tools.BoundsSpec{}
	if paging := bounds.Paging; paging != nil {
		result.Paging = &tools.PagingSpec{
			RetainedFields: slices.Clone(paging.RetainedFields),
			CursorField:    paging.CursorField, NextCursorField: paging.NextCursorField,
		}
		if paging.ContinueTool != nil {
			result.Paging.ContinueTool = tools.Ident(*paging.ContinueTool)
		}
		if paging.SourceTool != nil {
			result.Paging.SourceTool = tools.Ident(*paging.SourceTool)
		}
	}
	return result
}

// compileConfirmation preserves the provider's approval and denial templates.
func compileConfirmation(confirmation *genregistry.ToolConfirmation) *tools.ConfirmationSpec {
	if confirmation == nil {
		return nil
	}
	result := &tools.ConfirmationSpec{
		PromptTemplate:       confirmation.PromptTemplate,
		DeniedResultTemplate: confirmation.DeniedResultTemplate,
	}
	if confirmation.Title != nil {
		result.Title = *confirmation.Title
	}
	return result
}
