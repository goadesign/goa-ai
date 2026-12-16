// Package model derives replacement guidance from the advertised tool input
// contract. Guidance describes constraints, not the next workflow action; the
// runtime owns whether a replacement may call tools or finish. Guidance may
// repeat advertised schema text and validated examples,
// but never submitted values, dynamic map keys, array indexes, undeclared
// fields, or call IDs.
package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"goa.design/goa-ai/runtime/agent/internal/correction"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

const (
	advertisedToolInputCorrection    = "The previous tool call did not match its advertised input schema."
	jsonArrayType                    = "array"
	jsonStringType                   = "string"
	malformedToolArgumentsCorrection = "The previous tool call arguments were not valid JSON. Tool arguments must be one JSON object matching the advertised input schema."
)

type (
	// toolCorrectionCandidate is one instruction derived from advertised field
	// metadata and one structured JSON Schema failure.
	toolCorrectionCandidate struct {
		field       tools.FieldMetadata
		constraint  string
		unsupported bool
	}

	// fieldPathMatch binds each dynamic segment in field metadata to the
	// corresponding array index or map key in the submitted JSON path.
	fieldPathMatch struct {
		field    tools.FieldMetadata
		actual   []string
		bindings map[int]string
	}
)

// appendToolInputExample makes one rejection self-contained using the example
// already validated when this tool input was constructed. The example teaches
// argument structure, not the values or union branch the caller must choose.
// Advisory examples that do not fit are omitted whole; validation is unchanged.
func appendToolInputExample(text string, example rawjson.Message) string {
	const instruction = "\nExample illustrates structure; use values and a valid variant appropriate to the request:\n"
	if len(example) == 0 || len(text)+len(instruction)+len(example) > correction.MaxBytes {
		return text
	}
	return text + instruction + string(example)
}

// toolFieldCorrection reports independently identified field problems. Unknown
// or ambiguous problems do not erase useful guidance for other fields.
func toolFieldCorrection(err error, payload rawjson.Message, fields []tools.FieldMetadata) string {
	if len(fields) == 0 {
		return advertisedToolInputCorrection
	}
	var codecErr *tools.ValidationError
	if errors.As(err, &codecErr) {
		return formatToolCorrections(codecToolCorrectionCandidates(err, fields))
	}
	var schemaErr *jsonschema.ValidationError
	if !errors.As(err, &schemaErr) {
		return advertisedToolInputCorrection
	}
	input, err := decodeCorrectionInput(payload)
	if err != nil {
		return advertisedToolInputCorrection
	}
	return formatToolCorrections(collectToolCorrectionCandidates(schemaErr, input, fields))
}

// codecToolCorrectionCandidates visits wrapped and joined codec rejections.
// Only generated field metadata supplies names and descriptions to the model.
func codecToolCorrectionCandidates(err error, fields []tools.FieldMetadata) []toolCorrectionCandidate {
	// Inspect this exact node so every error leaf contributes guidance or
	// an omission notice, including typed-nil and empty validation errors.
	//nolint:errorlint
	failure, ok := err.(*tools.ValidationError)
	if !ok {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) == 0 {
				return []toolCorrectionCandidate{{unsupported: true}}
			}
			candidates := make([]toolCorrectionCandidate, 0, len(causes))
			for _, cause := range causes {
				candidates = append(candidates, codecToolCorrectionCandidates(cause, fields)...)
			}
			return candidates
		}
		if cause := errors.Unwrap(err); cause != nil {
			return codecToolCorrectionCandidates(cause, fields)
		}
		return []toolCorrectionCandidate{{unsupported: true}}
	}
	if failure == nil {
		return []toolCorrectionCandidate{{unsupported: true}}
	}
	issues := failure.Issues()
	if len(issues) == 0 {
		return []toolCorrectionCandidate{{unsupported: true}}
	}
	candidates := make([]toolCorrectionCandidate, 0, len(issues))
	for _, issue := range issues {
		if issue.Constraint == "unknown_field" {
			candidates = append(candidates, toolCorrectionCandidate{unsupported: true})
			continue
		}
		field, ok := tools.LookupFieldMetadata(fields, issue.Field)
		// Codec issue paths may name submitted collection keys. Only
		// generated names and unambiguous, non-union descriptions are safe
		// here; schema validation owns branch-specific guidance.
		if !ok || len(field.Branches) > 0 {
			candidates = append(candidates, toolCorrectionCandidate{unsupported: true})
			continue
		}
		var constraint string
		switch issue.Constraint {
		case "invalid_enum_value":
			constraint = "must use an allowed value."
		case "missing_field":
			constraint = "is required."
		default:
			constraint = "must match its advertised input contract."
		}
		candidates = append(candidates, toolCorrectionCandidate{field: field, constraint: constraint})
	}
	return candidates
}

