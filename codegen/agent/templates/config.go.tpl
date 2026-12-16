// {{ .ConfigType }} configures the {{ .StructName }} agent package.
type {{ .ConfigType }} struct {
    // Planner provides the concrete planner implementation used by the agent.
    Planner {{ .PlannerAlias }}.Planner
{{- if .RequiresInputPreparation }}
    // PrepareInputs loads the application's accepted context and installs each
    // declared binding with its generated typed helper before model planning.
    PrepareInputs func({{ .ContextAlias }}.Context, *{{ .RuntimeAlias }}.RegistryCatalog) error
{{- end }}
{{- if .RunPolicy.History }}
    {{- if eq .RunPolicy.History.Mode "compress" }}
    // HistoryModel writes summaries of older messages. The destination client
    // for each actual model request supplies its token counts separately.
    HistoryModel {{ .ModelAlias }}.Client

    // HistoryCompression overrides the DSL compression defaults for this
    // deployment. Leave nil to use the generated defaults. Set this when the
    // configured destination model has a different context window or operational
    // budget than the design-time default.
    HistoryCompression *{{ .RuntimeAlias }}.HistoryCompressionConfig
    {{- end }}
{{- end }}
{{- if .RunPolicy.Thinking }}
    // Thinking replaces the design's Thinking policy for this agent's planner
    // model calls in this deployment. Leave nil to use the design's policy. A
    // request that names its own Thinking is sent unchanged.
{{- else }}
    // Thinking is this agent's reasoning choice for planner model calls in
    // this deployment. Leave nil to let each request, and then the provider,
    // decide. A request that names its own Thinking is sent unchanged.
{{- end }}
    Thinking *{{ .ModelAlias }}.ThinkingOptions
}

// Validate ensures the configuration is usable.
func (c {{ .ConfigType }}) Validate() error {
    if c.Planner == nil {
        return {{ .ErrorsAlias }}.New("planner is required")
    }
{{- if .RequiresInputPreparation }}
    if c.PrepareInputs == nil {
        return {{ .ErrorsAlias }}.New("input preparation is required for declared bindings")
    }
{{- end }}
{{- if .RunPolicy.History }}
    {{- if eq .RunPolicy.History.Mode "compress" }}
    if c.HistoryModel == nil {
        return {{ .ErrorsAlias }}.New("history model is required when Compress history policy is configured")
    }
    if c.HistoryCompression != nil {
        if err := c.HistoryCompression.Validate(); err != nil {
            return err
        }
    }
    {{- end }}
{{- end }}
    if c.Thinking != nil {
        if err := c.Thinking.Validate(); err != nil {
            return {{ .FmtAlias }}.Errorf("thinking: %w", err)
        }
    }
    return nil
}
