// Package modelmetadata names provider metadata shared by transcript operations
// and the adapters that produce and replay it.
package modelmetadata

// VertexThoughtSignatures contains the compact JSON signature-ownership record
// for Gemini ThoughtSignature bytes that arrived on non-thought,
// non-functionCall parts (text parts and standalone empty-text signature parts).
const VertexThoughtSignatures = "vertex_thought_signatures_v1"

// WithoutVertexReasoning removes Vertex thought-signature metadata from
// already owned message metadata.
func WithoutVertexReasoning(meta map[string]any) {
	delete(meta, VertexThoughtSignatures)
}
