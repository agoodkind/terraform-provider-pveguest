package provider

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

const (
	sriovVFIndexField        = "vf"
	sriovVFIfnameField       = "vf_ifname"
	sriovVFActualIfnameField = "actual_ifname"
	sriovVFImportFormat      = "<node>/<ifname>/<vf>"
	sriovVFImportParts       = 3
)

var (
	_ resource.Resource                   = (*hostSRIOVVFResource)(nil)
	_ resource.ResourceWithConfigure      = (*hostSRIOVVFResource)(nil)
	_ resource.ResourceWithImportState    = (*hostSRIOVVFResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*hostSRIOVVFResource)(nil)
	_ resource.ResourceWithValidateConfig = (*hostSRIOVVFResource)(nil)
)

type hostSRIOVVFModel struct {
	Node         types.String `tfsdk:"node"`
	Ifname       types.String `tfsdk:"ifname"`
	VF           types.Int64  `tfsdk:"vf"`
	MAC          types.String `tfsdk:"mac"`
	Driver       types.String `tfsdk:"driver"`
	VFIfname     types.String `tfsdk:"vf_ifname"`
	PCI          types.String `tfsdk:"pci"`
	ActualIfname types.String `tfsdk:"actual_ifname"`
	InContainer  types.Bool   `tfsdk:"in_container"`
	Reconciled   types.Bool   `tfsdk:"reconciled"`
}

type hostSRIOVVFResource struct{ data *providerData }

func (r *hostSRIOVVFResource) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_host_sriov_vf"
}

func (r *hostSRIOVVFResource) Configure(
	_ context.Context,
	req resource.ConfigureRequest,
	resp *resource.ConfigureResponse,
) {
	r.data = providerDataFrom(req, resp)
}

func (r *hostSRIOVVFResource) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	pfIfname := interfaceNameAttribute()
	pfIfname.Description = "Physical function Linux interface name."

	resp.Schema = schema.Schema{
		Description: "Manages one SR-IOV virtual function assignment on a physical function " +
			"under Proxmox guest ownership locks.",
		Attributes: map[string]schema.Attribute{
			nodeAttributeName:  guestAttributes()[nodeAttributeName],
			networkIfnameField: pfIfname,
			sriovVFIndexField: schema.Int64Attribute{
				Required:      true,
				Description:   "Zero-based hardware virtual function index on the physical function.",
				Validators:    []validator.Int64{int64validator.AtLeast(0)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			networkMACField: schema.StringAttribute{
				Required:    true,
				Description: "Lowercase nonzero unicast MAC address.",
			},
			vfDriverField: schema.StringAttribute{
				Required:    true,
				Description: "PCI driver name such as iavf or vfio-pci.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(driverName, "must be a PCI driver name"),
				},
			},
			sriovVFIfnameField: schema.StringAttribute{
				Optional:    true,
				Description: "Optional stable host Linux interface name for native network drivers. Must be omitted for vfio-pci.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(
						linuxInterfaceName,
						"must be a Linux interface name",
					),
				},
			},
			sriovPCIField: schema.StringAttribute{
				Computed:      true,
				Description:   "PCI domain, bus, slot, and function address of the virtual function.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			sriovVFActualIfnameField: schema.StringAttribute{
				Computed:      true,
				Description:   "Observed Linux interface name on the host or inside a running container.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			sriovInContainerField: schema.BoolAttribute{
				Computed:      true,
				Description:   "True when Proxmox observes this virtual function inside a running container network namespace.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			sriovReconciledField: schema.BoolAttribute{
				Computed:    true,
				Description: "True when the saved assignment agrees with runtime virtual function state.",
			},
		},
	}
}

