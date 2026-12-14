// Package codec emits preflight walks over generated Go fields. It checks strings before
// JSON replacement and pointer cycles before recursive generated transforms.
package codec

import (
	"fmt"
	"strings"

	"goa.design/goa-ai/codegen/internal/jsonshape"
	"goa.design/goa/v3/codegen"
	"goa.design/goa/v3/expr"
)

// renderPreflight writes direct checks using the canonical bound type resolver.
func (v *Value) renderPreflight() (string, error) {
	var source strings.Builder
	imports := v.plan.importNames()
	writer := &serviceTypeWriter{Attributor: v.serviceAttributor}
	checks := make(map[string]*typedCheckPlan, len(v.standalone.orderedTypedChecks))
	for _, check := range v.standalone.orderedTypedChecks {
		reference := check.layout.Link(v.plan.pkg.ImportPath(), v.plan.pkg.ImportName).Ref()
		if checks[reference] != nil {
			return "", fmt.Errorf("preflight type %q has multiple planned helpers", reference)
		}
		checks[reference] = check
	}
	ref := writer.Ref(v.service, "")
	fmt.Fprintf(&source, "\n// %s checks text and cycles before conversion.\nfunc %s(in %s) error {\n",
		v.standalone.preflight.Name(), v.standalone.preflight.Name(), ref)
	if codegen.IsNilable(v.service.Type) || expr.IsObject(v.service.Type) || expr.IsUnion(v.service.Type) {
		fmt.Fprintf(&source, "if in == nil { return %s.Errorf(\"missing root value\") }\n", imports.Fmt)
	}
	if !jsonshape.IsRawJSON(v.service) {
		source.WriteString("active := make(map[any]bool)\n")
	}
	if err := v.writeValueCheck(&source, writer, checks, v.service, "in", `"$"`, expr.IsObject(v.service.Type) || expr.IsUnion(v.service.Type), 0, true); err != nil {
		return "", err
	}
	source.WriteString("return nil\n}\n")
	for _, check := range v.standalone.orderedTypedChecks {
		if check.owner != v {
			continue
		}
		attribute := check.attribute
		named := attribute.Type.(expr.UserType)
		linked := check.layout.Link(v.plan.pkg.ImportPath(), v.plan.pkg.ImportName)
		policy := check.layout.Policy()
		context := &codegen.AttributeContext{
			Scope: codegen.NewAttributeScope(v.plan.pkg.Scope()), Pointer: policy.Pointer, UseDefault: policy.UseDefault,
			IgnoreRequired: policy.IgnoreRequired, IgnoreRequiredCollections: policy.IgnoreRequiredCollections,
			UnionPointer: policy.UnionPointer, ArrayElementPointer: policy.ArrayElementPointer,
		}
		context, err := context.WithGoTypeLayout(linked)
		if err != nil {
			return "", err
		}
		writer := &serviceTypeWriter{Attributor: context.Scope}
		ref := linked.Ref()
		name := check.name.Name()
		fmt.Fprintf(&source, "\n// %s checks one generated value on the active path, returning the failing JSON path suffix only on error.\nfunc %s(in %s, active map[any]bool) (string, error) {\n", name, name, ref)
		if expr.IsObject(named) || expr.IsUnion(named) {
			fmt.Fprintf(&source, `if in == nil { return "", nil }
if active[in] { return "", %s.Errorf("cyclic Go value") }
active[in] = true
defer delete(active, in)
`, imports.Fmt)
		}
		if check.recursiveCollection {
			if expr.IsArray(named) {
				fmt.Fprintf(&source, "identity := struct { pointer any; length int }{%s.ValueOf(in).UnsafePointer(), len(in)}\n", imports.Reflect)
			} else {
				fmt.Fprintf(&source, "identity := %s.ValueOf(in).UnsafePointer()\n", imports.Reflect)
			}
			fmt.Fprintf(&source, `if active[identity] { return "", %s.Errorf("cyclic Go value") }
active[identity] = true
defer delete(active, identity)
`, imports.Fmt)
		}
		definition := attribute
		owner := codegen.Attributor(writer)
		for {
			owner = owner.Enter(definition)
			base, ok := definition.Type.(expr.UserType)
			if !ok {
				break
			}
			definition = base.Attribute()
		}
		value := "in"
		if expr.IsUnion(named) {
			// A defined Go type has no methods from its underlying union.
			// Use that union's pointer for branch access, keeping in unchanged.
			value = fmt.Sprintf("(%s)(in)", owner.Ref(definition, ""))
		}
		if err := v.writeValueCheck(&source, owner, checks, definition, value, `""`, expr.IsObject(named) || expr.IsUnion(named), 0, false); err != nil {
			return "", err
		}
		source.WriteString("return \"\", nil\n}\n")
	}
	return source.String(), nil
}

