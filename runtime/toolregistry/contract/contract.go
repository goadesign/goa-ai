// Package contract compiles generated registry declarations into local
// JSON codecs. Generated registry validation checks declaration structure. This package
// checks execution semantics and cross-field invariants;
// it does not reinterpret JSON schemas to recover design metadata.
package contract

import (
	"fmt"
	"maps"
	"slices"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
	"goa.design/goa-ai/runtime/toolserverdata"
)

type (
	// serverDataContract keeps each admitted kind's audience and compiled
	// validator independent from mutable specifications returned to callers.
	serverDataContract struct {
		audience string
		codec    tools.JSONCodec[any]
	}

	serverDataContracts map[string]serverDataContract
)

const agentKind = "agent"

// Compile returns an owned tool specification for one portable service or native Agent tool.
// Schema-only declarations and execution kinds requiring compiled integration
// are explicit errors; neither may lose policy metadata during discovery.
func Compile(declaration *genregistry.ToolSchema) (tools.ToolSpec, error) {
	if declaration == nil {
		return tools.ToolSpec{}, fmt.Errorf("tool declaration is required")
	}
	// Check the original declaration before compiling it so text and integer
	// constraints apply to the same values returned in the tool specification.
	if err := genregistry.ValidateToolSchemaValue(declaration); err != nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q declaration: %w", declaration.Name, err)
	}
	contract := declaration.ConsumerContract
	if contract == nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q has no generated consumer contract", declaration.Name)
	}
	if contract.Kind != "service" && contract.Kind != agentKind {
		return tools.ToolSpec{}, fmt.Errorf("tool %q requires compiled %s execution", declaration.Name, contract.Kind)
	}
	if contract.Confirmation != nil && contract.Result == nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q confirmation requires a result schema", declaration.Name)
	}
	if contract.ReplanOnTimeout && contract.Kind != agentKind {
		return tools.ToolSpec{}, fmt.Errorf("tool %q timeout recovery requires an agent tool", declaration.Name)
	}
	if contract.Kind == agentKind && contract.Agent == nil {
		return tools.ToolSpec{}, fmt.Errorf("agent tool %q requires an executor and immutable configuration", declaration.Name)
	}
	if contract.Kind != agentKind && contract.Agent != nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q declares an agent target for %s execution", declaration.Name, contract.Kind)
	}
	if len(declaration.SidecarSchema) != 0 {
		return tools.ToolSpec{}, fmt.Errorf("tool %q must declare server data in its consumer contract", declaration.Name)
	}
	search := tools.SearchDocument{Length: contract.Search.Length, Terms: maps.Clone(contract.Search.Terms)}
	if err := search.Validate(); err != nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q search document: %w", declaration.Name, err)
	}
	payload, err := compileType(declaration.PayloadSchema, contract.Payload)
	if err != nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q payload: %w", declaration.Name, err)
	}
	executionCodec, err := compileExecutionCodec(declaration.Name, declaration.ExecutionPayloadSchema, contract.Bounds, false)
	if err != nil {
		return tools.ToolSpec{}, fmt.Errorf("tool %q execution payload: %w", declaration.Name, err)
	}
	spec := tools.ToolSpec{
		Name:                   tools.Ident(declaration.Name),
		Search:                 search,
		Tags:                   slices.Clone(declaration.Tags),
		Payload:                payload,
		ExecutionPayloadSchema: slices.Clone(declaration.ExecutionPayloadSchema),
		ExecutionPayloadCodec:  executionCodec,
		ReplanOnTimeout:        contract.ReplanOnTimeout,
	}
	spec.RequiresUI = contract.RequiresUI
	if contract.TextOnly != nil {
		text := contract.TextOnly
		input, err := compileType(text.PayloadSchema, text.Payload)
		if err != nil {
			return tools.ToolSpec{}, fmt.Errorf("tool %q text-only arguments: %w", declaration.Name, err)
		}
		input.Codec = compileTextOnlyModelCodec(payload, input)
		search := tools.SearchDocument{Length: text.Search.Length, Terms: maps.Clone(text.Search.Terms)}
		if err := search.Validate(); err != nil {
			return tools.ToolSpec{}, err
		}
		execution, err := compileExecutionCodec(declaration.Name, text.ExecutionSchema, contract.Bounds, true)
		if err != nil {
			return tools.ToolSpec{}, fmt.Errorf("text-only execution schema: %w", err)
		}
		spec.TextOnly = &tools.ModelContract{Description: text.Description, Search: search, Payload: input, ExecutionSchema: slices.Clone(text.ExecutionSchema), ExecutionCodec: execution}
		if text.ResultReminder != nil {
			spec.TextOnly.ResultReminder = *text.ResultReminder
		}
	}
	if contract.Agent != nil {
		spec.IsAgentTool = true
		spec.AgentID = contract.Agent.Executor
	}
	if declaration.Description != nil {
		spec.Description = *declaration.Description
	}
	if contract.Meta != nil {
		spec.Meta = make(map[string][]string, len(contract.Meta))
		for key, values := range contract.Meta {
			spec.Meta[key] = slices.Clone(values)
		}
	}
	if contract.Result != nil {
		result, err := compileResultType(declaration.ResultSchema, contract.Bounds)
		if err != nil {
			return tools.ToolSpec{}, fmt.Errorf("tool %q result: %w", declaration.Name, err)
		}
		spec.Result, err = compileTypeMetadata(result, contract.Result)
		if err != nil {
			return tools.ToolSpec{}, fmt.Errorf("tool %q result: %w", declaration.Name, err)
		}
	}
	spec.Bounds = compileBounds(contract.Bounds)
	spec.Confirmation = compileConfirmation(contract.Confirmation)
	if contract.ResultReminder != nil {
		spec.ResultReminder = *contract.ResultReminder
	}
	if len(contract.ServerData) > 0 {
		contracts := make(serverDataContracts, len(contract.ServerData))
		for index, item := range contract.ServerData {
			if item == nil {
				return tools.ToolSpec{}, fmt.Errorf("tool %q server_data[%d]: item is required", declaration.Name, index)
			}
			dataType, err := contracts.add(item.Kind, item.Audience, item.NativeImage, item.Schema)
			if err != nil {
				return tools.ToolSpec{}, fmt.Errorf("tool %q server_data[%d] %q: %w", declaration.Name, index, item.Kind, err)
			}
			dataType, err = compileTypeMetadata(dataType, item.Type)
			if err != nil {
				return tools.ToolSpec{}, fmt.Errorf("tool %q server_data[%d] %q: %w", declaration.Name, index, item.Kind, err)
			}
			specItem := &tools.ServerDataSpec{
				Kind:        item.Kind,
				Audience:    tools.ServerDataAudience(item.Audience),
				NativeImage: item.NativeImage,
				Type:        dataType,
			}
			if item.Description != nil {
				specItem.Description = *item.Description
			}
			spec.ServerData = append(spec.ServerData, specItem)
		}
		spec.CanonicalizeServerData = contracts.canonicalize
	}
	return spec, nil
}

