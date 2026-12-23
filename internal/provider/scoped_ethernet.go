package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

type scopedEthernetModel struct {
	Node      types.String `tfsdk:"node"`
	Name      types.String `tfsdk:"name"`
	CIDR      types.String `tfsdk:"cidr"`
	CIDR6     types.String `tfsdk:"cidr6"`
	Gateway   types.String `tfsdk:"gateway"`
	Gateway6  types.String `tfsdk:"gateway6"`
	Autostart types.Bool   `tfsdk:"autostart"`
	ChangeID  types.String `tfsdk:"change_id"`
}

func (m *scopedEthernetModel) target() (string, string) {
	return m.Node.ValueString(), m.Name.ValueString()
}

func (m *scopedEthernetModel) settings() transport.HostEthernet {
	return transport.HostEthernet{
		CIDR:      m.CIDR.ValueString(),
		CIDR6:     m.CIDR6.ValueString(),
		Gateway:   m.Gateway.ValueString(),
		Gateway6:  m.Gateway6.ValueString(),
		Autostart: transport.NetworkFlag(m.Autostart.ValueBool()),
	}
}

func (m *scopedEthernetModel) observe(settings transport.HostEthernet) {
	m.CIDR = optionalNetworkString(settings.CIDR)
	m.CIDR6 = optionalNetworkString(settings.CIDR6)
	m.Gateway = optionalNetworkString(settings.Gateway)
	m.Gateway6 = optionalNetworkString(settings.Gateway6)
	m.Autostart = types.BoolValue(bool(settings.Autostart))
}

type scopedEthernetResource struct {
	hostNetworkResource[transport.HostEthernet]
}

func newScopedEthernetResource() *scopedEthernetResource {
	return &scopedEthernetResource{
		hostNetworkResource[transport.HostEthernet]{
			suffix: "_host_ethernet",
			description: "Import an existing physical port with optional static addresses. " +
				"The node applies changes to that port immediately.",
			newModel: func() hostNetworkModel[transport.HostEthernet] {
				return &scopedEthernetModel{}
			},
			attributes: map[string]schema.Attribute{
				networkNameField:      interfaceNameAttribute(),
				"cidr":                optionalEthernetText("IPv4 address and prefix."),
				"cidr6":               optionalEthernetText("IPv6 address and prefix."),
				"gateway":             optionalEthernetText("IPv4 default gateway."),
				"gateway6":            optionalEthernetText("IPv6 default gateway."),
				networkAutostartField: schema.BoolAttribute{Required: true},
			},
		},
	}
}

func (r *scopedEthernetResource) ValidateConfig(
	ctx context.Context,
	req resource.ValidateConfigRequest,
	resp *resource.ValidateConfigResponse,
) {
	var model scopedEthernetModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() || model.CIDR.IsUnknown() || model.CIDR6.IsUnknown() {
		return
	}

	if err := checkEthernetSettings(transport.EthernetSettings{
		CIDR:     model.CIDR.ValueString(),
		CIDR6:    model.CIDR6.ValueString(),
		Gateway:  model.Gateway.ValueString(),
		Gateway6: model.Gateway6.ValueString(),
	}); err != nil {
		resp.Diagnostics.AddError("Invalid Ethernet interface settings", err.Error())
	}
}

func (r *scopedEthernetResource) Create(
	_ context.Context,
	_ resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	resp.Diagnostics.AddError(
		"Import the Ethernet interface",
		"Import the existing port with its node:interface ID before changing its settings.",
	)
}
