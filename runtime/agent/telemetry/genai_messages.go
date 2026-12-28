// This file summarizes typed media parts for opted-in message capture. Ordinary
// text and tool values, including quoted media information, remain verbatim.
package telemetry

import (
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"

	"goa.design/goa-ai/runtime/agent/model"
)

type genAIInputMessage struct {
	Role  model.ConversationRole `json:"role"`
	Parts []any                  `json:"parts"`
}

type genAIOutputMessage struct {
	Role         model.ConversationRole `json:"role"`
	Parts        []any                  `json:"parts"`
	FinishReason string                 `json:"finish_reason,omitempty"`
}

type genAITextPart struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

type genAIToolCallPart struct {
	Type      string `json:"type"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments any    `json:"arguments,omitempty"`
}

type genAIToolCallResponsePart struct {
	Type     string `json:"type"`
	ID       string `json:"id,omitempty"`
	Response any    `json:"response"`
}

// genAIMediaPart describes one attachment without retaining its content or
// location. SizeBytes is absent for URI sources whose size is not known here.
type genAIMediaPart struct {
	Type       string `json:"type"`
	Modality   string `json:"modality"`
	MIMEType   string `json:"mime_type,omitempty"`
	SizeBytes  *int   `json:"size_bytes,omitempty"`
	ChunkCount int    `json:"chunk_count,omitempty"`
}

// GenAIInputMessagesAttr serializes input messages to the OpenTelemetry GenAI
// message schema as a JSON string attribute. Message content can be sensitive;
// callers must opt in explicitly and should avoid enabling this by default.
// Image, document and citation parts omit their file payloads and source
// metadata. Text and tool values remain verbatim, including quoted sources.
// Reasoning is excluded; messages without serializable parts are skipped.
func GenAIInputMessagesAttr(messages []*model.Message) (attribute.KeyValue, bool, error) {
	if len(messages) == 0 {
		return attribute.KeyValue{}, false, nil
	}
	out := make([]genAIInputMessage, 0, len(messages))
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		parts := genAIParts(msg.Parts)
		if len(parts) == 0 {
			continue
		}
		out = append(out, genAIInputMessage{
			Role:  msg.Role,
			Parts: parts,
		})
	}
	if len(out) == 0 {
		return attribute.KeyValue{}, false, nil
	}
	attr, err := genAIMessagesAttr(AttrGenAIInputMessages, out)
	if err != nil {
		return attribute.KeyValue{}, false, err
	}
	return attr, true, nil
}

// GenAIOutputMessagesAttr serializes output messages to the OpenTelemetry GenAI
// message schema as a JSON string attribute. Message content can be sensitive;
// callers must opt in explicitly and should avoid enabling this by default.
// Image, document and citation parts omit their file payloads and source
// metadata. Text and tool values remain verbatim, including quoted sources.
// Reasoning is excluded; messages without serializable parts are skipped.
func GenAIOutputMessagesAttr(messages []model.Message, finishReason string) (attribute.KeyValue, bool, error) {
	if len(messages) == 0 {
		return attribute.KeyValue{}, false, nil
	}
	out := make([]genAIOutputMessage, 0, len(messages))
	for _, msg := range messages {
		parts := genAIParts(msg.Parts)
		if len(parts) == 0 {
			continue
		}
		out = append(out, genAIOutputMessage{
			Role:         msg.Role,
			Parts:        parts,
			FinishReason: finishReason,
		})
	}
	if len(out) == 0 {
		return attribute.KeyValue{}, false, nil
	}
	attr, err := genAIMessagesAttr(AttrGenAIOutputMessages, out)
	if err != nil {
		return attribute.KeyValue{}, false, err
	}
	return attr, true, nil
}

func genAIMessagesAttr(key attribute.Key, messages any) (attribute.KeyValue, error) {
	data, err := json.Marshal(messages)
	if err != nil {
		return attribute.KeyValue{}, err
	}
	return key.String(string(data)), nil
}

func genAIParts(parts []model.Part) []any {
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		if mapped, ok := genAIPart(part); ok {
			out = append(out, mapped)
		}
	}
	return out
}

// genAIPart maps one transcript part onto its GenAI message schema shape. It
// reports ok=false for parts that are deliberately excluded from capture:
// reasoning blocks are high-volume, provider-internal, and redacted variants
// must never leak, so thinking content is dropped entirely.
func genAIPart(part model.Part) (any, bool) {
	switch v := part.(type) {
	case model.TextPart:
		return genAITextPart{Type: "text", Content: v.Text}, true
	case model.ToolUsePart:
		return genAIToolCallPart{
			Type:      "tool_call",
			ID:        v.ID,
			Name:      v.Name,
			Arguments: v.Input,
		}, true
	case model.ToolResultPart:
		return genAIToolCallResponsePart{
			Type:     "tool_call_response",
			ID:       v.ToolUseID,
			Response: v.Content,
		}, true
	case model.ThinkingPart:
		return nil, false
	case model.ImagePart:
		size := len(v.Bytes)
		return genAIMediaPart{
			Type:      "blob",
			Modality:  "image",
			MIMEType:  imageMIMEType(v.Format),
			SizeBytes: &size,
		}, true
	case model.DocumentPart:
		return genAIDocumentPart(v), true
	case model.CitationsPart:
		return map[string]any{
			"type":           "citations",
			"content":        v.Text,
			"citation_count": len(v.Citations),
		}, true
	case model.CacheCheckpointPart:
		return map[string]any{
			"type": "cache_checkpoint",
		}, true
	default:
		return map[string]any{
			"type": "unknown",
		}, true
	}
}

// genAIDocumentPart records only the delivery kind, format and known raw size.
// Chunk sizes exclude separators because telemetry never joins their content.
func genAIDocumentPart(part model.DocumentPart) genAIMediaPart {
	out := genAIMediaPart{Modality: "document", MIMEType: documentMIMEType(part.Format)}
	var size int
	switch {
	case part.URI != "":
		out.Type = "uri"
		return out
	case len(part.Bytes) > 0:
		out.Type = "blob"
		size = len(part.Bytes)
	case part.Text != "":
		out.Type = "text"
		size = len(part.Text)
	case len(part.Chunks) > 0:
		out.Type = "text"
		out.ChunkCount = len(part.Chunks)
		for _, chunk := range part.Chunks {
			size += len(chunk)
		}
	default:
		// Keep an upstream missing-source violation visible without pretending
		// it was a valid empty document.
		return genAIMediaPart{Type: "unknown", Modality: "document"}
	}
	out.SizeBytes = &size
	return out
}

func imageMIMEType(format model.ImageFormat) string {
	switch format {
	case model.ImageFormatPNG:
		return "image/png"
	case model.ImageFormatJPEG:
		return "image/jpeg"
	case model.ImageFormatGIF:
		return "image/gif"
	case model.ImageFormatWEBP:
		return "image/webp"
	default:
		return ""
	}
}

func documentMIMEType(format model.DocumentFormat) string {
	switch format {
	case model.DocumentFormatPDF:
		return "application/pdf"
	case model.DocumentFormatCSV:
		return "text/csv"
	case model.DocumentFormatDOC:
		return "application/msword"
	case model.DocumentFormatDOCX:
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case model.DocumentFormatXLS:
		return "application/vnd.ms-excel"
	case model.DocumentFormatXLSX:
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case model.DocumentFormatHTML:
		return "text/html"
	case model.DocumentFormatTXT:
		return "text/plain"
	case model.DocumentFormatMD:
		return "text/markdown"
	default:
		return ""
	}
}