// writeValueCheck specializes checks to one schema occurrence. Pointer is the
// existing service layout's representation at this call site, not a codec mode.
// Path expressions in field are emitted only inside error-return branches so
// valid values allocate no path strings during preflight traversal.
func (v *Value) writeValueCheck(out *strings.Builder, writer codegen.Attributor, checks map[string]*typedCheckPlan, attribute *expr.AttributeExpr, target, field string, pointer bool, depth int, isRoot bool) error {
	imports := v.plan.importNames()
	childPath := v.plan.jsonHelpers.child.Name()
	if jsonshape.IsRawJSON(attribute) {
		if isRoot {
			fmt.Fprintf(out, "if len(%s) != 0 { if _, err := %s(%s); err != nil { return %s.Errorf(\"%%s: invalid raw JSON: %%w\", %s, err) } }\n",
				target, v.plan.jsonHelpers.read.Name(), target, imports.Fmt, field)
		} else {
			fmt.Fprintf(out, "if len(%s) != 0 { if _, err := %s(%s); err != nil { return %s, %s.Errorf(\"invalid raw JSON: %%w\", err) } }\n",
				target, v.plan.jsonHelpers.read.Name(), target, field, imports.Fmt)
		}
		return nil
	}
	if named, ok := attribute.Type.(expr.UserType); ok && named != expr.Empty {
		reference := writer.Ref(attribute, "")
		check := checks[reference]
		if check == nil {
			return fmt.Errorf("preflight type %q has no planned helper", reference)
		}
		name := check.name
		arg := target
		if expr.IsUnion(named) && !pointer {
			arg = "&" + target
		}
		if _, ok := jsonshape.PrimitiveType(attribute); ok && pointer {
			fmt.Fprintf(out, "if %s != nil {\n", target)
			arg = "*" + target
		}
		switch {
		case isRoot:
			fmt.Fprintf(out, "if suffix, err := %s(%s, active); err != nil { return %s.Errorf(\"%%s%%s: %%w\", %s, suffix, err) }\n", name.Name(), arg, imports.Fmt, field)
		case field == `""`:
			fmt.Fprintf(out, "if suffix, err := %s(%s, active); err != nil { return suffix, err }\n", name.Name(), arg)
		default:
			fmt.Fprintf(out, "if suffix, err := %s(%s, active); err != nil { return %s + suffix, err }\n", name.Name(), arg, field)
		}
		if _, ok := jsonshape.PrimitiveType(attribute); ok && pointer {
			out.WriteString("}\n")
		}
		return nil
	}
	writer = writer.Enter(attribute)
	switch actual := attribute.Type.(type) {
	case expr.Primitive:
		if actual != expr.String {
			return nil
		}
		text := target
		if pointer {
			fmt.Fprintf(out, "if %s != nil {\n", target)
			text = "*" + target
		}
		if isRoot {
			fmt.Fprintf(out, "if !%s.ValidString(string(%s)) { return %s.Errorf(\"%%s: invalid UTF-8\", %s) }\n", imports.UTF8, text, imports.Fmt, field)
		} else {
			fmt.Fprintf(out, "if !%s.ValidString(string(%s)) { return %s, %s.Errorf(\"invalid UTF-8\") }\n", imports.UTF8, text, field, imports.Fmt)
		}
		if pointer {
			out.WriteString("}\n")
		}
	case *expr.Object:
		if pointer {
			fmt.Fprintf(out, "if %s != nil {\n", target)
		}
		if err := v.writeEmbeddedCollisions(out, writer, attribute, target, field, "", isRoot); err != nil {
			return err
		}
		for _, member := range *actual {
			name := writer.Field(member.Attribute, member.Name, true)
			child := target + "." + name
			childField := fmt.Sprintf("%s(%s, %q, false)", childPath, field, member.Name)
			memberPointer := attribute.IsPrimitivePointer(member.Name, true)
			if expr.IsObject(member.Attribute.Type) {
				memberPointer = true
			}
			if err := v.writeValueCheck(out, writer, checks, member.Attribute, child, childField, memberPointer, depth+1, isRoot); err != nil {
				return err
			}
		}
		if pointer {
			out.WriteString("}\n")
		}
	case *expr.Array:
		index, item := fmt.Sprintf("index%d", depth), fmt.Sprintf("item%d", depth)
		fmt.Fprintf(out, "for %s, %s := range %s {\n", index, item, target)
		fmt.Fprintf(out, "_ = %s; _ = %s\n", index, item)
		childField := fmt.Sprintf("%s(%s, %s.Itoa(%s), true)", childPath, field, imports.Strconv, index)
		if err := v.writeValueCheck(out, writer, checks, actual.ElemType, item, childField, expr.IsObject(actual.ElemType.Type), depth+1, isRoot); err != nil {
			return err
		}
		out.WriteString("}\n")
	case *expr.Map:
		key, item := fmt.Sprintf("key%d", depth), fmt.Sprintf("item%d", depth)
		fmt.Fprintf(out, "for %s, %s := range %s {\n", key, item, target)
		fmt.Fprintf(out, "_ = %s\n", item)
		if isRoot {
			fmt.Fprintf(out, "if !%s.ValidString(string(%s)) { return %s.Errorf(\"%%s: invalid UTF-8 map key\", %s) }\n", imports.UTF8, key, imports.Fmt, field)
		} else {
			fmt.Fprintf(out, "if !%s.ValidString(string(%s)) { return %s, %s.Errorf(\"invalid UTF-8 map key\") }\n", imports.UTF8, key, field, imports.Fmt)
		}
		childField := fmt.Sprintf("%s(%s, string(%s), true)", childPath, field, key)
		if err := v.writeValueCheck(out, writer, checks, actual.ElemType, item, childField, expr.IsObject(actual.ElemType.Type), depth+1, isRoot); err != nil {
			return err
		}
		out.WriteString("}\n")
	case *expr.Union:
		if pointer {
			fmt.Fprintf(out, "if %s != nil {\n", target)
		}
		for _, branch := range actual.Values {
			name := writer.Field(branch.Attribute, branch.Name, true)
			item := fmt.Sprintf("branch%d", depth)
			fmt.Fprintf(out, "if %s, ok := %s.As%s(); ok {\n_ = %s\n", item, target, name, item)
			childField := fmt.Sprintf("%s(%s, %q, false)", childPath, field, actual.GetValueKey())
			if actual.Flatten || actual.Untagged {
				childField = field
			}
			if actual.Flatten {
				branchAttribute := branch.Attribute
				branchWriter := writer
				for {
					branchWriter = branchWriter.Enter(branchAttribute)
					named, ok := branchAttribute.Type.(expr.UserType)
					if !ok {
						break
					}
					branchAttribute = named.Attribute()
				}
				if expr.IsObject(branchAttribute.Type) {
					fmt.Fprintf(out, "if %s != nil {\n", item)
					if err := v.writeEmbeddedCollisions(out, branchWriter, branchAttribute, item, field, actual.GetTypeKey(), isRoot); err != nil {
						return err
					}
					out.WriteString("}\n")
				}
			}
			if err := v.writeValueCheck(out, writer, checks, branch.Attribute, item, childField,
				expr.IsObject(branch.Attribute.Type) || expr.IsUnion(branch.Attribute.Type), depth+1, isRoot); err != nil {
				return err
			}
			out.WriteString("}\n")
		}
		if pointer {
			out.WriteString("}\n")
		}
	}
	return nil
}