func (r *hostSRIOVVFResource) ValidateConfig(
	ctx context.Context,
	req resource.ValidateConfigRequest,
	resp *resource.ValidateConfigResponse,
) {
	var config hostSRIOVVFModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !config.MAC.IsNull() && !config.MAC.IsUnknown() &&
		!validAssignedMAC(config.MAC.ValueString()) {
		resp.Diagnostics.AddAttributeError(
			path.Root(networkMACField),
			"Invalid VF MAC",
			"VF requires a lowercase nonzero unicast MAC.",
		)
	}

	if config.VFIfname.IsNull() || config.VFIfname.IsUnknown() {
		return
	}

	vfIfname := config.VFIfname.ValueString()
	if vfIfname == loopbackInterfaceName {
		resp.Diagnostics.AddAttributeError(
			path.Root(sriovVFIfnameField),
			"Invalid VF interface name",
			"VF interface name cannot be lo.",
		)
	}

	if !config.Ifname.IsNull() && !config.Ifname.IsUnknown() &&
		vfIfname == config.Ifname.ValueString() {
		resp.Diagnostics.AddAttributeError(
			path.Root(sriovVFIfnameField),
			"Invalid VF interface name",
			"VF interface name cannot match the physical function interface name.",
		)
	}

	if !config.Driver.IsNull() && !config.Driver.IsUnknown() &&
		config.Driver.ValueString() == vfioPCIDriver {
		resp.Diagnostics.AddAttributeError(
			path.Root(sriovVFIfnameField),
			"Invalid VF interface name",
			"Driver vfio-pci does not provide a Linux network interface.",
		)
	}
}

func (r *hostSRIOVVFResource) ModifyPlan(
	ctx context.Context,
	req resource.ModifyPlanRequest,
	resp *resource.ModifyPlanResponse,
) {
	if req.Plan.Raw.IsNull() {
		return
	}

	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(sriovReconciledField), true)...)
	if req.State.Raw.IsNull() {
		return
	}

	var prior hostSRIOVVFModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)

	var planned hostSRIOVVFModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &planned)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !prior.Reconciled.ValueBool() || prior.PCI.IsNull() {
		resp.Diagnostics.Append(
			resp.Plan.SetAttribute(ctx, path.Root(sriovPCIField), types.StringUnknown())...,
		)
	}

	if !prior.Reconciled.ValueBool() || prior.PCI.IsNull() ||
		!planned.Driver.Equal(prior.Driver) || !planned.VFIfname.Equal(prior.VFIfname) {
		resp.Diagnostics.Append(
			resp.Plan.SetAttribute(
				ctx,
				path.Root(sriovVFActualIfnameField),
				types.StringUnknown(),
			)...,
		)
		resp.Diagnostics.Append(
			resp.Plan.SetAttribute(ctx, path.Root(sriovInContainerField), types.BoolUnknown())...,
		)
	}
}

func parseSRIOVVFImportID(id string) (string, string, int64, bool) {
	parts := strings.Split(id, "/")
	if len(parts) != sriovVFImportParts {
		return "", "", 0, false
	}

	node, ifname, vfText := parts[0], parts[1], parts[2]
	if node == "" || !linuxInterfaceName.MatchString(ifname) {
		return "", "", 0, false
	}

	index, err := strconv.ParseInt(vfText, decimalBase, int64BitSize)
	if err != nil || index < 0 || strconv.FormatInt(index, decimalBase) != vfText {
		return "", "", 0, false
	}

	return node, ifname, index, true
}

func (r *hostSRIOVVFResource) ImportState(
	ctx context.Context,
	req resource.ImportStateRequest,
	resp *resource.ImportStateResponse,
) {
	node, ifname, index, ok := parseSRIOVVFImportID(req.ID)
	if !ok {
		resp.Diagnostics.AddError("Import SR-IOV VF", importIDError(req.ID, sriovVFImportFormat))

		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nodeAttributeName), node)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(networkIfnameField), ifname)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(sriovVFIndexField), index)...)
}

func findDesiredVF(vfs []transport.VFDeclaration, index int64) (transport.VFDeclaration, bool) {
	for _, entry := range vfs {
		if entry.Index == index {
			return entry, true
		}
	}

	return transport.VFDeclaration{}, false
}

func findRuntimeVF(vfs []transport.VFState, index int64) (transport.VFState, bool) {
	for _, entry := range vfs {
		if entry.Index == index {
			return entry, true
		}
	}

	return transport.VFState{}, false
}

func (m *hostSRIOVVFModel) observe(
	desired transport.VFDeclaration,
	current transport.SRIOVState,
) {
	actual, found := findRuntimeVF(current.VFs, desired.Index)
	m.MAC = types.StringValue(desired.MAC)
	m.Driver = types.StringValue(desired.Driver)
	m.VFIfname = optionalNetworkString(desired.Ifname)

	if found {
		m.PCI = types.StringValue(actual.PCI)
		m.ActualIfname = optionalNetworkString(actual.Ifname)
		m.InContainer = types.BoolValue(actual.InContainer)
	} else {
		m.PCI = types.StringNull()
		m.ActualIfname = types.StringNull()
		m.InContainer = types.BoolNull()
	}

	m.Reconciled = types.BoolValue(vfMatchesRuntime(desired, actual, found))
}

