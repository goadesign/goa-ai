// Saved service contracts preserve input, result and server data behavior.
package registrycontract

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	genrecords "goa.design/goa-ai/internal/testpresentation/gen/records/toolsets/records"
	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
)

func TestServiceExecutionPreservesResultAndServerDataCodecs(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		for _, result := range []bool{false, true} {
			t.Run(fmt.Sprintf("bounded=%t/result=%t", bounded, result), func(t *testing.T) {
				declaration := testDeclaration()
				declaration.ConsumerContract.Bounds = nil
				declaration.ConsumerContract.Confirmation = nil
				declaration.ConsumerContract.RequiredLabels = []string{"site"}
				if bounded {
					declaration.ConsumerContract.Bounds = &genregistry.ToolBounds{}
				}
				if !result {
					declaration.ConsumerContract.Result = nil
				}
				resolved, err := Resolve(testResolution(declaration))
				require.NoError(t, err)
				direct, err := resolved.Select("registry", tools.Ident(declaration.Name))
				require.NoError(t, err)
				compact, err := resolved.SelectServiceExecution("registry", tools.Ident(declaration.Name), false)
				require.NoError(t, err)
				before, err := ReadServiceExecution(direct, tools.Ident(declaration.Name), false)
				require.NoError(t, err)
				after, err := ReadServiceExecution(compact, tools.Ident(declaration.Name), false)
				require.NoError(t, err)
				assert.Equal(t, before.RegistrationToken, after.RegistrationToken)
				assert.Equal(t, before.Toolset, after.Toolset)
				assert.Equal(t, before.RequiredLabels, after.RequiredLabels)
				assert.Equal(t, before.Spec.Bounds, after.Spec.Bounds)
				assert.Nil(t, after.Spec.TextOnly)
				assert.Empty(t, after.Spec.Payload.Schema)
				for _, input := range []string{`{"value":9007199254740993}`, `{"value":"wrong"}`} {
					left, leftErr := before.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
					right, rightErr := after.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
					assert.Equal(t, leftErr == nil, rightErr == nil)
					assert.Equal(t, left, right)
				}
				if result {
					for _, input := range []string{`{"value":9007199254740993}`, `{"value":"wrong"}`} {
						left, leftErr := before.Spec.Result.Codec.FromJSON([]byte(input))
						right, rightErr := after.Spec.Result.Codec.FromJSON([]byte(input))
						assert.Equal(t, leftErr == nil, rightErr == nil)
						if leftErr == nil {
							leftBytes, err := before.Spec.Result.Codec.ToJSON(left)
							require.NoError(t, err)
							rightBytes, err := after.Spec.Result.Codec.ToJSON(right)
							require.NoError(t, err)
							assert.Equal(t, leftBytes, rightBytes)
						}
					}
				} else {
					assert.Nil(t, after.Spec.Result.Codec.FromJSON)
					assert.Nil(t, after.Spec.Result.Codec.ToJSON)
				}
				for _, input := range []string{
					`[{"kind":"record","audience":"timeline","data":{"value":9007199254740993}}]`,
					`[{"kind":"record","audience":"internal","data":{"value":1}}]`,
					`[{"kind":"record","audience":"timeline","data":{"value":"wrong"}}]`,
					`[{"kind":"other","audience":"timeline","data":{"value":1}}]`,
				} {
					left, leftErr := before.Spec.CanonicalizeServerData(rawjson.Message(input))
					right, rightErr := after.Spec.CanonicalizeServerData(rawjson.Message(input))
					assert.Equal(t, leftErr == nil, rightErr == nil)
					assert.Equal(t, left, right)
				}
			})
		}
	}
}

