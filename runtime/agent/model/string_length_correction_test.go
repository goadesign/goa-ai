// String length correction shares the advertised contract for unary and
// streaming validation without exposing rejected values or concrete indexes.
package model

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaxStringLengthCorrection(t *testing.T) {
	const schema = `{
		"type":"object","properties":{
			"orders":{"type":"array","items":{"type":"object","properties":{
				"line_items":{"type":"array","items":{"$ref":"#/$defs/item"}}}}},
			"items":{"type":"array","items":{"$ref":"#/$defs/item"}},
			"labels":{"type":"object","additionalProperties":{"type":"string","maxLength":12}},
			"caption":{"type":"string","maxLength":24},
			"comment":{"type":"string"}},
		"$defs":{"item":{"type":"object","properties":{
			"status":{"type":"string","pattern":"^new$"},
			"note":{"type":"object","properties":{"text":{"type":"string","maxLength":40}}}}}}}`
	const nested = "orders.*.line_items.*.note.text"
	const standalone = "items.*.note.text"
	def := arrayCorrectionDefinition(schema, testFieldMetadata(map[string]string{
		nested: "string", standalone: "string", "labels.*": "string", "caption": "string", "comment": "string",
	}, nil))
	nestedPayload := func(text, status string) string {
		return fmt.Sprintf(`{"orders":[{"line_items":[{"status":%q,"note":{"text":%q}}]}]}`, status, text)
	}
	for _, tc := range []struct{ name, payload, expected string }{
		{"nested", nestedPayload(strings.Repeat("é", 41), "new"), `Field "orders.*.line_items.*.note.text" must contain at most 40 characters.`},
		{"inclusive Unicode boundary", nestedPayload(strings.Repeat("é", 40), "new"), ""},
		{
			"unrelated unsupported rule",
			nestedPayload(strings.Repeat("é", 41), "submitted-invalid-value"),
			`Field "orders.*.line_items.*.note.text" must contain at most 40 characters. Other schema errors are not detailed here.`,
		},
		{
			"standalone",
			fmt.Sprintf(`{"items":[{"note":{"text":%q}}]}`, strings.Repeat("x", 41)),
			`Field "items.*.note.text" must contain at most 40 characters.`,
		},
		{
			"map value hides submitted key",
			fmt.Sprintf(`{"labels":{"submitted-key":%q}}`, strings.Repeat("x", 13)),
			`Field "labels.*" must contain at most 12 characters.`,
		},
		{"caption", fmt.Sprintf(`{"caption":%q}`, strings.Repeat("x", 25)), `Field "caption" must contain at most 24 characters.`},
		{"caption boundary", fmt.Sprintf(`{"caption":%q}`, strings.Repeat("x", 24)), ""},
		{
			"unrelated valid call",
			fmt.Sprintf(`{"caption":"short","comment":%q,"labels":{"k":"value"},"items":[{"status":"new","note":{"text":"ok"}}]}`, strings.Repeat("x", 100)),
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejected := checkArrayCorrection(t, def, tc.payload, tc.expected)
			assert.Equal(t, tc.expected == "", rejected == nil)
		})
	}
	t.Run("field metadata is not a string", func(t *testing.T) {
		wrong := arrayCorrectionDefinition(schema, testFieldMetadata(map[string]string{"caption": "array"}, nil))
		require.NotNil(t, checkArrayCorrection(t, wrong, fmt.Sprintf(`{"caption":%q}`, strings.Repeat("x", 25)), advertisedToolInputCorrection))
	})
}
