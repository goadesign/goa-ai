// Package registrycontract saves and restores the execution contract for an
// independent service operation. Invocation identity belongs to the run input.
package registrycontract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/rawjson"
	"goa.design/goa-ai/runtime/agent/tools"
	toolcontract "goa.design/goa-ai/runtime/toolregistry/contract"
)

type (
	// ServiceExecution contains the provider identity and selected service codecs.
	ServiceExecution struct {
		// RegistrationToken identifies the original provider registration.
		RegistrationToken string
		// Toolset is the registered provider route.
		Toolset string
		// Title is the provider's display label for this operation.
		Title string
		// RequiredLabels are provider-required run labels.
		RequiredLabels []string
		// Spec contains the selected argument, result and server data codecs.
		Spec tools.ToolSpec
	}

	// savedServiceContract retains only the data needed after service acceptance.
	// The caller retains the tool identity and text-only policy in the run input.
	savedServiceContract struct {
		Version         string                        `json:"version"`
		Title           string                        `json:"title"`
		ArgumentsSchema rawjson.Message               `json:"arguments_schema"`
		RequiredLabels  []string                      `json:"required_labels,omitempty"`
		ResultSchema    rawjson.Message               `json:"result_schema,omitempty"`
		Confirmation    *genregistry.ToolConfirmation `json:"confirmation,omitempty"`
		Bounds          *genregistry.ToolBounds       `json:"bounds,omitempty"`
		ServerData      []savedServiceData            `json:"server_data,omitempty"`
	}

	// savedServiceData retains the executable portion of one server-only data kind.
	savedServiceData struct {
		Kind        string          `json:"kind"`
		Audience    string          `json:"audience"`
		Schema      rawjson.Message `json:"schema"`
		NativeImage bool            `json:"native_image,omitempty"`
	}
)

const savedServiceContractVersion = "service-contract-v1"

// ReadServiceContract restores the selected codecs from a service run record.
// The caller supplies the validated target and policy from the same run input.
func ReadServiceContract(
	contract rawjson.Message, name tools.Ident, toolset, registrationToken string, textOnly bool,
) (*ServiceExecution, error) {
	saved, err := decodeServiceContract(contract)
	if err != nil {
		return nil, err
	}
	execution := toolcontract.ServiceExecutionContract{
		ArgumentsSchema: saved.ArgumentsSchema,
		ResultSchema:    saved.ResultSchema,
		Confirmation:    saved.Confirmation,
		Bounds:          saved.Bounds,
	}
	for _, item := range saved.ServerData {
		execution.ServerData = append(execution.ServerData, toolcontract.ServiceExecutionData{
			Kind: item.Kind, Audience: item.Audience, Schema: item.Schema, NativeImage: item.NativeImage,
		})
	}
	spec, err := toolcontract.CompileServiceExecution(name, execution, textOnly)
	if err != nil {
		return nil, err
	}
	return &ServiceExecution{
		RegistrationToken: registrationToken, Toolset: toolset, Title: saved.Title,
		RequiredLabels: saved.RequiredLabels, Spec: spec,
	}, nil
}

// ReadServiceExecution restores a legacy service run with a direct binding.
// The caller supplies the saved subject's tool and its execution policy.
func ReadServiceExecution(binding *tools.RegistryBinding, name tools.Ident, textOnly bool) (*ServiceExecution, error) {
	resolved, declaration, err := readDirectServiceDeclaration(binding, name)
	if err != nil {
		return nil, err
	}
	spec, err := toolcontract.SelectExecution(resolved.Specs[name], textOnly)
	if err != nil {
		return nil, err
	}
	return &ServiceExecution{
		RegistrationToken: resolved.Registered.RegistrationToken, Toolset: resolved.Registered.Toolset.Name,
		Title: declaration.ConsumerContract.Title, RequiredLabels: declaration.ConsumerContract.RequiredLabels,
		Spec: spec,
	}, nil
}

// ServiceExecutionTitle reads the title for a scheduled event from a legacy
// direct binding. These events retain the tool identity without the run policy.
func ServiceExecutionTitle(binding *tools.RegistryBinding, name tools.Ident) (string, error) {
	_, declaration, err := readDirectServiceDeclaration(binding, name)
	if err != nil {
		return "", err
	}
	return declaration.ConsumerContract.Title, nil
}

// SelectServiceContract saves the selected execution contract for an independent
// service run. Resolve first validates the registration and paging partners.
func (r *Resolution) SelectServiceContract(name tools.Ident, textOnly bool) (rawjson.Message, error) {
	declaration, err := r.Declaration(name)
	if err != nil {
		return nil, err
	}
	contract := declaration.ConsumerContract
	if r.compiled || r.Source != nil || contract.Kind != serviceKind {
		return nil, fmt.Errorf("tool %q is not an independent service operation", name)
	}
	if contract.Confirmation != nil && contract.Result == nil {
		return nil, errors.New("service execution confirmation requires a result schema")
	}
	spec, err := toolcontract.SelectExecution(r.Specs[name], textOnly)
	if err != nil {
		return nil, err
	}
	saved := savedServiceContract{
		Version:         savedServiceContractVersion,
		Title:           contract.Title,
		ArgumentsSchema: spec.ExecutionPayloadSchema,
		RequiredLabels:  contract.RequiredLabels,
		Confirmation:    contract.Confirmation,
		Bounds:          contract.Bounds,
	}
	if contract.Result != nil {
		saved.ResultSchema = declaration.ResultSchema
	}
	for _, item := range contract.ServerData {
		saved.ServerData = append(saved.ServerData, savedServiceData{
			Kind: item.Kind, Audience: item.Audience, Schema: item.Schema, NativeImage: item.NativeImage,
		})
	}
	encoded, err := json.Marshal(saved)
	if err != nil {
		return nil, fmt.Errorf("encode service contract: %w", err)
	}
	return encoded, nil
}

// decodeServiceContract checks the saved format before compiling its schemas.
func decodeServiceContract(contract rawjson.Message) (savedServiceContract, error) {
	var saved savedServiceContract
	if !utf8.Valid(contract) {
		return saved, errors.New("service contract contains invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(contract))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&saved); err != nil {
		return saved, fmt.Errorf("decode service contract: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return saved, errors.New("service contract has trailing data")
	}
	if saved.Version != savedServiceContractVersion {
		return saved, fmt.Errorf("unknown service contract version %q", saved.Version)
	}
	if saved.Title == "" {
		return saved, errors.New("service contract title is required")
	}
	for index, label := range saved.RequiredLabels {
		if label == "" {
			return saved, fmt.Errorf("service contract required_labels[%d] is empty", index)
		}
	}
	return saved, nil
}

// readDirectServiceDeclaration validates the original provider declaration in a
// legacy service event or workflow start.
func readDirectServiceDeclaration(binding *tools.RegistryBinding, name tools.Ident) (*Resolution, *genregistry.ToolSchema, error) {
	selected, err := decodeSelection(binding)
	if err != nil {
		return nil, nil, err
	}
	direct, ok := selected.Selection.AsDirect()
	if !ok {
		return nil, nil, errors.New("independent service execution requires a direct selection")
	}
	resolved, err := Resolve(direct)
	if err != nil {
		return nil, nil, err
	}
	declaration, err := resolved.Declaration(name)
	if err != nil {
		return nil, nil, err
	}
	if declaration.ConsumerContract.Kind != serviceKind {
		return nil, nil, errors.New("saved selection is not a service operation")
	}
	return resolved, declaration, nil
}
