package model

// This file verifies that request-wide limits run before cloning allocates
// framework-owned slices or byte buffers.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCloneRequestUsesOneAggregateByteBudget(t *testing.T) {
	half := strings.Repeat("x", maxDynamicValueBytes/2+1)
	request := &Request{
		Messages: []*Message{{
			Role:  ConversationRoleUser,
			Parts: []Part{TextPart{Text: half}},
		}},
		StructuredOutput: &StructuredOutput{
			Name:   "result",
			Schema: []byte(half),
		},
	}

	_, err := cloneRequest(request)

	require.ErrorContains(t, err, "maximum byte size")
}

func TestCloneRequestBoundsInlineMediaSeparately(t *testing.T) {
	image := ImagePart{Format: ImageFormatPNG, Bytes: make([]byte, 4<<20)}
	notes := DocumentPart{Name: "notes", Format: DocumentFormatTXT, Bytes: make([]byte, 1<<20)}
	pdf := DocumentPart{
		Name:   "manual",
		Format: DocumentFormatPDF,
		Bytes:  make([]byte, maxInlineMediaBytes-len(image.Bytes)-len(notes.Bytes)),
	}
	fixedBytes := 2*len(ConversationRoleUser) + len(image.Format) +
		len(notes.Name) + len(notes.Format) + len(pdf.Name) + len(pdf.Format)
	for _, test := range []struct {
		name       string
		extraText  int
		extraMedia int
		wantErr    string
	}{
		{name: "both limits full"},
		{name: "media over limit", extraMedia: 1, wantErr: "inline media exceeds maximum byte size"},
		{name: "text over limit", extraText: 1, wantErr: "dynamic value exceeds maximum byte size"},
	} {
		t.Run(test.name, func(t *testing.T) {
			last := pdf
			last.Bytes = make([]byte, len(pdf.Bytes)+test.extraMedia)
			text := TextPart{Text: strings.Repeat("x", maxDynamicValueBytes-fixedBytes+test.extraText)}
			_, err := cloneRequest(&Request{Messages: []*Message{
				{Role: ConversationRoleUser, Parts: []Part{image, notes}},
				{Role: ConversationRoleUser, Parts: []Part{last, text}},
			}})
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestCloneRequestRejectsCollectionBeforeAllocatingCopy(t *testing.T) {
	request := &Request{
		Tools: make([]*ToolDefinition, maxDynamicValueVisits+1),
	}

	_, err := cloneRequest(request)

	require.ErrorContains(t, err, "maximum visited values")
}

func TestCloneRequestRejectsOversizedToolSchemaBeforeCopy(t *testing.T) {
	request := &Request{
		Tools: []*ToolDefinition{{
			Name: "lookup",
			Input: ToolInput{
				jsonSchema: []byte(strings.Repeat(" ", maxToolSchemaBytes+1)),
			},
		}},
	}

	_, err := cloneRequest(request)

	require.ErrorContains(t, err, "schema uses")
	require.ErrorContains(t, err, "maximum is")
}
