// Consumer input tests generate two callers of one provider and verify that
// binding changes only the selected caller's accepted model JSON.
package tests

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/goa-ai/codegen/testhelpers"
	. "goa.design/goa-ai/dsl"
	. "goa.design/goa/v3/dsl"
)

func TestConsumerInputUsesProviderPayload(t *testing.T) {
	files := testhelpers.BuildAndGenerateWithPkg(t, "generated.local/gen", consumerInputDesign(true))
	baseline := testhelpers.BuildAndGenerateWithPkg(t, "generated.local/gen", consumerInputDesign(false))
	for _, file := range baseline {
		if strings.HasPrefix(file.Path, "gen/reader/toolsets/records/") {
			assert.Equal(t, sha256.Sum256([]byte(fileContent(t, baseline, file.Path))), sha256.Sum256([]byte(fileContent(t, files, file.Path))), "provider changed: %s", file.Path)
		}
	}

	var consumerCodecs, providerCodecs string
	for _, file := range files {
		if file.Path == "gen/reader/agents/bound/records/inputbinding/codecs.go" {
			consumerCodecs = fileContent(t, files, file.Path)
		}
		if file.Path == "gen/reader/toolsets/records/codecs.go" {
			providerCodecs = fileContent(t, files, file.Path)
		}
	}
	require.NotEmpty(t, consumerCodecs)
	require.NotEmpty(t, providerCodecs)
	assert.Contains(t, consumerCodecs, "*records.ReadPayload")
	assert.NotContains(t, consumerCodecs, "type ReadPayload")

	assert.Contains(t, providerCodecs, `case "scope":`)
	assert.Contains(t, fileContent(t, files, "gen/reader/agents/bound/config.go"), "PrepareInputs func(")
	assert.NotContains(t, fileContent(t, files, "gen/reader/agents/direct/config.go"), "PrepareInputs")
	assert.Contains(t, fileContent(t, files, "gen/reader/agents/bound/registry.go"), `WithInputBinding([]tools.Ident{ "records.read", "records.read_bound_values", }, cfg.PrepareInputs)`)
	root := writeGeneratedModuleKeepingGen(t, files)
	require.NoError(t, os.WriteFile(filepath.Join(root, "gen/reader/agents/bound/records/inputbinding/binding_test.go"), []byte(consumerInputBehaviorTest), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	runGeneratedGoTestCommand(t, root, exec.CommandContext(ctx, "go", "test", "-mod=mod", "-race", "-count=1", "./gen/reader/agents/bound/records/inputbinding"))
}

func consumerInputDesign(bind bool) func() {
	return func() {
		API("records", func() {})
		details := Type("DetailsRef", func() {
			Attribute("code", String, "The selected detail code.", func() { MinLength(1) })
			Required("code")
		})
		scope := Type("ScopeRef", func() {
			Attribute("name", String, "The selected scope.", func() { MinLength(1) })
			Attribute("details", details, "Additional scope details.")
			Required("name")
		})
		scopeCode := Type("ScopeCode", String, func() {
			Description("A lowercase scope code supplied by the application.")
			Pattern("^[a-z]+$")
			MinLength(3)
			MaxLength(8)
			Example("north")
		})
		provider := Toolset("records", func() {
			Tool("read", "Read records in a scope.", func() {
				Args(func() {
					Attribute("scope", scope, "The scope containing the records.")
					Attribute("query", String, "The requested records.")
					Attribute("render", Boolean, "Whether to render a card.")
					Required("scope", "query")
				})
				Return(String)
				UIOnly("render")
			})

			Tool("read_bound_values", "Read a named value.", func() {
				Args(func() { Attribute("scope", scopeCode, "The selected scope."); Required("scope") })
				Return(String)
			})
		})
		Service("reader", func() {
			Agent("bound", "Reads one accepted scope.", func() {
				Use(provider, func() {
					if bind {
						BindInput("read", "scope")
						BindInput("read_bound_values", "scope")
					}
				})
			})
			Agent("direct", "Chooses a scope.", func() { Use(provider) })
		})
	}
}

const consumerInputBehaviorTest = `package inputbinding
import (
 "bytes"
 "context"
 "strings"
 "goa.design/goa-ai/runtime/agent/planner"
 genbound "generated.local/gen/reader/agents/bound"
 "sync"
 "testing"
 "generated.local/gen/reader/toolsets/records"
)
type testPlanner struct{}
func (*testPlanner) PlanStart(context.Context,*planner.PlanInput)(*planner.PlanResult,error){return nil,nil}
func (*testPlanner) PlanResume(context.Context,*planner.PlanResumeInput)(*planner.PlanResult,error){return nil,nil}
func TestRequiredPreparation(t *testing.T){
 cfg:=genbound.BoundAgentConfig{Planner:&testPlanner{}}
 if err:=cfg.Validate(); err==nil || !strings.Contains(err.Error(),"input preparation is required") { t.Fatalf("missing preparation accepted: %v",err) }
}
func TestModelInputCodec(t *testing.T) {
 codec := ReadModelInputCodec()
 full := &records.ReadPayload{Scope:&records.ScopeRef{Name:"north"}, Query:"active"}
 modelJSON,err := codec.ToJSON(full); if err != nil { t.Fatal(err) }
 if bytes.Contains(modelJSON,[]byte("scope")) { t.Fatalf("bound field exposed: %s",modelJSON) }
 decoded,err := codec.FromJSON(modelJSON); if err != nil { t.Fatal(err) }
 if decoded.Scope!=nil || decoded.Query!="active" { t.Fatalf("semantic input changed: %#v",decoded) }
 if _,err:=codec.FromJSON([]byte("{\"scope\":{\"name\":\"forged\"},\"query\":\"active\"}")); err==nil { t.Fatal("model supplied bound field accepted") }
 bound,err:=prepareReadInput(records.SpecRead(),full.Scope); if err!=nil { t.Fatal(err) }
 execution,err:=bound.PrepareInput(decoded); if err!=nil { t.Fatal(err) }
 value,err:=records.ReadPayloadCodec().FromJSON(execution); if err!=nil { t.Fatal(err) }
 if value.Scope.Name!="north" || value.Query!="active" { t.Fatalf("complete input changed: %#v",value) }
}
func TestNamedStringBoundInput(t *testing.T) {
 for _, test := range []struct { name string; value records.ScopeCode; valid bool }{
  {"valid", "north", true},
  {"minimum length", "abc", true},
  {"maximum length", "abcdefgh", true},
  {"invalid pattern", "NORTH", false},
  {"below minimum", "ab", false},
  {"above maximum", "abcdefghi", false},
 } {
  t.Run(test.name, func(t *testing.T) {
   bound, err := prepareReadBoundValuesInput(records.SpecReadBoundValues(), test.value)
   if (err == nil) != test.valid { t.Fatalf("validation error = %v, valid = %v", err, test.valid) }
   if !test.valid { return }
   decoded, err := bound.Payload.Codec.FromJSON([]byte("{}")); if err != nil { t.Fatal(err) }
   complete, err := bound.PrepareInput(decoded); if err != nil { t.Fatal(err) }
   value, err := records.ReadBoundValuesPayloadCodec().FromJSON(complete); if err != nil { t.Fatal(err) }
   if value.Scope != test.value { t.Fatalf("bound value changed: %q", value.Scope) }
  })
 }
}
func TestBoundInput(t *testing.T) {
 original := records.SpecRead()
 schema := append([]byte(nil), original.ExecutionPayloadSchema...)
 scope := &records.ScopeRef{Name: "north",Details:&records.DetailsRef{Code:"one"}}
 bound, err := prepareReadInput(original, scope)
 if err != nil { t.Fatal(err) }
 scope.Name = "changed"
 scope.Details.Code="changed"
 if !bytes.Equal(schema, records.SpecRead().ExecutionPayloadSchema) { t.Fatal("provider schema changed") }
 if _, err := original.Payload.Codec.FromJSON([]byte("{\"query\":\"active\"}")); err == nil { t.Fatal("provider accepted missing scope") }
 if _, err := bound.Payload.Codec.FromJSON([]byte("{\"scope\":{\"name\":\"forged\"},\"query\":\"active\"}")); err == nil { t.Fatal("consumer accepted model scope") }
 if _, err := prepareReadInput(original, &records.ScopeRef{}); err == nil { t.Fatal("invalid owner scope accepted") }
 if _, err := prepareReadInput(original, nil); err == nil { t.Fatal("nil owner scope accepted") }
 if _,err:=prepareReadInput(original,&records.ScopeRef{Name:"north",Details:&records.DetailsRef{}}); err==nil { t.Fatal("invalid nested value accepted") }
 if _,err:=prepareReadBoundValuesInput(records.SpecReadBoundValues(),"north"); err!=nil { t.Fatal(err) }
 if _,err:=prepareReadBoundValuesInput(records.SpecReadBoundValues(),""); err==nil { t.Fatal("invalid primitive binding accepted") }
 for _, textOnly := range []bool{false,true} {
  selected := bound
  modelJSON := []byte("{\"query\":\"active\",\"render\":true}")
  if textOnly { selected=bound.ForTextOnly(); modelJSON=[]byte("{\"query\":\"active\"}") }
  saved := append([]byte(nil),modelJSON...)
  decoded,err := selected.Payload.Codec.FromJSON(modelJSON); if err != nil { t.Fatal(err) }
  complete,err := selected.PrepareInput(decoded); if err != nil { t.Fatal(err) }
  value,err := selected.ExecutionPayloadCodec.FromJSON(complete); if err != nil { t.Fatal(err) }
  full := value.(*records.ReadPayload)
  if full.Scope.Details==nil || full.Scope.Details.Code!="one" || full.Scope.Name!="north" || full.Query!="active" || full.Render==nil || *full.Render==textOnly { t.Fatalf("bad complete payload: %#v",full) }
  if decoded.(*records.ReadPayload).Scope != nil { t.Fatal("decoded model payload mutated") }
  if !bytes.Equal(modelJSON,saved) { t.Fatal("original model JSON mutated") }
 }
 if _,err:=bound.PrepareInput("bad type"); err==nil { t.Fatal("invalid decoded type accepted") }
 var work sync.WaitGroup
 for _, name := range []string{"east","west"} {
  work.Go(func(){
   view,err:=prepareReadInput(records.SpecRead(),&records.ScopeRef{Name:name}); if err!=nil { t.Error(err); return }
   decoded,err:=view.Payload.Codec.FromJSON([]byte("{\"query\":\"active\"}")); if err!=nil { t.Error(err); return }
   payload,err:=view.PrepareInput(decoded); if err!=nil { t.Error(err); return }
   result,err:=records.ReadPayloadCodec().FromJSON(payload); if err!=nil { t.Error(err); return }
   if result.Scope.Name!=name { t.Errorf("scope changed: %s",result.Scope.Name) }
  })
 }
 work.Wait()
}
`

func TestConsumerFieldBindingAndLookup(t *testing.T) {
	files := testhelpers.BuildAndGenerateWithPkg(t, "generated.local/gen", func() {
		API("records", func() {})
		details := Type("DetailsRef", func() {
			Attribute("code", String, "The selected detail code.", func() { MinLength(1) })
			Required("code")
		})
		scope := Type("ScopeRef", func() {
			Attribute("name", String, "The selected scope.", func() { MinLength(1) })
			Attribute("details", details, "Additional scope details.")
			Required("name")
		})
		provider := Toolset("records", func() {
			Tool("read", "Read records in a required scope.", func() {
				Args(func() {
					Attribute("scope", scope, "The scope containing the records.")
					Attribute("query", String, "The requested records.")
					Attribute("render", Boolean, "Whether to render a card.")
					Required("scope", "query")
				})
				Return(String)
				UIOnly("render")
			})
			Tool("search_optional", "Search records with an optional scope.", func() {
				Args(func() {
					Attribute("scope", scope, "Optional scope filter.")
					Attribute("query", String, "The search query.")
					Required("query")
				})
				Return(String)
			})
			Tool("list_all", "List all scopes.", func() {
				Args(func() {
					Attribute("filter", String, "Optional filter.")
				})
				Return(String)
			})
		})
		Service("reader", func() {
			Agent("bound", "Reads one or more scopes.", func() {
				Use(provider, func() {
					BindField("scope", func() {
						Lookup(String, func() {
							MinLength(1)
							Example("North")
						})
					})
				})
			})
		})
	})

	assert.Contains(t, fileContent(t, files, "gen/reader/agents/bound/registry.go"), `WithInputBinding([]tools.Ident{ "records.read", "records.search_optional", }, cfg.PrepareInputs)`)
	catalog := readSchemaCatalogs(t, files)["reader.bound"]
	var provider catalogTool
	for _, tool := range catalog.Tools {
		if tool.ID == "records.read" {
			provider = tool
		}
	}
	require.NotNil(t, provider.Payload)
	require.NotNil(t, provider.Result)
	require.NotNil(t, provider.TextOnlyPayload)
	require.NotNil(t, provider.InputBinding)
	consumer := provider.InputBinding
	require.NotNil(t, consumer.TextOnlyPayload)
	require.NotNil(t, consumer.LookupPayload)
	require.NotNil(t, consumer.LookupTextOnlyPayload)
	artifactTest := fmt.Sprintf(`
func TestArtifactMatchesInstalledSpecifications(t *testing.T) {
 original := records.SpecRead()
 assert.JSONEq(t,%q,string(original.Payload.Schema)); assert.JSONEq(t,%q,string(original.Result.Schema)); assert.JSONEq(t,%q,string(original.ForTextOnly().Payload.Schema))
 scope := &records.ScopeRef{Name:"north",Details:&records.DetailsRef{Code:"one"}}
 bound,err := prepareReadInput(original,scope); if err != nil { t.Fatal(err) }
 assert.JSONEq(t,%q,string(bound.Payload.Schema)); assert.JSONEq(t,%q,string(bound.ForTextOnly().Payload.Schema))
 lookup,err := prepareReadLookup(original,map[string]*records.ScopeRef{"North":scope}); if err != nil { t.Fatal(err) }
 assert.JSONEq(t,%q,string(lookup.Payload.Schema)); assert.JSONEq(t,%q,string(lookup.ForTextOnly().Payload.Schema))
}
`, string(provider.Payload.Schema), string(provider.Result.Schema), string(provider.TextOnlyPayload.Schema),
		string(consumer.Payload.Schema), string(consumer.TextOnlyPayload.Schema), string(consumer.LookupPayload.Schema), string(consumer.LookupTextOnlyPayload.Schema))
	root := writeGeneratedModuleKeepingGen(t, files)
	require.NoError(t, os.WriteFile(filepath.Join(root, "gen/reader/agents/bound/records/inputbinding/field_binding_test.go"), []byte(consumerFieldBindingBehaviorTest+artifactTest), 0600))
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	runGeneratedGoTestCommand(t, root, exec.CommandContext(ctx, "go", "test", "-mod=mod", "-race", "-count=1", "./gen/reader/agents/bound/records/inputbinding"))
}

const consumerFieldBindingBehaviorTest = `package inputbinding
import (
 "bytes"
 "errors"
 "fmt"
 "testing"

 "github.com/stretchr/testify/require"
 "goa.design/goa-ai/runtime/agent/model"
 "goa.design/goa-ai/runtime/agent/rawjson"
 "github.com/stretchr/testify/assert"
 "generated.local/gen/reader/toolsets/records"
 "goa.design/goa-ai/runtime/agent/tools"
)

func TestLookupAndOptionalFieldBinding(t *testing.T) {
 // 1. Static binding on optional field hides scope and injects the bound ScopeRef.
 optBound, err := prepareSearchOptionalInput(records.SpecSearchOptional(), &records.ScopeRef{Name: "north", Details: &records.DetailsRef{Code: "n1"}})
 if err != nil { t.Fatal(err) }
 if bytes.Contains(optBound.Payload.Schema, []byte("\"scope\"")) {
  t.Fatalf("static bound optional field exposed in schema: %s", optBound.Payload.Schema)
 }
 optDecoded, err := optBound.Payload.Codec.FromJSON([]byte("{\"query\":\"chillers\"}"))
 if err != nil { t.Fatal(err) }
 optComplete, err := optBound.PrepareInput(optDecoded)
 if err != nil { t.Fatal(err) }
 optValue, err := records.SearchOptionalPayloadCodec().FromJSON(optComplete)
 if err != nil { t.Fatal(err) }
 if optValue.Scope == nil || optValue.Scope.Name != "north" || optValue.Query != "chillers" {
  t.Fatalf("unexpected static optional payload: %#v", optValue)
 }

 // 2. Lookup binding replaces ScopeRef with string key in schema and resolves via table.
 table := map[string]*records.ScopeRef{
  "South": {Name: "south-id", Details: &records.DetailsRef{Code: "s1"}},
  "North": {Name: "north-id", Details: &records.DetailsRef{Code: "n1"}},
 }
 readLookup, err := prepareReadLookup(records.SpecRead(), table)
 if err != nil { t.Fatal(err) }
 table["North"].Name = "mutated"
 if !bytes.Contains(readLookup.Payload.Schema, []byte("\"scope\":{\"description\":\"The scope containing the records.\",\"example\":\"North\",\"minLength\":1,\"type\":\"string\"}")) {
  t.Fatalf("lookup schema did not replace scope with string: %s", readLookup.Payload.Schema)
 }
 readDecoded, err := readLookup.Payload.Codec.FromJSON([]byte("{\"scope\":\"North\",\"query\":\"active\",\"render\":true}"))
 if err != nil { t.Fatal(err) }
 readComplete, err := readLookup.PrepareInput(readDecoded)
 if err != nil { t.Fatal(err) }
 readValue, err := records.ReadPayloadCodec().FromJSON(readComplete)
 if err != nil { t.Fatal(err) }
 if readValue.Scope == nil || readValue.Scope.Name != "north-id" || readValue.Scope.Details.Code != "n1" || readValue.Query != "active" {
  t.Fatalf("unexpected lookup payload: %#v", readValue)
 }

 // 3. Unknown lookup key returns ValidationError with Constraint "enum" and sorted Allowed keys.
 _, err = readLookup.Payload.Codec.FromJSON([]byte("{\"scope\":\"West\",\"query\":\"active\"}"))
 if err == nil { t.Fatal("expected unknown lookup key error") }
 var verr *tools.ValidationError
 if !errors.As(err, &verr) { t.Fatalf("expected *tools.ValidationError, got %T: %v", err, err) }
 issues := verr.Issues()
 if len(issues) != 1 || issues[0].Field != "scope" || issues[0].Constraint != "invalid_enum_value" {
  t.Fatalf("unexpected validation issues: %#v", issues)
 }
 if len(issues[0].Allowed) != 2 || issues[0].Allowed[0] != "North" || issues[0].Allowed[1] != "South" {
  t.Fatalf("unexpected allowed keys: %#v", issues[0].Allowed)
 }

 // 4. Optional lookup field allows omitting scope or supplying a valid lookup key.
 optLookup, err := prepareSearchOptionalLookup(records.SpecSearchOptional(), table)
 if err != nil { t.Fatal(err) }
 omittedDecoded, err := optLookup.Payload.Codec.FromJSON([]byte("{\"query\":\"chillers\"}"))
 if err != nil { t.Fatal(err) }
 omittedComplete, err := optLookup.PrepareInput(omittedDecoded)
 if err != nil { t.Fatal(err) }
 omittedValue, err := records.SearchOptionalPayloadCodec().FromJSON(omittedComplete)
 if err != nil { t.Fatal(err) }
 if omittedValue.Scope != nil || omittedValue.Query != "chillers" {
  t.Fatalf("expected nil scope when omitted on optional lookup: %#v", omittedValue)
 }
 suppliedDecoded, err := optLookup.Payload.Codec.FromJSON([]byte("{\"scope\":\"South\",\"query\":\"chillers\"}"))
 if err != nil { t.Fatal(err) }
 suppliedComplete, err := optLookup.PrepareInput(suppliedDecoded)
 if err != nil { t.Fatal(err) }
 suppliedValue, err := records.SearchOptionalPayloadCodec().FromJSON(suppliedComplete)
 if err != nil { t.Fatal(err) }
 if suppliedValue.Scope == nil || suppliedValue.Scope.Name != "south-id" {
  t.Fatalf("expected resolved scope when supplied on optional lookup: %#v", suppliedValue)
 }
}
func TestLookupCorrectionUsesAdvertisedFieldDescription(t *testing.T) {
	table := make(map[string]*records.ScopeRef)
	for i := 0; i < 1100; i++ {
		table[fmt.Sprintf("Scope %04d", i)] = &records.ScopeRef{
			Name: fmt.Sprintf("id-%d", i),
		}
	}
	bound, err := prepareReadLookup(records.SpecRead(), table)
	require.NoError(t, err)
	for _, spec := range []tools.ToolSpec{
		bound,
		bound.ForTextOnly(),
	} {
		assert.NotContains(t, string(spec.Payload.Schema), "Scope 1099", "lookup tables must not inflate advertised schemas")
		definition, err := model.NewToolDefinitionFromSpec(spec)
		require.NoError(t, err)
		contract, err := model.NewRequestContract(&model.Request{
			Tools: []*model.ToolDefinition{
				definition,
			},
		})
		require.NoError(t, err)
		response := &model.Response{
			StopReason: "tool_use",
			Content: []model.Message{
				{
					Role: model.ConversationRoleAssistant,
					Parts: []model.Part{
						model.ToolUsePart{
							ID:    "private-call",
							Name:  string(spec.Name),
							Input: rawjson.Message("{\"scope\":\"*\",\"query\":\"private-query\"}"),
						},
					},
				},
			},
		}
		_, err = contract.ValidateResponse(response)
		var rejected *model.OutputValidationError
		require.ErrorAs(t, err, &rejected)
		assert.Contains(t, rejected.RecoveryCorrection(), "Field \"scope\" must use an allowed value.")
		assert.Contains(t, rejected.RecoveryCorrection(), "The scope containing the records.")
		assert.NotContains(t, rejected.RecoveryCorrection(), "private-")
		assert.NotContains(t, rejected.RecoveryCorrection(), "Scope 1099")
		for _, key := range []string{
			"Scope 0000",
			"Scope 1099",
		} {
			payload := rawjson.Message(fmt.Sprintf("{\"scope\":%q,\"query\":\"active\"}", key))
			response.Content[0].Parts[0] = model.ToolUsePart{
				ID:    "corrected",
				Name:  string(spec.Name),
				Input: payload,
			}
			_, err = contract.ValidateResponse(response)
			require.NoError(t, err)
			decoded, err := spec.Payload.Codec.FromJSON(payload)
			require.NoError(t, err)
			complete, err := spec.PrepareInput(decoded)
			require.NoError(t, err)
			assert.Contains(t, string(complete), table[key].Name)
		}
	}
	optional, err := prepareSearchOptionalLookup(records.SpecSearchOptional(), nil)
	require.NoError(t, err)
	assert.Contains(t, string(optional.Payload.Schema), "Optional scope filter.")
	_, err = optional.Payload.Codec.FromJSON([]byte("{\"query\":\"active\"}"))
	require.NoError(t, err)
	_, err = optional.Payload.Codec.FromJSON([]byte("{\"scope\":\"*\",\"query\":\"active\"}"))
	require.Error(t, err)
}
`

func TestConsumerFieldBindingMultiLookup(t *testing.T) {
	designFor := func(multi bool) func() {
		return func() {
			API("records", func() {})
			details := Type("DetailsRef", func() {
				Attribute("code", String, "The selected detail code.", func() { MinLength(1) })
				Required("code")
			})
			scope := Type("ScopeRef", func() {
				Attribute("name", String, "The selected scope.", func() { MinLength(1) })
				Attribute("details", details, "Additional scope details.")
				Required("name")
			})
			provider := Toolset("records", func() {
				Tool("read", "Read records in one or more scopes.", func() {
					Args(func() {
						Attribute("scope", scope, "The scope containing the records.")
						Attribute("query", String, "The requested records.")
						Attribute("render", Boolean, "Whether to render a card.")
						Required("scope", "query")
					})
					Return(String)
					UIOnly("render")
				})
				Tool("search_optional", "Search records with an optional scope.", func() {
					Args(func() {
						Attribute("scope", scope, "Optional scope filter.")
						Attribute("query", String, "The search query.")
						Required("query")
					})
					Return(String)
				})
			})
			Service("reader", func() {
				Agent("scalar_only", "Reads one looked-up scope.", func() {
					Use(provider, func() {
						BindField("scope", func() {
							Lookup(String, func() {
								MinLength(1)
								Example("North")
							})
						})
					})
				})
				if multi {
					Agent("multi_bound", "Reads one or multiple looked-up scopes.", func() {
						Use(provider, func() {
							BindField("scope", func() {
								Lookup(String, func() {
									MinLength(1)
									Example("North")
								})
								MultiLookup(func() {
									MaxLength(50)
									Example([]string{"North", "South"})
								})
							})
						})
					})
				}
			})
		}
	}

	baseline := testhelpers.BuildAndGenerateWithPkg(t, "generated.local/gen", designFor(false))
	files := testhelpers.BuildAndGenerateWithPkg(t, "generated.local/gen", designFor(true))

	// Partial evaluation check: non-MultiLookup toolset and scalar_only agent output
	// must be byte-for-byte identical when MultiLookup is not declared on its BindField.
	for _, file := range baseline {
		if strings.HasPrefix(file.Path, "gen/reader/toolsets/records/") ||
			strings.HasPrefix(file.Path, "gen/reader/agents/scalar_only/") {
			assert.Equal(
				t,
				sha256.Sum256([]byte(fileContent(t, baseline, file.Path))),
				sha256.Sum256([]byte(fileContent(t, files, file.Path))),
				"non-MultiLookup output changed: %s",
				file.Path,
			)
		}
	}
	scalarBindingSrc := fileContent(t, files, "gen/reader/agents/scalar_only/records/inputbinding/binding.go")
	assert.NotContains(t, scalarBindingSrc, "MultiLookup")

	catalog := readSchemaCatalogs(t, files)["reader.multi_bound"]
	var provider catalogTool
	for _, tool := range catalog.Tools {
		if tool.ID == "records.read" {
			provider = tool
		}
	}
	require.NotNil(t, provider.InputBinding)
	require.NotNil(t, provider.InputBinding.LookupPayload)
	require.NotNil(t, provider.InputBinding.MultiLookupPayload)
	require.NotNil(t, provider.InputBinding.MultiLookupTextOnlyPayload)
	assert.Contains(t, string(provider.InputBinding.MultiLookupPayload.Schema), `"oneOf"`)
	assert.Contains(t, string(provider.InputBinding.MultiLookupPayload.Schema), `"minItems": 1`)
	assert.Contains(t, string(provider.InputBinding.MultiLookupPayload.Schema), `"maxItems": 50`)

	root := writeGeneratedModuleKeepingGen(t, files)
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "gen/reader/agents/multi_bound/records/inputbinding/multi_lookup_test.go"),
		[]byte(consumerMultiLookupBehaviorTest),
		0600,
	))
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	runGeneratedGoTestCommand(
		t,
		root,
		exec.CommandContext(ctx, "go", "test", "-mod=mod", "-race", "-count=1", "./gen/reader/agents/multi_bound/records/inputbinding"),
	)
}

