package provider

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

const (
	maxBridgeDelay   = 30
	maxConntrackZone = 65535
	changeIDField    = "change_id"
)

var uplinkInterfaceName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,14}$`)

type hostNetworkModel[T transport.HostNetworkSettings] interface {
	target() (node, name string)
	settings() T
	observe(settings T)
}

type hostNetworkResource[T transport.HostNetworkSettings] struct {
	data        *providerData
	suffix      string
	description string
	attributes  map[string]schema.Attribute
	newModel    func() hostNetworkModel[T]
}

type bridgeModel struct {
	Node         types.String `tfsdk:"node"`
	Name         types.String `tfsdk:"name"`
	Port         types.String `tfsdk:"port"`
	Autostart    types.Bool   `tfsdk:"autostart"`
	DHCP4        types.Bool   `tfsdk:"dhcp4"`
	SLAAC        types.Bool   `tfsdk:"slaac"`
	STP          types.Bool   `tfsdk:"stp"`
	ForwardDelay types.Int64  `tfsdk:"forward_delay"`
	ChangeID     types.String `tfsdk:"change_id"`
}

func (m *bridgeModel) target() (string, string) {
	return m.Node.ValueString(), m.Name.ValueString()
}

func (m *bridgeModel) settings() transport.HostBridge {
	return transport.HostBridge{
		Port:         m.Port.ValueString(),
		Autostart:    transport.NetworkFlag(m.Autostart.ValueBool()),
		DHCP4:        transport.NetworkFlag(m.DHCP4.ValueBool()),
		SLAAC:        transport.NetworkFlag(m.SLAAC.ValueBool()),
		STP:          transport.NetworkFlag(m.STP.ValueBool()),
		ForwardDelay: m.ForwardDelay.ValueInt64(),
	}
}

func (m *bridgeModel) observe(settings transport.HostBridge) {
	m.Port = types.StringValue(settings.Port)
	m.Autostart = types.BoolValue(bool(settings.Autostart))
	m.DHCP4 = types.BoolValue(bool(settings.DHCP4))
	m.SLAAC = types.BoolValue(bool(settings.SLAAC))
	m.STP = types.BoolValue(bool(settings.STP))
	m.ForwardDelay = types.Int64Value(settings.ForwardDelay)
}

func hostPortAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Required: true,
		Validators: []validator.String{
			stringvalidator.RegexMatches(uplinkInterfaceName, "must be an interface name"),
		},
	}
}

func hostPortNameAttribute() schema.StringAttribute {
	name := hostPortAttribute()
	name.PlanModifiers = []planmodifier.String{stringplanmodifier.RequiresReplace()}

	return name
}

func newHostBridgeResource() *hostNetworkResource[transport.HostBridge] {
	return &hostNetworkResource[transport.HostBridge]{
		suffix:      "_host_network_bridge",
		description: "Stages a single-port uplink in interfaces.d. Use change_id to trigger the Proxmox network applier.",
		newModel:    func() hostNetworkModel[transport.HostBridge] { return &bridgeModel{} },
		attributes: map[string]schema.Attribute{
			networkNameField:      hostPortNameAttribute(),
			"port":                hostPortAttribute(),
			networkAutostartField: schema.BoolAttribute{Required: true},
			"dhcp4":               schema.BoolAttribute{Required: true},
			"slaac": schema.BoolAttribute{
				Required:    true,
				Description: "Enable automatic IPv6 addressing while forwarding.",
			},
			"stp": schema.BoolAttribute{Required: true},
			"forward_delay": schema.Int64Attribute{
				Required:   true,
				Validators: []validator.Int64{int64validator.Between(0, maxBridgeDelay)},
			},
		},
	}
}

type dhcpModel struct {
	Node     types.String `tfsdk:"node"`
	Wait     types.Bool   `tfsdk:"wait"`
	UseDNS   types.Bool   `tfsdk:"use_dns"`
	ChangeID types.String `tfsdk:"change_id"`
}

func (m *dhcpModel) target() (string, string) {
	return m.Node.ValueString(), ""
}

func (m *dhcpModel) settings() transport.HostDHCP {
	return transport.HostDHCP{
		Wait:   transport.NetworkFlag(m.Wait.ValueBool()),
		UseDNS: transport.NetworkFlag(m.UseDNS.ValueBool()),
	}
}

func (m *dhcpModel) observe(settings transport.HostDHCP) {
	m.Wait = types.BoolValue(bool(settings.Wait))
	m.UseDNS = types.BoolValue(bool(settings.UseDNS))
}

func newHostDHCPResource() *hostNetworkResource[transport.HostDHCP] {
	return &hostNetworkResource[transport.HostDHCP]{
		suffix:      "_host_dhcp",
		description: "Stages the node's DHCP startup and resolver policy.",
		newModel:    func() hostNetworkModel[transport.HostDHCP] { return &dhcpModel{} },
		attributes: map[string]schema.Attribute{
			"wait": schema.BoolAttribute{
				Required:    true,
				Description: "Wait for a DHCP lease during network startup.",
			},
			"use_dns": schema.BoolAttribute{
				Required:    true,
				Description: "Request DNS settings from the DHCP server.",
			},
		},
	}
}

type masqueradeModel struct {
	Node          types.String `tfsdk:"node"`
	Interface     types.String `tfsdk:"interface"`
	TableName     types.String `tfsdk:"table_name"`
	IPv4CIDR      types.String `tfsdk:"ipv4_cidr"`
	IPv6CIDR      types.String `tfsdk:"ipv6_cidr"`
	ConntrackZone types.Int64  `tfsdk:"conntrack_zone"`
	ChangeID      types.String `tfsdk:"change_id"`
}

func (m *masqueradeModel) target() (string, string) {
	return m.Node.ValueString(), ""
}

func (m *masqueradeModel) settings() transport.HostMasquerade {
	return transport.HostMasquerade{
		Interface:     m.Interface.ValueString(),
		TableName:     m.TableName.ValueString(),
		IPv4CIDR:      m.IPv4CIDR.ValueString(),
		IPv6CIDR:      m.IPv6CIDR.ValueString(),
		ConntrackZone: m.ConntrackZone.ValueInt64(),
	}
}

func (m *masqueradeModel) observe(settings transport.HostMasquerade) {
	m.Interface = types.StringValue(settings.Interface)
	m.TableName = types.StringValue(settings.TableName)
	m.IPv4CIDR = types.StringValue(settings.IPv4CIDR)
	m.IPv6CIDR = types.StringValue(settings.IPv6CIDR)
	m.ConntrackZone = types.Int64Value(settings.ConntrackZone)
}

func newHostMasqueradeResource() *hostNetworkResource[transport.HostMasquerade] {
	return &hostNetworkResource[transport.HostMasquerade]{
		suffix:      "_host_masquerade",
		description: "Stages source address translation and limits nftables service cleanup to the managed table.",
		newModel:    func() hostNetworkModel[transport.HostMasquerade] { return &masqueradeModel{} },
		attributes: map[string]schema.Attribute{
			"interface": hostPortAttribute(),
			"table_name": schema.StringAttribute{
				Required: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(
						regexp.MustCompile(`^[a-z][a-z0-9_]{0,30}$`),
						"must be a valid table name",
					),
				},
			},
			"ipv4_cidr": schema.StringAttribute{Required: true},
			"ipv6_cidr": schema.StringAttribute{Required: true},
			"conntrack_zone": schema.Int64Attribute{
				Required:   true,
				Validators: []validator.Int64{int64validator.Between(1, maxConntrackZone)},
			},
		},
	}
}

func (r *hostNetworkResource[T]) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + r.suffix
}

func (r *hostNetworkResource[T]) Configure(
	_ context.Context,
	req resource.ConfigureRequest,
	resp *resource.ConfigureResponse,
) {
	r.data = providerDataFrom(req, resp)
}

func (r *hostNetworkResource[T]) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	attributes := map[string]schema.Attribute{
		nodeAttributeName: guestAttributes()[nodeAttributeName],
		changeIDField: schema.StringAttribute{
			Computed:    true,
			Description: "Changes after the provider verifies a write.",
		},
	}
	maps.Copy(attributes, r.attributes)

	resp.Schema = schema.Schema{
		Description: r.description + " Removing this resource leaves the host configuration in place.",
		Attributes:  attributes,
	}
}

func (r *hostNetworkResource[T]) ImportState(
	ctx context.Context,
	req resource.ImportStateRequest,
	resp *resource.ImportStateResponse,
) {
	if _, named := r.attributes[networkNameField]; named {
		importNodeInterface(ctx, req, resp, networkNameField)

		return
	}

	resource.ImportStatePassthroughID(ctx, path.Root(nodeAttributeName), req, resp)
}

func (r *hostNetworkResource[T]) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	model := r.newModel()
	resp.Diagnostics.Append(req.State.Get(ctx, model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	node, name := model.target()
	current, err := transport.ReadHostNetwork[T](ctx, r.data.client, node, name)
	if err != nil {
		resp.Diagnostics.AddError("Read host network configuration", err.Error())

		return
	}

	if current == nil {
		resp.State.RemoveResource(ctx)

		return
	}

	model.observe(*current)
	resp.Diagnostics.Append(resp.State.Set(ctx, model)...)
	var changeID types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(changeIDField), &changeID)...)
	if changeID.IsNull() {
		resp.Diagnostics.Append(
			resp.State.SetAttribute(ctx, path.Root(changeIDField), "imported")...,
		)
	}
}

func (r *hostNetworkResource[T]) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	r.apply(ctx, req.Plan, &resp.State, &resp.Diagnostics, true)
}

func (r *hostNetworkResource[T]) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	r.apply(ctx, req.Plan, &resp.State, &resp.Diagnostics, false)
}

func (r *hostNetworkResource[T]) Delete(
	context.Context,
	resource.DeleteRequest,
	*resource.DeleteResponse,
) {
	// Removing the host uplink would disconnect the API.
}

func (r *hostNetworkResource[T]) apply(
	ctx context.Context,
	plan tfsdk.Plan,
	state *tfsdk.State,
	diags *diag.Diagnostics,
	creating bool,
) {
	model := r.newModel()
	diags.Append(plan.Get(ctx, model)...)
	if diags.HasError() {
		return
	}

	node, name := model.target()
	defer r.data.hostTargetLocks.lock(node, "host-network")()
	client := r.data.client
	current, err := transport.ReadHostNetwork[T](ctx, client, node, name)
	if err != nil {
		diags.AddError("Read host network configuration", err.Error())

		return
	}

	desired := model.settings()
	if current != nil && *current != desired && creating {
		diags.AddError(
			"Import existing host network configuration",
			fmt.Sprintf("Import the existing configuration on node %q before changing it.", node),
		)

		return
	}

	if current == nil || *current != desired {
		if err := transport.StageHostNetwork(ctx, client, node, name, desired); err != nil {
			diags.AddError("Stage host network configuration", err.Error())

			return
		}

		current, err = transport.ReadHostNetwork[T](ctx, client, node, name)
		if err != nil {
			diags.AddError("Verify host network configuration", err.Error())

			return
		}

		if current == nil || *current != desired {
			diags.AddError(
				"Verify host network configuration",
				"The node did not save the requested settings.",
			)

			return
		}
	}

	diags.Append(state.Set(ctx, model)...)
	diags.Append(state.SetAttribute(ctx, path.Root(changeIDField), rand.Text())...)
}
