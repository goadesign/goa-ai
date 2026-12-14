package tools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLookupFieldMetadata(t *testing.T) {
	metadata := []FieldMetadata{
		{Path: []FieldPathSegment{FixedField("labels"), DynamicField{}, FixedField("name")}, Description: "map name"},
		{Path: []FieldPathSegment{FixedField("labels"), DynamicField{}}, Description: "map value"},
		{Path: []FieldPathSegment{FixedField("labels"), FixedField("fixed")}, Description: "exact"},
	}

	value, ok := LookupFieldMetadata(metadata, "labels.room.name")
	require.True(t, ok)
	require.Equal(t, "map name", value.Description)

	value, ok = LookupFieldMetadata(metadata, "/labels/fixed")
	require.True(t, ok)
	require.Equal(t, "exact", value.Description)

	value, ok = LookupFieldMetadata(metadata, "/labels/room~1east/name")
	require.True(t, ok)
	require.Equal(t, "map name", value.Description)

	value, ok = LookupFieldMetadata(metadata, "/labels/room~0east")
	require.True(t, ok)
	require.Equal(t, "map value", value.Description)

	_, ok = LookupFieldMetadata(metadata, "/labels/room~2east")
	require.False(t, ok)
}

func TestLookupFieldMetadataKeepsFixedNamesDistinctFromPathSyntax(t *testing.T) {
	metadata := []FieldMetadata{
		{Path: []FieldPathSegment{FixedField("a.b")}, Description: "literal dot"},
		{Path: []FieldPathSegment{FixedField("a"), FixedField("b")}, Description: "nested"},
		{Path: []FieldPathSegment{FixedField("items"), FixedField("*")}, Description: "literal star"},
		{Path: []FieldPathSegment{FixedField("items"), DynamicField{}}, Description: "dynamic key"},
	}

	literalDot, ok := LookupFieldMetadata(metadata, "/a.b")
	require.True(t, ok)
	require.Equal(t, "literal dot", literalDot.Description)
	nested, ok := LookupFieldMetadata(metadata, "/a/b")
	require.True(t, ok)
	require.Equal(t, "nested", nested.Description)
	literalStar, ok := LookupFieldMetadata(metadata, "/items/*")
	require.True(t, ok)
	require.Equal(t, "literal star", literalStar.Description)

	require.Equal(t, `["a.b"]`, FieldPathString(literalDot.Path))
	require.Equal(t, "a.b", FieldPathString(nested.Path))
}

func TestLookupFieldMetadataRejectsEqualSpecificityMatches(t *testing.T) {
	metadata := []FieldMetadata{
		{
			Path:        []FieldPathSegment{FixedField("labels"), DynamicField{}, FixedField("name")},
			Description: "dynamic label",
		},
		{
			Path:        []FieldPathSegment{FixedField("labels"), FixedField("room"), DynamicField{}},
			Description: "dynamic room field",
		},
	}

	_, ok := LookupFieldMetadata(metadata, "/labels/room/name")
	require.False(t, ok)

	// Equal-specificity distinct patterns must still be rejected as ambiguous
	// when only one record belongs to a union branch.
	withBranch := []FieldMetadata{
		{
			Path:        []FieldPathSegment{FixedField("labels"), DynamicField{}, FixedField("name")},
			JSONType:    "string",
			Description: "dynamic label",
		},
		{
			Path:        []FieldPathSegment{FixedField("labels"), FixedField("room"), DynamicField{}},
			JSONType:    "string",
			Description: "dynamic room field",
			Branches: []UnionBranch{TaggedUnionBranch{
				Discriminator: []FieldPathSegment{FixedField("kind")},
				Value:         "room",
			}},
		},
	}
	_, ok = LookupFieldMetadata(withBranch, "/labels/room/name")
	require.False(t, ok)
}

func TestLookupFieldMetadataResolvesNestedUntaggedUnionInsideTaggedUnion(t *testing.T) {
	outer := TaggedUnionBranch{
		Discriminator: []FieldPathSegment{FixedField("target"), FixedField("kind")},
		Value:         "scoped",
	}
	path := []FieldPathSegment{FixedField("target"), FixedField("region")}
	container := FieldMetadata{
		Path:        path,
		Description: "Target region key or list of region keys.",
		Branches:    []UnionBranch{outer},
	}
	scalarBranch := FieldMetadata{
		Path:        path,
		JSONType:    "string",
		Description: "Target region key or list of region keys.",
		Branches:    []UnionBranch{outer, UntaggedUnionBranch{Path: path, JSONKind: "string", Index: 0}},
	}
	arrayBranch := FieldMetadata{
		Path:        path,
		JSONType:    "array",
		Description: "Target region key or list of region keys.",
		Branches:    []UnionBranch{outer, UntaggedUnionBranch{Path: path, JSONKind: "array", Index: 1}},
	}

	for _, order := range [][]FieldMetadata{
		{container, scalarBranch, arrayBranch},
		{scalarBranch, arrayBranch, container},
	} {
		got, ok := LookupFieldMetadata(order, "target.region")
		require.True(t, ok)
		require.Len(t, got.Branches, 1)
		require.Equal(t, "Target region key or list of region keys.", got.Description)
		require.Empty(t, got.JSONType)
	}
}

func TestCloneFieldMetadataCopiesNestedSlices(t *testing.T) {
	original := []FieldMetadata{{
		Path:                []FieldPathSegment{FixedField("choice"), FixedField("value")},
		DiscriminatorValues: []string{"one"},
		Branches: []UnionBranch{TaggedUnionBranch{
			Discriminator: []FieldPathSegment{FixedField("choice"), FixedField("type")},
			Value:         "one",
		}, UntaggedUnionBranch{
			Path: []FieldPathSegment{FixedField("choice")}, JSONKind: "object",
		}},
	}}
	cloned := CloneFieldMetadata(original)
	cloned[0].Path[0] = FixedField("changed")
	cloned[0].DiscriminatorValues[0] = "changed"
	cloned[0].Branches[0].(TaggedUnionBranch).Discriminator[0] = FixedField("changed")
	cloned[0].Branches[1].(UntaggedUnionBranch).Path[0] = FixedField("changed")

	require.Equal(t, FixedField("choice"), original[0].Path[0])
	require.Equal(t, "one", original[0].DiscriminatorValues[0])
	require.Equal(t, FixedField("choice"), original[0].Branches[0].(TaggedUnionBranch).Discriminator[0])
	require.Equal(t, FixedField("choice"), original[0].Branches[1].(UntaggedUnionBranch).Path[0])
}
