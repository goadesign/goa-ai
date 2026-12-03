// Saved service contracts preserve input, result and server data behavior.
package registrycontract

import (
	"encoding/json"
	"fmt"
	"strings"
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
				declaration.ConsumerContract.RequiredLabels = []string{"site"}
				if bounded {
					declaration.ConsumerContract.Bounds = &genregistry.ToolBounds{}
					declaration.ResultSchema = []byte(`{"type":"object","properties":{"value":{"type":"integer"},"returned":{"type":"integer"}},"required":["value","returned"],"additionalProperties":false}`)
					declaration.ConsumerContract.Result.SchemaWithoutRootExample = declaration.ResultSchema
				}
				if !result {
					declaration.ConsumerContract.Result = nil
					declaration.ConsumerContract.Confirmation = nil
				}
				resolved, err := Resolve(testResolution(declaration))
				require.NoError(t, err)
				direct, err := resolved.Select("registry", tools.Ident(declaration.Name))
				require.NoError(t, err)
				compact, err := resolved.SelectServiceContract(tools.Ident(declaration.Name), false)
				require.NoError(t, err)
				before, err := ReadServiceExecution(direct, tools.Ident(declaration.Name), false)
				require.NoError(t, err)
				after, err := ReadServiceContract(compact, tools.Ident(declaration.Name), before.Toolset, before.RegistrationToken, false)
				require.NoError(t, err)
				assert.Equal(t, before.RegistrationToken, after.RegistrationToken)
				assert.Equal(t, before.Toolset, after.Toolset)
				assert.Equal(t, declaration.ConsumerContract.Title, after.Title)
				assert.Equal(t, before.Title, after.Title)
				assert.Contains(t, string(compact), `"arguments_schema":{"type":"object"`)
				assert.NotContains(t, string(compact), before.RegistrationToken)
				assert.Equal(t, before.RequiredLabels, after.RequiredLabels)
				assert.Equal(t, before.Spec.Bounds, after.Spec.Bounds)
				assert.Equal(t, before.Spec.Confirmation, after.Spec.Confirmation)
				assert.Nil(t, after.Spec.TextOnly)
				assert.Empty(t, after.Spec.Payload.Schema)
				for _, input := range []string{`{"value":9007199254740993}`, `{"value":"wrong"}`} {
					left, leftErr := before.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
					right, rightErr := after.Spec.ExecutionPayloadCodec.FromJSON([]byte(input))
					assert.Equal(t, leftErr == nil, rightErr == nil)
					assert.Equal(t, left, right)
				}
				if result {
					// The provider omits returned because the runtime supplies it.
					providerResult := []byte(`{"value":9007199254740993}`)
					left, err := before.Spec.Result.Codec.FromJSON(providerResult)
					require.NoError(t, err)
					right, err := after.Spec.Result.Codec.FromJSON(providerResult)
					require.NoError(t, err)
					leftBytes, err := before.Spec.Result.Codec.ToJSON(left)
					require.NoError(t, err)
					rightBytes, err := after.Spec.Result.Codec.ToJSON(right)
					require.NoError(t, err)
					assert.Equal(t, leftBytes, rightBytes)

					badResult := []byte(`{"value":"wrong"}`)
					_, leftErr := before.Spec.Result.Codec.FromJSON(badResult)
					_, rightErr := after.Spec.Result.Codec.FromJSON(badResult)
					require.Error(t, leftErr)
					require.Error(t, rightErr)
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
			compact, err := resolved.SelectServiceContract(genrecords.Read, textOnly)
			require.NoError(t, err)
			before, err := ReadServiceExecution(direct, genrecords.Read, textOnly)
			require.NoError(t, err)
			after, err := ReadServiceContract(compact, genrecords.Read, before.Toolset, before.RegistrationToken, textOnly)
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
			assert.Equal(t, declaration.ConsumerContract.Title, after.Title)
		})
	}
}

func TestReadServiceContractRejectsMalformedSavedData(t *testing.T) {
	const version = `"version":"service-contract-v1"`
	const title = `"title":"Read records"`
	const arguments = `"arguments_schema":{"type":"object"}`
	const confirmation = `"confirmation":{"PromptTemplate":"Read?","DeniedResultTemplate":"{}"}`
	const base = `{` + version + `,` + title + `,` + arguments
	const valid = base + `}`

	for _, tc := range []struct {
		name     string
		input    string
		want     string
		textOnly bool
	}{
		{
			name: "version", input: strings.Replace(valid, "service-contract-v1", "service-contract-v2", 1),
			want: "unknown service contract version",
		},
		{name: "title", input: strings.Replace(valid, "Read records", "", 1), want: "title is required"},
		{name: "UTF-8", input: strings.Replace(valid, "Read records", "\xff", 1), want: "invalid UTF-8"},
		{name: "unknown field", input: base + `,"tool":"records.read"}`, want: "unknown field"},
		{name: "trailing value", input: valid + `{}`, want: "trailing data"},
		{name: "empty label", input: base + `,"required_labels":[""]}`, want: "required_labels[0] is empty"},
		{name: "missing arguments", input: `{` + version + `,` + title + `}`, want: "service execution arguments"},
		{name: "invalid result schema", input: base + `,"result_schema":{"type":2}}`, want: "service execution result"},
		{
			name: "confirmation without result", input: base + `,` + confirmation + `}`,
			want: "confirmation requires a result schema",
		},
		{
			name: "text-only confirmation", input: base + `,"result_schema":{},` + confirmation + `}`,
			want: "text-only service execution cannot require confirmation", textOnly: true,
		},
		{
			name: "invalid confirmation", input: base + `,"result_schema":{},"confirmation":{}}`,
			want: "service execution confirmation",
		},
		{name: "invalid bounds", input: base + `,"bounds":{"Paging":{}}}`, want: "service execution bounds"},
		{
			name: "missing server data kind", input: base + `,"server_data":[{"audience":"timeline","schema":{}}]}`,
			want: "kind is required",
		},
		{
			name:  "invalid server data audience",
			input: base + `,"server_data":[{"kind":"record","audience":"public","schema":{}}]}`,
			want:  "invalid server data audience",
		},
		{
			name:  "invalid server data schema",
			input: base + `,"server_data":[{"kind":"record","audience":"timeline","schema":{"type":2}}]}`,
			want:  "service execution server_data[0]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadServiceContract(rawjson.Message(tc.input), "records.read", "records", "token", tc.textOnly)
			assert.ErrorContains(t, err, tc.want)
		})
	}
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
	require.ErrorContains(t, err, "requires a direct selection")
	_, err = catalog.SelectServiceContract(catalogName, false)
	assert.ErrorContains(t, err, "is not an independent service operation")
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
	binding, err := resolved.SelectServiceContract(name, false)
	require.NoError(t, err)
	assert.Contains(t, string(binding), `"native_image":true`)
	assert.NotContains(t, string(binding), `"NativeImage"`)
	saved, err := ReadServiceContract(binding, name, resolved.Registered.Toolset.Name, resolved.Registered.RegistrationToken, false)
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
		binding, err := resolved.SelectServiceContract(name, false)
		require.NoError(t, err)
		saved, err := ReadServiceContract(binding, name, resolved.Registered.Toolset.Name, resolved.Registered.RegistrationToken, false)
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
	compact, err := resolved.SelectServiceContract(tools.Ident(declaration.Name), true)
	require.NoError(t, err)
	before, err := ReadServiceExecution(direct, tools.Ident(declaration.Name), true)
	require.NoError(t, err)
	after, err := ReadServiceContract(compact, tools.Ident(declaration.Name), before.Toolset, before.RegistrationToken, true)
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