func TestServiceExecutionSelectsGeneratedTextOnlyDefaultsOnce(t *testing.T) {
	var declaration *genregistry.ToolSchema
	for _, tool := range genrecords.ToolSchemas() {
		if tool.Name == string(genrecords.Read) {
			declaration = tool
		}
	}
	require.NotNil(t, declaration)
	resolved, err := Resolve(testResolution(declaration))
	require.NoError(t, err)
	for _, textOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("text-only=%t", textOnly), func(t *testing.T) {
			direct, err := resolved.Select("registry", genrecords.Read)
			require.NoError(t, err)
			compact, err := resolved.SelectServiceExecution("registry", genrecords.Read, textOnly)
			require.NoError(t, err)
			before, err := ReadServiceExecution(direct, genrecords.Read, textOnly)
			require.NoError(t, err)
			after, err := ReadServiceExecution(compact, genrecords.Read, textOnly)
			require.NoError(t, err)
			for _, input := range []string{`{"query":"active"}`, `{"query":"active","render_ui":true}`, `{"query":3}`} {
				left, leftErr := before.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
				right, rightErr := after.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
				assert.Equal(t, leftErr == nil, rightErr == nil)
				assert.Equal(t, left, right)
				if textOnly && input == `{"query":"active"}` {
					assert.Equal(t, map[string]any{"query": "active", "render_summary": false, "render_ui": false}, right)
				}
			}
			_, err = ReadServiceExecution(compact, genrecords.Read, !textOnly)
			require.ErrorContains(t, err, "tool or policy")
			_, err = Read(compact, nil)
			require.ErrorContains(t, err, "cannot supply a catalog declaration")
			title, err := ServiceExecutionTitle(compact, genrecords.Read)
			require.NoError(t, err)
			assert.Equal(t, declaration.ConsumerContract.Title, title)
			_, _, err = ServiceRoute(compact, genrecords.Read)
			require.ErrorContains(t, err, "saved selection is not a generated service tool")
			token, err := RegistrationToken(compact)
			require.NoError(t, err)
			assert.Equal(t, after.RegistrationToken, token)
			_, err = ReadServiceExecution(compact, "records.other", textOnly)
			assert.Error(t, err)
		})
	}
}

func TestSavedServiceConfirmationRequiresResultSchema(t *testing.T) {
	declaration := testDeclaration()
	declaration.ConsumerContract.Bounds = nil
	name := tools.Ident(declaration.Name)
	resolved, err := Resolve(testResolution(declaration))
	require.NoError(t, err)
	binding, err := resolved.SelectServiceExecution("registry", name, false)
	require.NoError(t, err)
	selection, err := decodeSelection(binding)
	require.NoError(t, err)
	saved, ok := selection.Selection.AsServiceExecution()
	require.True(t, ok)
	require.NotNil(t, saved.Confirmation)
	saved.ResultSchema = nil
	invalid, err := encodeBinding("registry", genregistry.NewRegistrySelectionKindServiceExecution(saved))
	require.NoError(t, err)
	_, err = ReadServiceExecution(invalid, name, false)
	require.ErrorContains(t, err, "confirmation requires a result schema")
}

func TestServiceExecutionTitleRejectsCatalogSource(t *testing.T) {
	declaration := testDeclaration()
	declaration.ConsumerContract.Bounds = nil
	registered := testResolution(declaration)
	name := tools.Ident(declaration.Name)
	direct, err := Resolve(registered)
	require.NoError(t, err)
	directBinding, err := direct.Select("registry", name)
	require.NoError(t, err)
	title, err := ServiceExecutionTitle(directBinding, name)
	require.NoError(t, err)
	assert.Equal(t, declaration.ConsumerContract.Title, title)

	source := registeredServiceSource(registered, "owner", "records")
	catalog, err := ResolveRegistered("registry", source, registered)
	require.NoError(t, err)
	catalogName := registeredName("registry", source, name)
	catalogBinding, err := catalog.Select("registry", catalogName)
	require.NoError(t, err)
	_, err = ServiceExecutionTitle(catalogBinding, catalogName)
	require.ErrorContains(t, err, "requires a direct or service execution selection")
}

