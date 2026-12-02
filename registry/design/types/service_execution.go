// Independent service workflows save only the selected execution contract.
// Catalog readers require the complete declaration and reject this record.
package types

import (
	"goa.design/goa-ai/runtime/toolregistry"
	. "goa.design/goa/v3/dsl"
)

// ServiceExecutionSelection keeps the provider and codecs for one service call.
var ServiceExecutionSelection = Type("ServiceExecutionSelection", func() {
	Description("Saved provider identity and selected execution contract for one independent service call.")
	Field(1, "registration_token", String, "Exact provider registration for this call.", func() {
		Pattern(toolregistry.RegistrationTokenPattern)
	})
	Field(2, "toolset", String, "Registered toolset name.", func() { MinLength(1); MaxLength(256) })
	Field(3, "tool", String, "Qualified service operation name.", func() { MinLength(1) })
	Field(4, "title", String, "Saved tool title for the scheduled event.", func() { MinLength(1) })
	Field(5, "mode", String, "Execution contract selected before acceptance.", func() { Enum("unrestricted", "text_only") })
	Field(6, "arguments_schema", Bytes, "Complete schema for the original execution arguments.", func() { MinLength(1) })
	Field(7, "required_labels", ArrayOf(String), "Run labels required by the provider.")
	Field(8, "result_schema", Bytes, "Result schema. Omitted when the tool returns no value.", func() { MinLength(1) })
	Field(9, "confirmation", ToolConfirmation, "Confirmation required before execution.")
	Field(10, "bounds", ToolBounds, "Result bounds and paging relationship.")
	Field(11, "server_data", ArrayOfRequired(ServiceExecutionData), "Allowed server data kinds and their execution schemas.")
	Required("registration_token", "toolset", "tool", "title", "mode", "arguments_schema")
})

// ServiceExecutionData keeps the schema and audience of one server data kind.
var ServiceExecutionData = Type("ServiceExecutionData", func() {
	Description("Schema and audience for one kind of saved service data.")
	Field(1, "kind", String, "Unique data kind returned by this operation.", func() { MinLength(1) })
	Field(2, "audience", String, "Readers permitted to receive the data.", func() { Enum("timeline", "internal", "evidence") })
	Field(3, "schema", Bytes, "Complete schema for the data.", func() { MinLength(1) })
	Field(4, "native_image", Boolean, "Whether this evidence kind contains a typed image source.", func() {
		Default(false)
	})
	Required("kind", "audience", "schema")
})
