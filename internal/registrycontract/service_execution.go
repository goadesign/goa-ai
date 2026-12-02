// Package registrycontract reads the selected contract for an independent service call.
// They do not need catalog descriptions, search data, or model argument fields.
package registrycontract

import (
	"errors"
	"fmt"

	genregistry "goa.design/goa-ai/registry/gen/registry"
	"goa.design/goa-ai/runtime/agent/tools"
	toolcontract "goa.design/goa-ai/runtime/toolregistry/contract"
)

// ServiceExecution contains the provider identity and selected service codecs.
type ServiceExecution struct {
	// RegistrationToken identifies the original provider registration.
	RegistrationToken string
	// Toolset is the registered provider route.
	Toolset string
	// RequiredLabels are provider-required run labels.
	RequiredLabels []string
	// Spec contains the selected argument, result and server data codecs.
	Spec tools.ToolSpec
}

// ReadServiceExecution restores a direct or compact independent service call.
// The caller supplies the saved subject's tool and the saved execution policy.
func ReadServiceExecution(binding *tools.RegistryBinding, name tools.Ident, textOnly bool) (*ServiceExecution, error) {
	selected, err := decodeSelection(binding)
	if err != nil {
		return nil, err
	}
	if service, ok := selected.Selection.AsServiceExecution(); ok {
		if service.Tool != string(name) || (service.Mode == "text_only") != textOnly {
			return nil, errors.New("saved service execution differs from the tool or policy")
		}
		spec, err := toolcontract.CompileServiceExecution(service)
		if err != nil {
			return nil, err
		}
		return &ServiceExecution{
			RegistrationToken: service.RegistrationToken, Toolset: service.Toolset,
			RequiredLabels: service.RequiredLabels, Spec: spec,
		}, nil
	}
	direct, ok := selected.Selection.AsDirect()
	if !ok {
		return nil, errors.New("independent service execution requires a direct or service execution selection")
	}
	resolved, err := Resolve(direct)
	if err != nil {
		return nil, err
	}
	declaration, err := resolved.Declaration(name)
	if err != nil {
		return nil, err
	}
	if declaration.ConsumerContract.Kind != serviceKind {
		return nil, errors.New("saved selection is not a service operation")
	}
	spec, err := toolcontract.SelectExecution(resolved.Specs[name], textOnly)
	if err != nil {
		return nil, err
	}
	return &ServiceExecution{
		RegistrationToken: direct.RegistrationToken, Toolset: direct.Toolset.Name,
		RequiredLabels: declaration.ConsumerContract.RequiredLabels, Spec: spec,
	}, nil
}

// SelectServiceExecution saves only the selected independent service contract.
// Resolve must first validate the complete registration and its paging partners.
func (r *Resolution) SelectServiceExecution(registry string, name tools.Ident, textOnly bool) (*tools.RegistryBinding, error) {
	declaration, err := r.Declaration(name)
	if err != nil {
		return nil, err
	}
	contract := declaration.ConsumerContract
	if r.compiled || r.Source != nil || contract.Kind != serviceKind {
		return nil, fmt.Errorf("tool %q is not an independent service operation", name)
	}
	spec, err := toolcontract.SelectExecution(r.Specs[name], textOnly)
	if err != nil {
		return nil, err
	}
	mode := "unrestricted"
	if textOnly {
		mode = "text_only"
	}
	saved := &genregistry.ServiceExecutionSelection{
		RegistrationToken: r.Registered.RegistrationToken,
		Toolset:           r.Registered.Toolset.Name, Tool: string(name), Title: contract.Title,
		Mode: mode, ArgumentsSchema: spec.ExecutionPayloadSchema,
		RequiredLabels: contract.RequiredLabels, Confirmation: contract.Confirmation,
		Bounds: contract.Bounds,
	}
	if contract.Result != nil {
		saved.ResultSchema = declaration.ResultSchema
	}
	for _, item := range contract.ServerData {
		saved.ServerData = append(saved.ServerData, &genregistry.ServiceExecutionData{
			Kind: item.Kind, Audience: item.Audience, Schema: item.Schema, NativeImage: item.NativeImage,
		})
	}
	return encodeBinding(registry, genregistry.NewRegistrySelectionKindServiceExecution(saved))
}

// ServiceExecutionTitle reads the saved title without selecting an input mode.
// Scheduled service events save their subject and binding without a run policy.
func ServiceExecutionTitle(binding *tools.RegistryBinding, name tools.Ident) (string, error) {
	selected, err := decodeSelection(binding)
	if err != nil {
		return "", err
	}
	if service, ok := selected.Selection.AsServiceExecution(); ok {
		if service.Tool != string(name) {
			return "", errors.New("saved service execution differs from the event tool")
		}
		return service.Title, nil
	}
	direct, ok := selected.Selection.AsDirect()
	if !ok {
		return "", errors.New("independent service execution requires a direct or service execution selection")
	}
	resolved, err := Resolve(direct)
	if err != nil {
		return "", err
	}
	declaration, err := resolved.Declaration(name)
	if err != nil {
		return "", err
	}
	if declaration.ConsumerContract.Kind != serviceKind {
		return "", errors.New("saved event does not name a service operation")
	}
	return declaration.ConsumerContract.Title, nil
}