// compileType turns the supplied schema and field records into an executable
// type. Null field, branch, and path records return errors because they cannot
// identify executable metadata. The codec preserves exact JSON numbers.
func compileType(document []byte, metadata *genregistry.ToolTypeMetadata) (tools.TypeSpec, error) {
	result, err := compileSchemaType(document)
	if err != nil {
		return tools.TypeSpec{}, err
	}
	return compileTypeMetadata(result, metadata)
}

// compileTypeMetadata adds catalog fields without changing execution codecs.
func compileTypeMetadata(result tools.TypeSpec, metadata *genregistry.ToolTypeMetadata) (tools.TypeSpec, error) {
	result.SchemaWithoutRootExample = slices.Clone(metadata.SchemaWithoutRootExample)
	result.ExampleJSON = slices.Clone(metadata.ExampleJSON)
	if metadata.Name != nil {
		result.Name = *metadata.Name
	}
	for fieldIndex, field := range metadata.Fields {
		if field == nil {
			return tools.TypeSpec{}, fmt.Errorf("fields[%d]: field metadata is required", fieldIndex)
		}
		path, err := fieldPath(field.Path)
		if err != nil {
			return tools.TypeSpec{}, fmt.Errorf("fields[%d].path: %w", fieldIndex, err)
		}
		details := tools.FieldMetadata{
			Path:                path,
			DiscriminatorValues: slices.Clone(field.DiscriminatorValues),
		}
		if field.JSONType != nil {
			details.JSONType = *field.JSONType
		}
		if field.Description != nil {
			details.Description = *field.Description
		}
		for branchIndex, branch := range field.Branches {
			if branch == nil {
				return tools.TypeSpec{}, fmt.Errorf("fields[%d].branches[%d]: union branch is required", fieldIndex, branchIndex)
			}
			if tagged, ok := branch.Selection.AsTagged(); ok {
				path, err := fieldPath(tagged.Discriminator)
				if err != nil {
					return tools.TypeSpec{}, fmt.Errorf("fields[%d].branches[%d].discriminator: %w", fieldIndex, branchIndex, err)
				}
				details.Branches = append(details.Branches, tools.TaggedUnionBranch{
					Discriminator: path, Value: tagged.Value,
				})
			} else if untagged, ok := branch.Selection.AsUntagged(); ok {
				path, err := fieldPath(untagged.Path)
				if err != nil {
					return tools.TypeSpec{}, fmt.Errorf("fields[%d].branches[%d].path: %w", fieldIndex, branchIndex, err)
				}
				details.Branches = append(details.Branches, tools.UntaggedUnionBranch{
					Path: path, JSONKind: untagged.JSONKind, Index: untagged.Index,
				})
			} else {
				return tools.TypeSpec{}, fmt.Errorf("tool field has an unselected union requirement")
			}
		}
		result.Fields = append(result.Fields, details)
	}
	return result, nil
}

