// Package codec checks that complete-value codecs keep every generated check
// in insertion order and measures linking as the number of values grows.
package codec

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"goa.design/goa/v3/codegen"
	"goa.design/goa/v3/expr"
)

func TestPlanPreflightsKeepValueOrder(t *testing.T) {
	for _, count := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("values_%d", count), func(t *testing.T) {
			plan := preflightRenderTestPlan(t, count)
			checks := make([]string, 0, count)
			for _, value := range plan.values {
				check, err := value.renderPreflight()
				require.NoError(t, err)
				checks = append(checks, check)
			}
			want := strings.Join(checks, "")
			files, err := plan.Files("types")
			require.NoError(t, err)
			require.Len(t, files, 1)
			if count == 0 {
				assert.Len(t, files[0].SectionTemplates, 2)
				return
			}
			require.Len(t, files[0].SectionTemplates, 3)
			assert.Equal(t, want, files[0].SectionTemplates[2].Data.(*fileData).Preflights)
			directory := t.TempDir()
			_, err = files[0].Render(directory)
			require.NoError(t, err)
			source := readOnlyGoFile(t, directory)
			position := -1
			for _, value := range plan.values {
				declaration := "func " + value.standalone.preflight.Name() + "("
				assert.Equal(t, 1, strings.Count(source, declaration))
				next := strings.Index(source, declaration)
				assert.Greater(t, next, position)
				position = next
			}
			files, err = plan.Files("types")
			assert.Nil(t, files)
			assert.EqualError(t, err, fmt.Sprintf("link JSON value %q encoder: transform contexts are already bound", plan.values[0].key))
		})
	}
}

func TestPlanOrdinaryCodecHasNoPreflights(t *testing.T) {
	generation, err := codegen.NewGeneration("example.com/gen", nil)
	require.NoError(t, err)
	plan, err := NewPlan(generation, "example.com/gen/codec")
	require.NoError(t, err)
	value, err := addCodecTestValue(t, plan, "message", "Message", &expr.AttributeExpr{Type: expr.String}, EncodeAndDecode)
	require.NoError(t, err)
	require.NoError(t, value.PlanValidation())
	require.NoError(t, generation.Freeze())
	context := codegen.NewAttributeContext(false, false, true, "", codegen.NewNameScope())
	require.NoError(t, value.BindService(context.Scope))
	files, err := plan.Files("codec")
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Len(t, files[0].SectionTemplates, 2)
	data := files[0].SectionTemplates[1].Data.(*fileData)
	assert.Empty(t, data.Preflights)
	require.Len(t, data.Values, 1)
	assert.NotEmpty(t, data.Values[0].Validate)
	assert.Empty(t, data.Values[0].Preflight)
	assert.Empty(t, data.Values[0].OriginalValidator)
}

func TestPreflightConstructsPathsOnlyOnError(t *testing.T) {
	leaf := standaloneTestType("Leaf", &expr.Object{
		{Name: "label", Attribute: &expr.AttributeExpr{Type: expr.String}},
	})
	choice := &expr.Union{
		TypeName: "Choice",
		Values: []*expr.NamedAttributeExpr{
			{Name: "leaf", Attribute: &expr.AttributeExpr{Type: leaf}},
			{Name: "note", Attribute: &expr.AttributeExpr{Type: expr.String}},
		},
	}
	root := standaloneTestType("Root", &expr.Object{
		{Name: "child", Attribute: &expr.AttributeExpr{Type: leaf}},
		{Name: "items", Attribute: &expr.AttributeExpr{Type: &expr.Array{
			ElemType: &expr.AttributeExpr{Type: leaf},
		}}},
		{Name: "groups", Attribute: &expr.AttributeExpr{Type: &expr.Map{
			KeyType:  &expr.AttributeExpr{Type: expr.String},
			ElemType: &expr.AttributeExpr{Type: expr.String},
		}}},
		{Name: "choice", Attribute: &expr.AttributeExpr{Type: choice}},
	})
	generation, owner, plan := standaloneTestPlan(t, root, leaf)
	value := addStandaloneTestValue(t, generation, owner, plan, root)
	source := renderStandaloneTestPlan(t, generation, owner, plan)

	childPathHelper := plan.jsonHelpers.child.Name()
	preflightPrefix := "check"
	file, err := parser.ParseFile(token.NewFileSet(), "codec.go", source, 0)
	require.NoError(t, err)

	checkedFuncs := 0
	pathCallsInReturns := 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || !strings.HasPrefix(fn.Name.Name, preflightPrefix) {
			continue
		}
		checkedFuncs++
		assertOnlyInReturn(t, fn.Name.Name, fn.Body, childPathHelper, &pathCallsInReturns)
	}
	assert.GreaterOrEqual(t, checkedFuncs, 2, "must inspect root and typed helper preflights")
	assert.NotEmpty(t, value.standalone.preflight.Name())
	assert.Positive(t, pathCallsInReturns, "must observe lazy path builders inside error returns")
}