func (m *hostSRIOVVFModel) assignment(diags *diag.Diagnostics) (transport.VFDeclaration, bool) {
	index := m.VF.ValueInt64()
	mac := m.MAC.ValueString()
	driver := m.Driver.ValueString()
	vfIfname := m.VFIfname.ValueString()

	if !validAssignedMAC(mac) {
		diags.AddError(
			"Invalid VF MAC",
			fmt.Sprintf("VF %d requires a lowercase nonzero unicast MAC.", index),
		)

		return transport.VFDeclaration{}, false
	}

	if vfIfname != "" &&
		(vfIfname == m.Ifname.ValueString() || vfIfname == loopbackInterfaceName || driver == vfioPCIDriver) {
		diags.AddError(
			"Invalid VF interface name",
			fmt.Sprintf("VF %d requires a unique native-driver interface name.", index),
		)

		return transport.VFDeclaration{}, false
	}

	return transport.VFDeclaration{
		Index:  index,
		MAC:    mac,
		Driver: driver,
		Ifname: vfIfname,
	}, true
}

func mergeVFDeclaration(
	saved *transport.SRIOVDeclaration,
	assignment transport.VFDeclaration,
	creating bool,
	node string,
	ifname string,
	diags *diag.Diagnostics,
) (transport.SRIOVDeclaration, bool) {
	merged := make([]transport.VFDeclaration, 0, len(saved.VFs)+1)

	for _, existing := range saved.VFs {
		if existing.Index == assignment.Index {
			if creating {
				diags.AddError(
					"Import existing SR-IOV VF declaration",
					fmt.Sprintf(
						"Import %s/%s/%d before changing the saved VF assignment.",
						node,
						ifname,
						assignment.Index,
					),
				)

				return transport.SRIOVDeclaration{}, false
			}

			continue
		}

		if existing.MAC == assignment.MAC {
			diags.AddError(
				"Duplicate VF MAC",
				fmt.Sprintf(
					"MAC %s is already assigned to VF %d on %s:%s.",
					assignment.MAC,
					existing.Index,
					node,
					ifname,
				),
			)

			return transport.SRIOVDeclaration{}, false
		}

		if assignment.Ifname != "" && existing.Ifname == assignment.Ifname {
			diags.AddError(
				"Duplicate VF interface name",
				fmt.Sprintf(
					"Interface name %s is already assigned to VF %d on %s:%s.",
					assignment.Ifname,
					existing.Index,
					node,
					ifname,
				),
			)

			return transport.SRIOVDeclaration{}, false
		}

		merged = append(merged, existing)
	}

	merged = append(merged, assignment)
	sortVFDeclarations(merged)

	return transport.SRIOVDeclaration{
		NumVFs: saved.NumVFs,
		VFs:    merged,
	}, true
}

func (r *hostSRIOVVFResource) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	var state hostSRIOVVFModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	current, err := r.data.client.ReadSRIOV(
		ctx,
		state.Node.ValueString(),
		state.Ifname.ValueString(),
	)
	if err != nil {
		resp.Diagnostics.AddError("Read SR-IOV adapter", err.Error())

		return
	}

	if current.Desired == nil {
		resp.State.RemoveResource(ctx)

		return
	}

	desired, found := findDesiredVF(current.Desired.VFs, state.VF.ValueInt64())
	if !found {
		resp.State.RemoveResource(ctx)

		return
	}

	state.observe(desired, current)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *hostSRIOVVFResource) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	r.apply(ctx, req.Plan, &resp.State, &resp.Diagnostics, true)
}

func (r *hostSRIOVVFResource) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	r.apply(ctx, req.Plan, &resp.State, &resp.Diagnostics, false)
}