// fieldPath preserves the generated union distinction rather than splitting
// property names or guessing which strings represent collection entries.
func fieldPath(segments []*genregistry.ToolFieldPathSegment) ([]tools.FieldPathSegment, error) {
	var result []tools.FieldPathSegment
	for index, segment := range segments {
		if segment == nil {
			return nil, fmt.Errorf("segment[%d] is required", index)
		}
		if value, ok := segment.Segment.AsField(); ok {
			result = append(result, tools.FixedField(value))
		} else if _, ok := segment.Segment.AsElement(); ok {
			result = append(result, tools.DynamicField{})
		} else {
			return nil, fmt.Errorf("tool field path has an unselected segment")
		}
	}
	return result, nil
}

// canonicalize validates the common envelope and then checks every item
// against the kind and audience declared by the resolved tool.
func (contracts serverDataContracts) canonicalize(data rawjson.Message) (rawjson.Message, error) {
	return toolserverdata.Canonicalize(data, contracts.canonicalizeItem)
}

func (contracts serverDataContracts) canonicalizeItem(kind, audience string, data rawjson.Message) (string, rawjson.Message, error) {
	contract, ok := contracts[kind]
	if !ok {
		return "", nil, fmt.Errorf("server data kind %q is not declared by this tool", kind)
	}
	if audience != contract.audience {
		return "", nil, fmt.Errorf("server data kind %q has audience %q; expected %q", kind, audience, contract.audience)
	}
	value, err := contract.codec.FromJSON(data)
	if err != nil {
		return "", nil, err
	}
	encoded, err := contract.codec.ToJSON(value)
	if err != nil {
		return "", nil, err
	}
	return audience, rawjson.Message(encoded), nil
}