func BenchmarkPlanLinkStandalonePreflights(b *testing.B) {
	for _, count := range []int{16, 64, 256, 1024} {
		b.Run(fmt.Sprintf("values_%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				plan := preflightRenderTestPlan(b, count)
				b.StartTimer()
				data, _, err := plan.link()
				if err != nil {
					b.Fatal(err)
				}
				if len(data.Preflights) == 0 {
					b.Fatal("standalone values generated no checks")
				}
			}
		})
	}
}

// preflightRenderTestPlan adds independent object codecs, freezes their names,
// and binds their original types so tests and benchmarks link a real codec file.
func preflightRenderTestPlan(t testing.TB, count int) *Plan {
	t.Helper()
	types := make([]expr.UserType, count)
	for index := range types {
		types[index] = standaloneTestType(fmt.Sprintf("Entry%04d", count-index), &expr.Object{
			{Name: "title", Attribute: &expr.AttributeExpr{Type: expr.String}},
			{Name: "tags", Attribute: &expr.AttributeExpr{Type: &expr.Array{
				ElemType: &expr.AttributeExpr{Type: expr.String},
			}}},
			{Name: "labels", Attribute: &expr.AttributeExpr{Type: &expr.Map{
				KeyType:  &expr.AttributeExpr{Type: expr.String},
				ElemType: &expr.AttributeExpr{Type: expr.String},
			}}},
		})
	}
	generation, owner, plan := standaloneTestPlan(t, types...)
	for _, userType := range types {
		addStandaloneTestValue(t, generation, owner, plan, userType)
	}
	require.NoError(t, plan.FinalizeOriginals())
	require.NoError(t, generation.Freeze())
	for _, value := range plan.values {
		context := &codegen.AttributeContext{UseDefault: true, Scope: codegen.NewAttributeScope(owner.Scope())}
		context, err := context.WithGoTypeLayout(value.originalLayout.Link(owner.ImportPath(), owner.ImportName))
		require.NoError(t, err)
		require.NoError(t, value.BindService(context.Scope))
	}
	return plan
}

// assertOnlyInReturn checks that generatedJSONChildPath and strconv.Itoa calls
// inside generated preflight functions occur exclusively inside return statements.
func assertOnlyInReturn(t *testing.T, fnName string, root ast.Node, childPathHelper string, returnCalls *int) {
	t.Helper()
	var walk func(node ast.Node, inReturn bool)
	walk = func(node ast.Node, inReturn bool) {
		if node == nil {
			return
		}
		if _, ok := node.(*ast.ReturnStmt); ok {
			inReturn = true
		}
		if call, ok := node.(*ast.CallExpr); ok {
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				if fun.Name == childPathHelper {
					assert.True(t, inReturn, "%s calls %s outside error return", fnName, fun.Name)
					if inReturn {
						*returnCalls++
					}
				}
			case *ast.SelectorExpr:
				if fun.Sel.Name == "Itoa" {
					assert.True(t, inReturn, "%s calls Itoa outside error return", fnName)
					if inReturn {
						*returnCalls++
					}
				}
			}
		}
		ast.Inspect(node, func(child ast.Node) bool {
			if child == nil || child == node {
				return true
			}
			walk(child, inReturn)
			return false
		})
	}
	walk(root, false)
}