func (r *hostSRIOVVFResource) Delete(
	ctx context.Context,
	req resource.DeleteRequest,
	resp *resource.DeleteResponse,
) {
	var state hostSRIOVVFModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	node := state.Node.ValueString()
	ifname := state.Ifname.ValueString()
	index := state.VF.ValueInt64()

	defer r.data.hostTargetLocks.lock(node, sriovLockTarget(ifname))()

	current, err := r.data.client.ReadSRIOV(ctx, node, ifname)
	if err != nil {
		resp.Diagnostics.AddError("Read SR-IOV adapter", err.Error())

		return
	}

	if current.Desired == nil {
		return
	}

	remaining := make([]transport.VFDeclaration, 0, len(current.Desired.VFs))
	found := false

	for _, existing := range current.Desired.VFs {
		if existing.Index == index {
			found = true

			continue
		}

		remaining = append(remaining, existing)
	}

	if !found {
		return
	}

	sortVFDeclarations(remaining)

	updated, err := r.data.client.SetSRIOV(
		ctx,
		node,
		ifname,
		transport.SRIOVDeclaration{
			NumVFs: current.Desired.NumVFs,
			VFs:    remaining,
		},
	)
	if err != nil {
		resp.Diagnostics.AddError("Remove SR-IOV VF", err.Error())

		return
	}

	if updated.Desired != nil {
		if _, stillPresent := findDesiredVF(updated.Desired.VFs, index); stillPresent {
			resp.Diagnostics.AddError(
				"Verify SR-IOV VF removal",
				fmt.Sprintf("VF %d is still declared on %s:%s after PUT.", index, node, ifname),
			)
		}
	}
}

func (m *hostSRIOVVFModel) verifyAppliedVF(
	updated transport.SRIOVState,
	node string,
	ifname string,
	index int64,
	diags *diag.Diagnostics,
) bool {
	if updated.Desired == nil {
		diags.AddError(
			"Read SR-IOV declaration",
			"Proxmox did not return a saved declaration after PUT.",
		)

		return false
	}

	savedVF, found := findDesiredVF(updated.Desired.VFs, index)
	if !found {
		diags.AddError(
			"Verify SR-IOV VF",
			fmt.Sprintf("Proxmox did not save VF %d on %s:%s after PUT.", index, node, ifname),
		)

		return false
	}

	m.observe(savedVF, updated)
	if !m.Reconciled.ValueBool() {
		diags.AddError(
			"Verify SR-IOV VF",
			fmt.Sprintf(
				"The runtime state of VF %d on %s:%s differs from the saved declaration after PUT.",
				index,
				node,
				ifname,
			),
		)

		return false
	}

	return true
}

func (r *hostSRIOVVFResource) apply(
	ctx context.Context,
	plan tfsdk.Plan,
	state *tfsdk.State,
	diags *diag.Diagnostics,
	creating bool,
) {
	var model hostSRIOVVFModel
	diags.Append(plan.Get(ctx, &model)...)
	if diags.HasError() {
		return
	}

	assignment, valid := model.assignment(diags)
	if !valid {
		return
	}

	node := model.Node.ValueString()
	ifname := model.Ifname.ValueString()

	defer r.data.hostTargetLocks.lock(node, sriovLockTarget(ifname))()

	current, err := r.data.client.ReadSRIOV(ctx, node, ifname)
	if err != nil {
		diags.AddError("Read SR-IOV adapter", err.Error())

		return
	}

	if current.Desired == nil {
		diags.AddError(
			"Missing SR-IOV adapter declaration",
			fmt.Sprintf(
				"Configure pveguest_host_sriov for %s:%s before managing VF %d.",
				node,
				ifname,
				assignment.Index,
			),
		)

		return
	}

	if assignment.Index >= current.Desired.NumVFs {
		diags.AddError(
			"Invalid VF index",
			fmt.Sprintf(
				"VF index %d must be below configured numvfs (%d) on %s:%s.",
				assignment.Index,
				current.Desired.NumVFs,
				node,
				ifname,
			),
		)

		return
	}

	desired, merged := mergeVFDeclaration(
		current.Desired,
		assignment,
		creating,
		node,
		ifname,
		diags,
	)
	if !merged {
		return
	}

	updated, err := r.data.client.SetSRIOV(ctx, node, ifname, desired)
	if err != nil {
		diags.AddError("Apply SR-IOV VF configuration", err.Error())

		return
	}

	if !model.verifyAppliedVF(updated, node, ifname, assignment.Index, diags) {
		return
	}

	diags.Append(state.Set(ctx, &model)...)
}