const consumerMultiLookupBehaviorTest = `package inputbinding

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	genmultibound "generated.local/gen/reader/agents/multi_bound"
	"generated.local/gen/reader/toolsets/records"
	"goa.design/goa-ai/runtime/agent/model"
	"goa.design/goa-ai/runtime/agent/planner"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/runtime"
	"goa.design/goa-ai/runtime/agent/tools"
)

type stubPlanner struct{}

func (*stubPlanner) PlanStart(context.Context, *planner.PlanInput) (*planner.PlanResult, error) {
	return nil, nil
}

func (*stubPlanner) PlanResume(context.Context, *planner.PlanResumeInput) (*planner.PlanResult, error) {
	return nil, nil
}

func combineScopes(items []*records.ScopeRef) (*records.ScopeRef, error) {
	names := make([]string, 0, len(items))
	codes := make([]string, 0, len(items))
	for _, item := range items {
		if item.Name == "all-scopes" && len(items) > 1 {
			return nil, errors.New("wildcard '*' cannot be combined with named scopes")
		}
		// Mutate incoming item and nested struct to prove captured table isolation.
		origName := item.Name
		item.Name = "mutated-by-combine"
		names = append(names, origName)
		if item.Details != nil {
			origCode := item.Details.Code
			item.Details.Code = "mutated-detail"
			codes = append(codes, origCode)
		}
	}
	return &records.ScopeRef{
		Name:    strings.Join(names, "+"),
		Details: &records.DetailsRef{Code: strings.Join(codes, "+")},
	}, nil
}

func TestMultiLookupRequiresCombineAndPreservesStaticAndScalarBinders(t *testing.T) {
	table := map[string]*records.ScopeRef{
		"North": {Name: "north-id", Details: &records.DetailsRef{Code: "n1"}},
		"South": {Name: "south-id", Details: &records.DetailsRef{Code: "s1"}},
	}

	_, err := prepareReadMultiLookup(records.SpecRead(), table, nil)
	require.ErrorContains(t, err, "combine function is required")

	// Consumers can still install static or scalar-only bindings on individual tools.
	staticSpec, err := prepareReadInput(records.SpecRead(), table["North"])
	require.NoError(t, err)
	assert.NotContains(t, string(staticSpec.Payload.Schema), "\"scope\"")

	scalarSpec, err := prepareReadLookup(records.SpecRead(), table)
	require.NoError(t, err)
	assert.NotContains(t, string(scalarSpec.Payload.Schema), "\"oneOf\"")

	// Toolset-wide BindScopeMultiLookup and per-tool binders wire directly into
	// the generated agent config PrepareInputs callback.
	cfg := genmultibound.MultiBoundAgentConfig{
		Planner: &stubPlanner{},
		PrepareInputs: func(_ context.Context, catalog *runtime.RegistryCatalog) error {
			return BindScopeMultiLookup(catalog, table, combineScopes)
		},
	}
	require.NoError(t, cfg.Validate())
	var _ func(*runtime.RegistryCatalog, map[string]*records.ScopeRef, func([]*records.ScopeRef) (*records.ScopeRef, error)) error = BindReadMultiLookup
	var _ func(*runtime.RegistryCatalog, map[string]*records.ScopeRef, func([]*records.ScopeRef) (*records.ScopeRef, error)) error = BindSearchOptionalMultiLookup
}

func TestMultiLookupSchemaScalarSliceErrorsAndModelCorrection(t *testing.T) {
	table := map[string]*records.ScopeRef{
		"*":     {Name: "all-scopes", Details: &records.DetailsRef{Code: "all"}},
		"South": {Name: "south-id", Details: &records.DetailsRef{Code: "s1"}},
		"North": {Name: "north-id", Details: &records.DetailsRef{Code: "n1"}},
	}
	bound, err := prepareReadMultiLookup(records.SpecRead(), table, combineScopes)
	require.NoError(t, err)

	// Verify oneOf schema shape and inherited provider field description.
	var schema map[string]any
	require.NoError(t, json.Unmarshal(bound.Payload.Schema, &schema))
	props := schema["properties"].(map[string]any)
	scopeSchema := props["scope"].(map[string]any)
	assert.Equal(t, "The scope containing the records.", scopeSchema["description"])
	oneOf := scopeSchema["oneOf"].([]any)
	require.Len(t, oneOf, 2)
	scalarBranch := oneOf[0].(map[string]any)
	assert.Equal(t, "string", scalarBranch["type"])
	assert.Equal(t, float64(1), scalarBranch["minLength"])
	assert.Equal(t, "North", scalarBranch["example"])
	arrayBranch := oneOf[1].(map[string]any)
	assert.Equal(t, "array", arrayBranch["type"])
	assert.Equal(t, float64(1), arrayBranch["minItems"])
	assert.Equal(t, float64(50), arrayBranch["maxItems"])
	assert.Equal(t, []any{"North", "South"}, arrayBranch["example"])

	// 1. Scalar lookup resolves directly.
	decodedScalar, err := bound.Payload.Codec.FromJSON([]byte("{\"scope\":\"North\",\"query\":\"active\",\"render\":true}"))
	require.NoError(t, err)
	completeScalar, err := bound.PrepareInput(decodedScalar)
	require.NoError(t, err)
	valScalar, err := records.ReadPayloadCodec().FromJSON(completeScalar)
	require.NoError(t, err)
	assert.Equal(t, "north-id", valScalar.Scope.Name)
	assert.Equal(t, "n1", valScalar.Scope.Details.Code)

	// 2. Multi-key slice lookup resolves all keys, deep-copies items, and combines.
	for range 2 {
		decodedMulti, err := bound.Payload.Codec.FromJSON([]byte("{\"scope\":[\"North\",\"South\"],\"query\":\"active\"}"))
		require.NoError(t, err)
		completeMulti, err := bound.PrepareInput(decodedMulti)
		require.NoError(t, err)
		valMulti, err := records.ReadPayloadCodec().FromJSON(completeMulti)
		require.NoError(t, err)
		assert.Equal(t, "north-id+south-id", valMulti.Scope.Name)
		assert.Equal(t, "n1+s1", valMulti.Scope.Details.Code)
	}

	// 3. Text-only spec strips UIOnly fields while keeping scalar and multi-lookup decoding.
	textSpec := bound.ForTextOnly()
	assert.NotContains(t, string(textSpec.Payload.Schema), "\"render\"")
	decodedText, err := textSpec.Payload.Codec.FromJSON([]byte("{\"scope\":[\"South\",\"North\"],\"query\":\"active\"}"))
	require.NoError(t, err)
	completeText, err := textSpec.PrepareInput(decodedText)
	require.NoError(t, err)
	valText, err := records.ReadPayloadCodec().FromJSON(completeText)
	require.NoError(t, err)
	assert.Equal(t, "south-id+north-id", valText.Scope.Name)
	assert.False(t, *valText.Render)

	// 4. Unknown key in scalar and in slice returns invalid_enum_value with sorted Allowed.
	for _, badJSON := range []string{
		"{\"scope\":\"West\",\"query\":\"active\"}",
		"{\"scope\":[\"North\",\"West\"],\"query\":\"active\"}",
	} {
		_, err := bound.Payload.Codec.FromJSON([]byte(badJSON))
		var verr *tools.ValidationError
		require.ErrorAs(t, err, &verr)
		issues := verr.Issues()
		require.Len(t, issues, 1)
		assert.Equal(t, "scope", issues[0].Field)
		assert.Equal(t, "invalid_enum_value", issues[0].Constraint)
		assert.Equal(t, []string{"*", "North", "South"}, issues[0].Allowed)
	}

	// 5. Combine error and invalid combined value both propagate as *tools.ValidationError
	// and produce safe model self-correction through model.NewRequestContract.
	def, err := model.NewToolDefinitionFromSpec(bound)
	require.NoError(t, err)
	contract, err := model.NewRequestContract(&model.Request{Tools: []*model.ToolDefinition{def}})
	require.NoError(t, err)

	checkRejection := func(payload string, wantContains string) {
		resp := &model.Response{
			StopReason: "tool_use",
			Content: []model.Message{{
				Role: model.ConversationRoleAssistant,
				Parts: []model.Part{model.ToolUsePart{
					ID:    "call-1",
					Name:  string(bound.Name),
					Input: rawjson.Message(payload),
				}},
			}},
		}
		_, err := contract.ValidateResponse(resp)
		var outErr *model.OutputValidationError
		require.ErrorAs(t, err, &outErr)
		assert.Contains(t, outErr.RecoveryCorrection(), wantContains)
		assert.Contains(t, outErr.RecoveryCorrection(), "The scope containing the records.")
	}

	checkRejection("{\"scope\":[],\"query\":\"active\"}", "Field \"scope\" must contain at least 1 items.")
	checkRejection("{\"scope\":[\"*\",\"North\"],\"query\":\"active\"}", "Field \"scope\" must match its advertised input contract.")
	checkRejection("{\"scope\":[\"North\",\"West\"],\"query\":\"active\"}", "Field \"scope\" must use an allowed value.")

	// Invalid combined value returned by combine is caught by bound-value validation.
	badCombineSpec, err := prepareReadMultiLookup(records.SpecRead(), table, func([]*records.ScopeRef) (*records.ScopeRef, error) {
		return &records.ScopeRef{}, nil
	})
	require.NoError(t, err)
	_, err = badCombineSpec.Payload.Codec.FromJSON([]byte("{\"scope\":[\"North\",\"South\"],\"query\":\"active\"}"))
	var verr *tools.ValidationError
	require.ErrorAs(t, err, &verr)

	// 6. Optional MultiLookup field supports omission, scalar, and slice.
	optSpec, err := prepareSearchOptionalMultiLookup(records.SpecSearchOptional(), table, combineScopes)
	require.NoError(t, err)
	omitted, err := optSpec.Payload.Codec.FromJSON([]byte("{\"query\":\"documents\"}"))
	require.NoError(t, err)
	omittedComplete, err := optSpec.PrepareInput(omitted)
	require.NoError(t, err)
	omittedVal, err := records.SearchOptionalPayloadCodec().FromJSON(omittedComplete)
	require.NoError(t, err)
	assert.Nil(t, omittedVal.Scope)
	assert.Equal(t, "documents", omittedVal.Query)
}
`
