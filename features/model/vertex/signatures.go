// Package vertex stores provider-private replay metadata for Gemini
// ThoughtSignature bytes that arrive on non-thought, non-functionCall wire
// parts (text parts and standalone empty-text signature parts). Signed Thought
// parts and FunctionCall parts carry their signatures directly on
// ThinkingPart.Signature and ToolUsePart.ThoughtSignature without metadata.
package vertex

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"goa.design/goa-ai/internal/modelmetadata"
	"goa.design/goa-ai/runtime/agent/model"
)

type (
	// vertexThoughtSignatures stores Vertex-private replay ownership for
	// ThoughtSignature bytes that arrived on text parts or standalone empty-text
	// parts. PartsSHA256 binds the attachment table to the exact canonical Parts
	// slice so reordered, edited, or stripped parts fail fast on replay instead
	// of shifting a signature onto another part.
	vertexThoughtSignatures struct {
		PartsSHA256 string                   `json:"parts_sha256"`
		Signatures  []vertexThoughtSignature `json:"signatures"`
	}

	// vertexThoughtSignature records one signature's wire owner and position
	// relative to the message's canonical Parts slice.
	vertexThoughtSignature struct {
		Owner     string `json:"owner"`
		Index     int    `json:"index"`
		Signature string `json:"signature"`
	}

	// decodedVertexSignatures indexes validated signature bytes for one
	// assistant message during encodeMessageParts.
	decodedVertexSignatures struct {
		textByIndex      map[int][]byte
		standaloneBefore map[int][][]byte
	}
)

const (
	vertexThoughtSignatureOwnerText       = "text"
	vertexThoughtSignatureOwnerStandalone = "standalone"
)

// hasVertexThoughtSignatures reports whether meta carries Vertex
// thought-signature replay metadata.
func hasVertexThoughtSignatures(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	_, ok := meta[modelmetadata.VertexThoughtSignatures]
	return ok
}

// attachVertexThoughtSignatures binds sigs to msg.Parts and stores the compact
// JSON string under modelmetadata.VertexThoughtSignatures.
func attachVertexThoughtSignatures(msg *model.Message, sigs []vertexThoughtSignature) error {
	if len(sigs) == 0 {
		return nil
	}
	digest, err := hashAssistantParts(msg.Parts)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(vertexThoughtSignatures{
		PartsSHA256: digest,
		Signatures:  sigs,
	})
	if err != nil {
		return fmt.Errorf("vertex: encode thought signature metadata: %w", err)
	}
	if msg.Meta == nil {
		msg.Meta = make(map[string]any)
	}
	msg.Meta[modelmetadata.VertexThoughtSignatures] = string(raw)
	return nil
}

// decodeVertexThoughtSignatures validates and decodes Vertex-private signature
// ownership metadata against the message's current Parts slice. Any unknown
// field, malformed base64, invalid owner/index, or parts digest mismatch fails
// fast instead of attaching a signature to the wrong wire part.
func decodeVertexThoughtSignatures(meta map[string]any, parts []model.Part) (*decodedVertexSignatures, error) {
	if len(meta) == 0 {
		return nil, nil
	}
	value, exists := meta[modelmetadata.VertexThoughtSignatures]
	if !exists {
		return nil, nil
	}
	raw, ok := value.(string)
	if !ok || raw == "" {
		return nil, errors.New("vertex: thought signature metadata must be a non-empty string")
	}
	var record vertexThoughtSignatures
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nil, fmt.Errorf("vertex: invalid thought signature metadata: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("vertex: thought signature metadata must contain one JSON value")
	}
	if len(record.Signatures) == 0 {
		return nil, errors.New("vertex: thought signature metadata has no signatures")
	}
	if record.PartsSHA256 == "" {
		return nil, errors.New("vertex: thought signature metadata is missing parts_sha256")
	}
	digest, err := hashAssistantParts(parts)
	if err != nil {
		return nil, err
	}
	if record.PartsSHA256 != digest {
		return nil, errors.New("vertex: thought signature metadata does not match message parts")
	}
	decoded := &decodedVertexSignatures{
		textByIndex:      make(map[int][]byte),
		standaloneBefore: make(map[int][][]byte),
	}
	for i, entry := range record.Signatures {
		if entry.Signature == "" {
			return nil, fmt.Errorf("vertex: thought signature metadata entry %d is missing signature", i)
		}
		sigBytes, err := base64.StdEncoding.DecodeString(entry.Signature)
		if err != nil || len(sigBytes) == 0 {
			return nil, fmt.Errorf("vertex: thought signature metadata entry %d has invalid base64 signature", i)
		}
		switch entry.Owner {
		case vertexThoughtSignatureOwnerText:
			if entry.Index < 0 || entry.Index >= len(parts) {
				return nil, fmt.Errorf("vertex: text thought signature references out-of-range part %d", entry.Index)
			}
			if _, ok := parts[entry.Index].(model.TextPart); !ok {
				return nil, fmt.Errorf("vertex: text thought signature references non-text part %d", entry.Index)
			}
			if _, exists := decoded.textByIndex[entry.Index]; exists {
				return nil, fmt.Errorf("vertex: duplicate thought signature for text part %d", entry.Index)
			}
			decoded.textByIndex[entry.Index] = sigBytes
		case vertexThoughtSignatureOwnerStandalone:
			if entry.Index < 0 || entry.Index > len(parts) {
				return nil, fmt.Errorf("vertex: standalone thought signature references out-of-range position %d", entry.Index)
			}
			decoded.standaloneBefore[entry.Index] = append(decoded.standaloneBefore[entry.Index], sigBytes)
		default:
			return nil, fmt.Errorf("vertex: unsupported thought signature owner %q", entry.Owner)
		}
	}
	return decoded, nil
}

// hashAssistantParts returns the lowercase hex SHA-256 digest of the canonical
// JSON representation of parts. Reusing model.Message.MarshalJSON keeps the
// digest stable across JSON run-log and gRPC gateway round trips while
// rejecting any reordering, edit, addition, or removal of parts.
func hashAssistantParts(parts []model.Part) (string, error) {
	data, err := json.Marshal(model.Message{
		Role:  model.ConversationRoleAssistant,
		Parts: parts,
	})
	if err != nil {
		return "", fmt.Errorf("vertex: hash assistant parts: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