func TestServiceExecutionEncodesNativeImageField(t *testing.T) {
	declaration := testDeclaration()
	declaration.ConsumerContract.Bounds = nil
	item := declaration.ConsumerContract.ServerData[0]
	item.Audience = "evidence"
	item.NativeImage = true
	resolved, err := Resolve(testResolution(declaration))
	require.NoError(t, err)
	name := tools.Ident(declaration.Name)
	binding, err := resolved.SelectServiceExecution("registry", name, false)
	require.NoError(t, err)
	assert.Contains(t, string(binding.Resolution), `"native_image":true`)
	assert.NotContains(t, string(binding.Resolution), `"NativeImage"`)
	saved, err := ReadServiceExecution(binding, name, false)
	require.NoError(t, err)
	require.Len(t, saved.Spec.ServerData, 1)
	assert.True(t, saved.Spec.ServerData[0].NativeImage)
}

func TestServiceExecutionChecksPagingBeforeSelection(t *testing.T) {
	source := testDeclaration()
	source.ConsumerContract.Confirmation = nil
	target := testDeclaration()
	target.Name = continuationToolName
	target.ConsumerContract.Bounds.Paging.SourceTool = &source.Name
	target.ConsumerContract.Confirmation = nil
	resolved, err := Resolve(testResolution(source, target))
	require.NoError(t, err)
	for _, name := range []tools.Ident{tools.Ident(source.Name), tools.Ident(target.Name)} {
		binding, err := resolved.SelectServiceExecution("registry", name, false)
		require.NoError(t, err)
		saved, err := ReadServiceExecution(binding, name, false)
		require.NoError(t, err)
		assert.Equal(t, resolved.Specs[name].Bounds, saved.Spec.Bounds)
		encoded, err := json.Marshal(saved.Spec.Bounds)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), "records.continue")
	}
	_, err = Resolve(testResolution(source))
	assert.ErrorContains(t, err, "no matching continuation")
}

func TestServiceExecutionKeepsSelfContinuingTextOnlyBranches(t *testing.T) {
	declaration := testDeclaration()
	declaration.ConsumerContract.Confirmation = nil
	declaration.ConsumerContract.Bounds.Paging.ContinueTool = &declaration.Name
	execution := []byte(`{"oneOf":[{"type":"object","additionalProperties":false,"properties":{"value":{"type":"integer"},"render_ui":{"type":"boolean","enum":[false],"default":false}},"required":["value"]},{"type":"object","additionalProperties":false,"properties":{"value":{"type":"integer"},"cursor":{"type":"string"},"page_ui":{"type":"boolean","enum":[false],"default":false}},"required":["value","cursor"]}]}`)
	declaration.ExecutionPayloadSchema = execution
	declaration.ConsumerContract.TextOnly = &genregistry.TextOnlyToolContract{
		Description: "Read records.", Search: declaration.ConsumerContract.Search,
		PayloadSchema: declaration.PayloadSchema, Payload: declaration.ConsumerContract.Payload,
		ExecutionSchema: execution,
	}
	resolved, err := Resolve(testResolution(declaration))
	require.NoError(t, err)
	direct, err := resolved.Select("registry", tools.Ident(declaration.Name))
	require.NoError(t, err)
	compact, err := resolved.SelectServiceExecution("registry", tools.Ident(declaration.Name), true)
	require.NoError(t, err)
	before, err := ReadServiceExecution(direct, tools.Ident(declaration.Name), true)
	require.NoError(t, err)
	after, err := ReadServiceExecution(compact, tools.Ident(declaration.Name), true)
	require.NoError(t, err)
	for _, input := range []string{
		`{"value":1}`, `{"value":1,"cursor":"next"}`,
		`{"value":1,"render_ui":true}`, `{"value":1,"cursor":"next","page_ui":true}`,
		`{"cursor":"next"}`, `{"value":1,"cursor":"next","render_ui":false}`,
	} {
		left, leftErr := before.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
		right, rightErr := after.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
		assert.Equal(t, leftErr == nil, rightErr == nil)
		assert.Equal(t, left, right)
	}
}