// collectToolCorrectionCandidates follows the selected branch of each union
// and groups of independently required constraints. Alternative schemas,
// candidate array matches and property-name checks must not become instructions
// to change every corresponding field value.
func collectToolCorrectionCandidates(
	err *jsonschema.ValidationError,
	input any,
	fields []tools.FieldMetadata,
) []toolCorrectionCandidate {
	switch err.ErrorKind.(type) {
	case *kind.OneOf:
		return unionToolCorrectionCandidates(err, input, fields)
	case *kind.Schema, *kind.Group, *kind.Reference, *kind.AllOf:
		var candidates []toolCorrectionCandidate
		for _, cause := range err.Causes {
			candidates = append(candidates, collectToolCorrectionCandidates(cause, input, fields)...)
		}
		return candidates
	}
	return toolCorrectionCandidatesForError(err, input, fields)
}

// unionToolCorrectionCandidates follows the branch selected by a declared string
// discriminator or untagged JSON kind. Missing or unknown string discriminators
// receive their advertised choices; unrelated field values never select a branch.
func unionToolCorrectionCandidates(
	err *jsonschema.ValidationError,
	input any,
	fields []tools.FieldMetadata,
) []toolCorrectionCandidate {
	unsupported := []toolCorrectionCandidate{{unsupported: true}}
	if index, selected := untaggedUnionBranchIndex(err.InstanceLocation, input, fields); selected {
		if index < 0 || index >= len(err.Causes) {
			return unsupported
		}
		return collectToolCorrectionCandidates(err.Causes[index], input, fields)
	}
	var selected fieldPathMatch
	found := false
	for _, field := range fields {
		if len(field.DiscriminatorValues) == 0 || len(field.Path) != len(err.InstanceLocation)+1 {
			continue
		}
		path := append(slices.Clone(err.InstanceLocation), "")
		match, ok := matchFieldPath(field, path)
		if !ok {
			continue
		}
		last, fixed := field.Path[len(field.Path)-1].(tools.FixedField)
		if !fixed {
			continue
		}
		match.actual[len(match.actual)-1] = string(last)
		if !unionBranchesMatch(match, input) {
			continue
		}
		if found {
			return unsupported
		}
		selected = match
		found = true
	}
	if !found {
		return unsupported
	}
	value, present := jsonValueAt(input, selected.actual)
	discriminator, isString := value.(string)
	if index := slices.Index(selected.field.DiscriminatorValues, discriminator); isString && index >= 0 {
		if index >= len(err.Causes) {
			return unsupported
		}
		return collectToolCorrectionCandidates(err.Causes[index], input, fields)
	}
	// A missing child property is meaningful only inside an object. Keep the
	// existing validator feedback when the union value itself has another type.
	container, _ := jsonValueAt(input, err.InstanceLocation)
	if _, object := container.(map[string]any); !object || selected.field.JSONType != jsonStringType {
		return unsupported
	}
	values, marshalErr := json.Marshal(selected.field.DiscriminatorValues)
	if marshalErr != nil {
		return unsupported
	}
	constraint := fmt.Sprintf("must be one of these JSON strings: %s.", values)
	if !present {
		constraint = "is required and " + constraint
	} else if !isString {
		constraint = fmt.Sprintf("must contain a JSON string from these values: %s.", values)
	}
	return []toolCorrectionCandidate{{
		field: selected.field, constraint: constraint,
	}, {unsupported: true}}
}

// untaggedUnionBranchIndex uses generated branch requirements at this exact JSON
// path. Enclosing union requirements and bound collection indexes must match
// before a branch can select its position in the validator's diagnostic list.
func untaggedUnionBranchIndex(path []string, input any, fields []tools.FieldMetadata) (int, bool) {
	selected := -1
	for _, field := range fields {
		for index, requirement := range field.Branches {
			branch, untagged := requirement.(tools.UntaggedUnionBranch)
			if !untagged || len(branch.Path) != len(path) {
				continue
			}
			candidate := tools.FieldMetadata{Path: branch.Path, Branches: field.Branches[:index+1]}
			match, found := matchFieldPath(candidate, path)
			if !found || !unionBranchesMatch(match, input) {
				continue
			}
			if selected >= 0 && selected != branch.Index {
				return -1, false
			}
			selected = branch.Index
		}
	}
	return selected, selected >= 0
}