// writeEmbeddedCollisions checks extra-member keys before JSON marshaling can
// overwrite a declared field or a containing union's branch selector.
func (v *Value) writeEmbeddedCollisions(out *strings.Builder, writer codegen.Attributor, attribute *expr.AttributeExpr, target, field, discriminator string, isRoot bool) error {
	embedded, err := jsonshape.EmbeddedMap(attribute)
	if err != nil || embedded == nil {
		return err
	}
	selector := target + "." + writer.Field(embedded.Attribute, embedded.Name, true)
	names := []string{}
	if discriminator != "" {
		names = append(names, discriminator)
	} else {
		for _, member := range *expr.AsObject(attribute.Type) {
			if name, visible := jsonshape.FieldName(member); visible {
				names = append(names, name)
			}
		}
	}
	for _, name := range names {
		if isRoot {
			fmt.Fprintf(out, "if _, exists := %s[%q]; exists { return %s.Errorf(\"%%s: extra JSON member %%q conflicts with a declared member\", %s, %q) }\n", selector, name, v.plan.importNames().Fmt, field, name)
		} else {
			fmt.Fprintf(out, "if _, exists := %s[%q]; exists { return %s, %s.Errorf(\"extra JSON member %%q conflicts with a declared member\", %q) }\n", selector, name, field, v.plan.importNames().Fmt, name)
		}
	}
	return nil
}
