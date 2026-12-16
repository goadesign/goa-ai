// These tests send untagged union arguments through the model request validator.
// Correction guidance uses the submitted JSON kind and the matching array index,
// so a different branch cannot supply its field type or description.
package model

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"goa.design/goa-ai/runtime/agent/tools"
)

func TestUntaggedUnionCorrectionSelectsJSONKindInsideArray(t *testing.T) {
	path := []tools.FieldPathSegment{tools.FixedField("items"), tools.DynamicField{}}
	fields := []tools.FieldMetadata{
		{
			Path:     append([]tools.FieldPathSegment{tools.FixedField("items"), tools.DynamicField{}}, tools.FixedField("label")),
			JSONType: "string", Description: "Object label",
			Branches: []tools.UnionBranch{tools.UntaggedUnionBranch{Path: path, JSONKind: "object"}},
		},
		{
			Path:     append([]tools.FieldPathSegment{tools.FixedField("items"), tools.DynamicField{}}, tools.DynamicField{}),
			JSONType: "integer", Description: "Whole item",
			Branches: []tools.UnionBranch{tools.UntaggedUnionBranch{Path: path, JSONKind: "array", Index: 1}},
		},
	}
	schema := `{"type":"object","properties":{"items":{"type":"array","items":{"oneOf":[{"type":"object","properties":{"label":{"type":"string"}},"required":["label"],"additionalProperties":false},{"type":"array","items":{"type":"integer"}}]}}},"required":["items"],"additionalProperties":false}`
	definition := arrayCorrectionDefinition(schema, fields)
	for _, test := range []struct{ name, payload, want string }{
		{"object field", `{"items":[{"label":7}]}`, `Field "items.*.label" must contain a JSON string. Field description: "Object label".`},
		{"missing object field", `{"items":[{}]}`, `Field "items.*.label" is required. Field description: "Object label".`},
		{"array item", `{"items":[["wrong"]]}`, `Field "items.*.*" must contain a JSON integer. Field description: "Whole item".`},
		{"independent array selections", `{"items":[{"label":"valid"},["wrong"]]}`, `Field "items.*.*" must contain a JSON integer. Field description: "Whole item".`},
		{"valid distinct branches", `{"items":[{"label":"valid"},[1,2]]}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			rejected := checkArrayCorrection(t, definition, test.payload, test.want)
			assert.Equal(t, test.want == "", rejected == nil)
		})
	}
}

func TestToolCorrectionCandidateForPathChecksIdenticalPathAndBranchPrefix(t *testing.T) {
	t.Run("rejects equal-specificity distinct dynamic patterns when branch counts differ", func(t *testing.T) {
		fields := []tools.FieldMetadata{
			{
				Path:        []tools.FieldPathSegment{tools.FixedField("labels"), tools.DynamicField{}, tools.FixedField("name")},
				JSONType:    "string",
				Description: "dynamic label",
			},
			{
				Path:        []tools.FieldPathSegment{tools.FixedField("labels"), tools.FixedField("room"), tools.DynamicField{}},
				JSONType:    "string",
				Description: "dynamic room field",
				Branches: []tools.UnionBranch{tools.TaggedUnionBranch{
					Discriminator: []tools.FieldPathSegment{tools.FixedField("kind")},
					Value:         "room",
				}},
			},
		}
		input := map[string]any{
			"kind": "room",
			"labels": map[string]any{
				"room": map[string]any{"name": 42},
			},
		}
		got := toolCorrectionCandidateForPath([]string{"labels", "room", "name"}, "must contain a JSON string.", input, fields)
		assert.True(t, got.unsupported)
	})

	t.Run("selects nested untagged union branch inside outer tagged union", func(t *testing.T) {
		outer := tools.TaggedUnionBranch{
			Discriminator: []tools.FieldPathSegment{tools.FixedField("target"), tools.FixedField("kind")},
			Value:         "scoped",
		}
		path := []tools.FieldPathSegment{tools.FixedField("target"), tools.FixedField("region")}
		container := tools.FieldMetadata{
			Path:        path,
			Description: "Target region key or list of region keys.",
			Branches:    []tools.UnionBranch{outer},
		}
		scalarBranch := tools.FieldMetadata{
			Path:        path,
			JSONType:    "string",
			Description: "Target region key.",
			Branches:    []tools.UnionBranch{outer, tools.UntaggedUnionBranch{Path: path, JSONKind: "string", Index: 0}},
		}
		arrayBranch := tools.FieldMetadata{
			Path:        path,
			JSONType:    "array",
			Description: "Non-empty list of target region keys.",
			Branches:    []tools.UnionBranch{outer, tools.UntaggedUnionBranch{Path: path, JSONKind: "array", Index: 1}},
		}
		input := map[string]any{
			"target": map[string]any{
				"kind":   "scoped",
				"region": []any{},
			},
		}
		for _, order := range [][]tools.FieldMetadata{
			{container, scalarBranch, arrayBranch},
			{arrayBranch, scalarBranch, container},
		} {
			got := toolCorrectionCandidateForPath([]string{"target", "region"}, "must contain at least 1 item.", input, order)
			assert.False(t, got.unsupported)
			assert.Equal(t, "array", got.field.JSONType)
			assert.Equal(t, "Non-empty list of target region keys.", got.field.Description)
		}
	})
}