// toolCorrectionCandidatesForError converts one validator leaf into a safe
// instruction or an unsupported marker that participates in ambiguity checks.
func toolCorrectionCandidatesForError(
	err *jsonschema.ValidationError,
	input any,
	fields []tools.FieldMetadata,
) []toolCorrectionCandidate {
	switch failure := err.ErrorKind.(type) {
	case *kind.Required:
		candidates := make([]toolCorrectionCandidate, 0, len(failure.Missing))
		for _, field := range failure.Missing {
			path := append(slices.Clone(err.InstanceLocation), field)
			candidates = append(candidates, toolCorrectionCandidateForPath(
				path,
				"is required.",
				input,
				fields,
			))
		}
		return candidates
	case *kind.Type:
		candidate := toolCorrectionCandidateForPath(
			err.InstanceLocation,
			"",
			input,
			fields,
		)
		if candidate.unsupported || !slices.Contains(failure.Want, candidate.field.JSONType) {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		candidate.constraint = fmt.Sprintf("must contain a JSON %s.", candidate.field.JSONType)
		return []toolCorrectionCandidate{candidate}
	case *kind.MaxLength:
		candidate := toolCorrectionCandidateForPath(err.InstanceLocation, "", input, fields)
		if candidate.unsupported || candidate.field.JSONType != jsonStringType {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		candidate.constraint = fmt.Sprintf("must contain at most %d characters.", failure.Want)
		return []toolCorrectionCandidate{candidate}
	case *kind.MinItems:
		candidate := toolCorrectionCandidateForPath(err.InstanceLocation, "", input, fields)
		if candidate.unsupported || candidate.field.JSONType != jsonArrayType {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		candidate.constraint = fmt.Sprintf("must contain at least %d items.", failure.Want)
		return []toolCorrectionCandidate{candidate}
	case *kind.MaxItems:
		candidate := toolCorrectionCandidateForPath(err.InstanceLocation, "", input, fields)
		if candidate.unsupported || candidate.field.JSONType != jsonArrayType {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		candidate.constraint = fmt.Sprintf("must contain at most %d items.", failure.Want)
		return []toolCorrectionCandidate{candidate}
	case *kind.Enum:
		candidate := toolCorrectionCandidateForPath(
			err.InstanceLocation,
			"",
			input,
			fields,
		)
		if candidate.unsupported || len(candidate.field.DiscriminatorValues) > 0 {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		values, marshalErr := json.Marshal(failure.Want)
		if marshalErr != nil {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		candidate.constraint = fmt.Sprintf("must contain one of these JSON values: %s.", values)
		return []toolCorrectionCandidate{candidate}
	case *kind.AdditionalProperties:
		candidate := toolCorrectionCandidateForPath(
			err.InstanceLocation,
			"",
			input,
			fields,
		)
		if len(failure.Properties) == 0 || candidate.unsupported || candidate.field.JSONType != jsonObjectType {
			candidate.unsupported = true
			return []toolCorrectionCandidate{candidate}
		}
		candidate.constraint = "contains an undeclared field."
		return []toolCorrectionCandidate{candidate}
	default:
		return []toolCorrectionCandidate{{unsupported: true}}
	}
}

// toolCorrectionCandidateForPath resolves one validator path against the field
// records whose union branches match the submitted value.
func toolCorrectionCandidateForPath(
	path []string,
	constraint string,
	input any,
	fields []tools.FieldMetadata,
) toolCorrectionCandidate {
	var selected *tools.FieldMetadata
	selectedDynamicSegments := 0
	for _, field := range fields {
		match, ok := matchFieldPath(field, path)
		if !ok || !unionBranchesMatch(match, input) {
			continue
		}
		dynamicSegments := dynamicFieldCount(field.Path)
		if selected != nil && dynamicSegments > selectedDynamicSegments {
			continue
		}
		if selected == nil || dynamicSegments < selectedDynamicSegments {
			copy := field
			selected = &copy
			selectedDynamicSegments = dynamicSegments
			continue
		}
		if tools.IsUnionContainerOf(*selected, field) {
			copy := field
			selected = &copy
			continue
		}
		if tools.IsUnionContainerOf(field, *selected) {
			continue
		}
		if !slices.Equal(selected.Path, field.Path) ||
			selected.JSONType != field.JSONType ||
			selected.Description != field.Description {
			return toolCorrectionCandidate{unsupported: true}
		}
	}
	if selected == nil {
		return toolCorrectionCandidate{unsupported: true}
	}
	return toolCorrectionCandidate{
		field:      *selected,
		constraint: constraint,
	}
}

func dynamicFieldCount(path []tools.FieldPathSegment) int {
	count := 0
	for _, segment := range path {
		if _, dynamic := segment.(tools.DynamicField); dynamic {
			count++
		}
	}
	return count
}

// matchFieldPath compares typed generated segments with a validator path and
// records the submitted value for every dynamic segment.
func matchFieldPath(field tools.FieldMetadata, actual []string) (fieldPathMatch, bool) {
	if len(field.Path) != len(actual) {
		return fieldPathMatch{}, false
	}
	match := fieldPathMatch{
		field:    field,
		actual:   slices.Clone(actual),
		bindings: make(map[int]string),
	}
	for index, segment := range field.Path {
		switch value := segment.(type) {
		case tools.FixedField:
			if string(value) != actual[index] && actual[index] != "" {
				return fieldPathMatch{}, false
			}
		case tools.DynamicField:
			match.bindings[index] = actual[index]
		default:
			return fieldPathMatch{}, false
		}
	}
	return match, true
}

// unionBranchesMatch resolves the union paths using the array indexes or map
// keys bound for the invalid field. Only the selected string or JSON-kind branch
// supplies correction guidance; fields from other branches remain excluded.
func unionBranchesMatch(match fieldPathMatch, input any) bool {
	for _, branch := range match.field.Branches {
		var selectionPath []tools.FieldPathSegment
		switch branch := branch.(type) {
		case tools.TaggedUnionBranch:
			selectionPath = branch.Discriminator
		case tools.UntaggedUnionBranch:
			selectionPath = branch.Path
		default:
			panic(fmt.Sprintf("unknown generated union requirement %T", branch))
		}
		path := make([]string, len(selectionPath))
		for index, segment := range selectionPath {
			switch value := segment.(type) {
			case tools.FixedField:
				path[index] = string(value)
			case tools.DynamicField:
				bound, ok := match.bindings[index]
				if !ok {
					return false
				}
				path[index] = bound
			default:
				return false
			}
		}
		value, ok := jsonValueAt(input, path)
		if !ok {
			return false
		}
		switch branch := branch.(type) {
		case tools.TaggedUnionBranch:
			if value != branch.Value {
				return false
			}
		case tools.UntaggedUnionBranch:
			var kind string
			switch value.(type) {
			case string:
				kind = jsonStringType
			case json.Number:
				kind = "number"
			case bool:
				kind = "boolean"
			case []any:
				kind = jsonArrayType
			case map[string]any:
				kind = "object"
			}
			if kind != branch.JSONKind {
				return false
			}
		}
	}
	return true
}

// formatToolCorrections sorts and deduplicates complete field instructions.
// Different instructions for one displayed path are withheld: replacing array
// indexes and map keys with * can hide which selected union member each needs.
// Oversized instructions are omitted whole, with an explicit notice; descriptions
// and enum values are never cut into partial text or JSON.
func formatToolCorrections(candidates []toolCorrectionCandidate) string {
	const omission = " Other schema errors are not detailed here."
	byPath := make(map[string]string)
	ambiguous := make(map[string]bool)
	omitted := false
	for _, candidate := range candidates {
		if candidate.unsupported {
			omitted = true
			continue
		}
		path := tools.FieldPathString(candidate.field.Path)
		text := fmt.Sprintf("Field %q %s", path, candidate.constraint)
		if candidate.field.Description != "" {
			text += fmt.Sprintf(" Field description: %q.", candidate.field.Description)
		}
		if previous, found := byPath[path]; found && previous != text {
			ambiguous[path] = true
			omitted = true
		}
		byPath[path] = text
	}
	paths := make([]string, 0, len(byPath))
	for path := range byPath {
		if !ambiguous[path] {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	blocks := make([]string, 0, len(paths))
	for _, path := range paths {
		blocks = append(blocks, byPath[path])
	}
	var suffix string
	if omitted {
		suffix = omission
	}
	text := strings.Join(blocks, "\n")
	if len(text)+len(suffix) > correction.MaxBytes {
		suffix = omission
		kept := blocks[:0]
		size := len(suffix)
		for _, block := range blocks {
			separator := 0
			if len(kept) > 0 {
				separator = 1
			}
			if size+separator+len(block) <= correction.MaxBytes {
				kept = append(kept, block)
				size += separator + len(block)
			}
		}
		text = strings.Join(kept, "\n")
	}
	if text == "" {
		return advertisedToolInputCorrection
	}
	return text + suffix
}

func decodeCorrectionInput(payload rawjson.Message) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var input any
	if err := decoder.Decode(&input); err != nil {
		return nil, err
	}
	return input, nil
}

func jsonValueAt(input any, path []string) (any, bool) {
	value := input
	for _, segment := range path {
		switch current := value.(type) {
		case map[string]any:
			var ok bool
			value, ok = current[segment]
			if !ok {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(segment)
			if err != nil || index < 0 || index >= len(current) {
				return nil, false
			}
			value = current[index]
		default:
			return nil, false
		}
	}
	return value, true
}
