package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/agoodkind/terraform-provider-pveguest/internal/netconfig"
	"github.com/agoodkind/terraform-provider-pveguest/transport"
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
)

type guestNetworkModel struct {
	Node           types.String `tfsdk:"node"`
	VMID           types.Int64  `tfsdk:"vmid"`
	Kind           types.String `tfsdk:"kind"`
	Name           types.String `tfsdk:"name"`
	MAC            types.String `tfsdk:"mac"`
	Bond           types.Object `tfsdk:"bond"`
	Backend        types.String `tfsdk:"backend"`
	Phase          types.String `tfsdk:"phase"`
	DHCP4          types.Bool   `tfsdk:"dhcp4"`
	SLAAC          types.Bool   `tfsdk:"slaac"`
	Gateway4       types.String `tfsdk:"gateway4"`
	Gateway6       types.String `tfsdk:"gateway6"`
	MTU            types.Int64  `tfsdk:"mtu"`
	Addresses      types.Set    `tfsdk:"addresses"`
	ProxyNeighbors types.Set    `tfsdk:"ipv6_proxy_neighbors"`
	DNS            types.List   `tfsdk:"dns_servers"`
	Search         types.List   `tfsdk:"dns_search"`
	Reconciled     types.Bool   `tfsdk:"reconciled"`
}
type guestNetworkResource struct{ data *providerData }

func (r *guestNetworkResource) Metadata(
	_ context.Context,
	req resource.MetadataRequest,
	resp *resource.MetadataResponse,
) {
	resp.TypeName = req.ProviderTypeName + "_network_interface"
}

func (r *guestNetworkResource) Configure(
	_ context.Context,
	req resource.ConfigureRequest,
	resp *resource.ConfigureResponse,
) {
	r.data = providerDataFrom(req, resp)
}

func (r *guestNetworkResource) Schema(
	_ context.Context,
	_ resource.SchemaRequest,
	resp *resource.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		Description: "Configures a guest network manager for an interface selected by MAC.",
		Attributes: withGuestAttributes(map[string]schema.Attribute{
			networkNameField: interfaceNameAttribute(),
			networkMACField:  schema.StringAttribute{Required: true},
			"bond":           bondAttribute(),
			"backend": schema.StringAttribute{
				Required: true,
				Validators: []validator.String{
					stringvalidator.OneOf("netplan", "networkd", "ifupdown"),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"phase": schema.StringAttribute{
				Description: "Stage or activate this link. Active networkd links restart " +
					"systemd-networkd automatically and reboot the guest when a rename or " +
					"bond change requires boot.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.OneOf("staged", string(unitActive)),
				},
			},
			"dhcp4": schema.BoolAttribute{
				Required: true,
			},
			"slaac": schema.BoolAttribute{Required: true},
			"gateway4": schema.StringAttribute{
				Optional:    true,
				Description: "Static IPv4 default gateway.",
			},
			"gateway6": schema.StringAttribute{
				Optional:    true,
				Description: "Static IPv6 default gateway.",
			},
			"mtu": schema.Int64Attribute{
				Optional: true,
				Validators: []validator.Int64{
					int64validator.Between(minimumNetworkMTU, maximumGuestMTU),
				},
			},
			"addresses": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
			},
			"ipv6_proxy_neighbors": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Exact IPv6 addresses for which the ifupdown interface answers neighbor discovery.",
			},
			"dns_servers": schema.ListAttribute{
				Optional:    true,
				ElementType: types.StringType,
			},
			"dns_search": schema.ListAttribute{
				Optional:    true,
				ElementType: types.StringType,
			},
			"reconciled": schema.BoolAttribute{
				Computed:    true,
				Description: "Reports whether the persistent settings and requested live state match.",
			},
		}),
	}
}

func (r *guestNetworkResource) ValidateConfig(
	ctx context.Context,
	req resource.ValidateConfigRequest,
	resp *resource.ValidateConfigResponse,
) {
	var config guestNetworkModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if !resp.Diagnostics.HasError() {
		config.gateway4(&resp.Diagnostics)
		config.gateway6(&resp.Diagnostics)
		config.proxyNeighbors(&resp.Diagnostics)
		config.bondSettings(ctx, &resp.Diagnostics)
	}
}

func (r *guestNetworkResource) ModifyPlan(
	ctx context.Context,
	req resource.ModifyPlanRequest,
	resp *resource.ModifyPlanResponse,
) {
	if !req.Plan.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("reconciled"), true)...)
	}
}

func (r *guestNetworkResource) Create(
	ctx context.Context,
	req resource.CreateRequest,
	resp *resource.CreateResponse,
) {
	r.apply(ctx, req.Plan, nil, resp.Private, &resp.State, &resp.Diagnostics)
}

func (r *guestNetworkResource) Update(
	ctx context.Context,
	req resource.UpdateRequest,
	resp *resource.UpdateResponse,
) {
	owned := readGuestProxyOwnership(ctx, req.Private, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		r.apply(ctx, req.Plan, owned, resp.Private, &resp.State, &resp.Diagnostics)
	}
}

func (r *guestNetworkResource) Read(
	ctx context.Context,
	req resource.ReadRequest,
	resp *resource.ReadResponse,
) {
	var model guestNetworkModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	owned := readGuestProxyOwnership(ctx, req.Private, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		r.execute(ctx, &model, owned, &resp.Diagnostics, "read")
	}

	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &model)...)
	}
}

func (r *guestNetworkResource) Delete(
	ctx context.Context,
	req resource.DeleteRequest,
	resp *resource.DeleteResponse,
) {
	var model guestNetworkModel
	resp.Diagnostics.Append(req.State.Get(ctx, &model)...)
	owned := readGuestProxyOwnership(ctx, req.Private, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		r.execute(ctx, &model, owned, &resp.Diagnostics, deleteNetworkAction)
	}
}

var searchDomain = regexp.MustCompile(
	`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)*[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.?$`,
)

func (m guestNetworkModel) settings(
	ctx context.Context,
	diags *diag.Diagnostics,
) netconfig.Settings {
	settings := netconfig.Settings{
		Name:               m.Name.ValueString(),
		MAC:                m.MAC.ValueString(),
		Bond:               m.bondSettings(ctx, diags),
		DHCP4:              m.DHCP4.ValueBool(),
		SLAAC:              m.SLAAC.ValueBool(),
		Gateway4:           m.gateway4(diags),
		Gateway6:           m.gateway6(diags),
		MTU:                m.MTU.ValueInt64(),
		DNS:                []string{},
		Search:             []string{},
		Addresses:          []string{},
		IPv6ProxyNeighbors: m.proxyNeighbors(diags),
	}
	if !m.Bond.IsNull() && settings.Bond == nil && !diags.HasError() {
		diags.AddAttributeError(
			path.Root("bond"),
			"Unknown guest bond",
			"Resolve all bond options and member identities before configuring the guest.",
		)
	}

	if !m.Addresses.IsNull() {
		var d diag.Diagnostics
		settings.Addresses, d = stringValues(ctx, m.Addresses)
		diags.Append(d...)
	}

	if !m.DNS.IsNull() {
		diags.Append(m.DNS.ElementsAs(ctx, &settings.DNS, false)...)
	}

	if !m.Search.IsNull() {
		diags.Append(m.Search.ElementsAs(ctx, &settings.Search, false)...)
	}

	if !validAssignedMAC(settings.MAC) {
		diags.AddError("Invalid guest MAC", "Use a lowercase nonzero unicast Ethernet MAC.")
	}

	for index, value := range settings.Addresses {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			diags.AddError("Invalid guest CIDR", err.Error())

			continue
		}

		settings.Addresses[index] = prefix.String()
	}

	for _, value := range settings.DNS {
		addr, err := netip.ParseAddr(value)
		if err != nil || addr.Zone() != "" {
			diags.AddError(
				"Invalid guest DNS server",
				fmt.Sprintf("Expected an IPv4 or IPv6 address without a zone, got %q.", value),
			)
		}
	}

	for _, value := range settings.Search {
		if len(value) > 253 || !searchDomain.MatchString(value) {
			diags.AddError("Invalid DNS search domain", fmt.Sprintf("Invalid domain %q.", value))
		}
	}

	return settings
}

const guestProxyOwnershipKey = "guest_ipv6_proxy_neighbors"

type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

func readGuestProxyOwnership(
	ctx context.Context,
	private privateGetter,
	diags *diag.Diagnostics,
) []string {
	data, diagnostics := private.GetKey(ctx, guestProxyOwnershipKey)
	diags.Append(diagnostics...)
	if len(data) == 0 || diags.HasError() {
		return nil
	}

	var owned []string
	if err := json.Unmarshal(data, &owned); err != nil {
		diags.AddError("Read guest IPv6 proxy neighbor ownership", err.Error())
	}

	return owned
}

func (m guestNetworkModel) gateway4(diags *diag.Diagnostics) string {
	attributePath := path.Root("gateway4")
	if m.Gateway4.IsNull() || m.Gateway4.IsUnknown() {
		return ""
	}

	if !m.DHCP4.IsUnknown() && m.DHCP4.ValueBool() {
		diags.AddAttributeError(
			attributePath,
			"Conflicting IPv4 gateway",
			"Disable dhcp4 before setting gateway4.",
		)

		return ""
	}

	address, err := netip.ParseAddr(m.Gateway4.ValueString())
	if err != nil || !address.Is4() || address.Zone() != "" ||
		address.IsUnspecified() || address.IsMulticast() || address.IsLoopback() {
		diags.AddAttributeError(
			attributePath,
			"Invalid IPv4 gateway",
			fmt.Sprintf(
				"Use a unicast IPv4 address without a prefix. Got %q.",
				m.Gateway4.ValueString(),
			),
		)

		return ""
	}

	return address.String()
}

func (m guestNetworkModel) gateway6(diags *diag.Diagnostics) string {
	attributePath := path.Root("gateway6")
	if m.Gateway6.IsNull() || m.Gateway6.IsUnknown() {
		return ""
	}

	if !m.SLAAC.IsUnknown() && m.SLAAC.ValueBool() {
		diags.AddAttributeError(
			attributePath,
			"Conflicting IPv6 gateway",
			"Disable slaac before setting gateway6.",
		)

		return ""
	}

	address, err := netip.ParseAddr(m.Gateway6.ValueString())
	if err != nil || !address.Is6() || address.Is4In6() || address.Zone() != "" ||
		address.IsUnspecified() || address.IsMulticast() || address.IsLoopback() {
		diags.AddAttributeError(
			attributePath,
			"Invalid IPv6 gateway",
			fmt.Sprintf(
				"Use a unicast IPv6 address without a prefix or zone. Got %q.",
				m.Gateway6.ValueString(),
			),
		)

		return ""
	}

	return address.String()
}

func (m guestNetworkModel) proxyNeighbors(diags *diag.Diagnostics) []string {
	attributePath := path.Root("ipv6_proxy_neighbors")
	if len(m.ProxyNeighbors.Elements()) == 0 {
		return nil
	}

	if !m.Backend.IsUnknown() && m.Backend.ValueString() != string(netconfig.Ifupdown) {
		diags.AddAttributeError(
			attributePath,
			"Unsupported guest network backend",
			"Use the ifupdown backend for IPv6 proxy neighbors.",
		)

		return nil
	}

	addresses := map[string]struct{}{}

	for _, element := range m.ProxyNeighbors.Elements() {
		value, _ := element.(types.String)
		if value.IsUnknown() {
			continue
		}

		address, err := netip.ParseAddr(value.ValueString())
		if err != nil || !address.Is6() || address.Is4In6() || address.Zone() != "" ||
			address.IsUnspecified() || address.IsMulticast() || address.IsLoopback() {
			diags.AddAttributeError(
				attributePath,
				"Invalid IPv6 proxy neighbor",
				fmt.Sprintf(
					"Use an exact IPv6 unicast address without a prefix or zone. Got %q.",
					value.ValueString(),
				),
			)

			continue
		}

		addresses[address.String()] = struct{}{}
	}

	return slices.Sorted(maps.Keys(addresses))
}

var errGuestNetwork = errors.New("guest interface operation failed")

const (
	guestRebootReadyTimeout      = 3 * time.Minute
	guestRebootPollInitialDelay  = 500 * time.Millisecond
	guestRebootPollMaximumDelay  = 5 * time.Second
	guestRebootPollBackoffFactor = 2
)

type guestNetworkStatus struct {
	Ready       bool   `json:"ready"`
	NeedsReboot bool   `json:"needs_reboot"`
	Reason      string `json:"reason"`
}

var (
	rebootGuestForNetwork = func(
		ctx context.Context,
		client *transport.Client,
		guest transport.Guest,
	) error {
		return client.RebootGuest(ctx, guest, transport.RebootTimeoutSeconds)
	}
	waitGuestRebootPoll = func(ctx context.Context, delay time.Duration) error {
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
)

type guestNetworkSession struct {
	client   *transport.Client
	guest    transport.Guest
	backend  string
	settings netconfig.Settings
}

func (r *guestNetworkResource) execute(
	ctx context.Context,
	model *guestNetworkModel,
	owned []string,
	diags *diag.Diagnostics,
	action string,
) []string {
	session := guestNetworkSession{
		r.data.client,
		guestOf(model.Node, model.VMID, model.Kind),
		model.Backend.ValueString(),
		model.settings(ctx, diags),
	}
	if diags.HasError() {
		return nil
	}

	wanted := session.settings.IPv6ProxyNeighbors
	session.settings.ObsoleteProxyNeighbors = difference(owned, wanted)
	if action == deleteNetworkAction {
		session.settings.ObsoleteProxyNeighbors = append(
			session.settings.ObsoleteProxyNeighbors,
			wanted...,
		)
	}

	ready, err := session.reconcile(ctx, action, model.Phase.ValueString() == string(unitActive))
	if err != nil {
		diags.AddError("Configure guest network interface", err.Error())

		return nil
	}

	model.Reconciled = types.BoolValue(ready)

	return wanted
}

func (s guestNetworkSession) helper(
	ctx context.Context,
	script string,
	argv []string,
	input []byte,
	readOnly bool,
) ([]byte, error) {
	command := guestCommand(append([]string{"perl", "-e", script, "--"}, argv...)...)
	command.Stdin = input
	command.TimeoutSeconds = 120
	run := runGuest
	if readOnly {
		run = runReadOnlyGuest
	}

	result, err := run(ctx, s.client, s.guest, command)
	if err != nil {
		return nil, err
	}

	if result.ExitCode != 0 {
		slog.ErrorContext(
			ctx,
			"guest network operation failed",
			"guest",
			s.guest,
			"backend",
			s.backend,
			"err",
			errGuestNetwork,
		)

		return nil, fmt.Errorf(
			"%w: %s: %s %s: %s",
			errGuestNetwork,
			s.guest,
			s.backend,
			strings.Join(argv, " "),
			strings.TrimSpace(string(result.Stderr)),
		)
	}

	return result.Stdout, nil
}

func (s guestNetworkSession) edits(
	ctx context.Context,
	removing bool,
) (map[string]netconfig.Edit, error) {
	read := func(args []string, body []byte) ([]byte, error) {
		return s.helper(ctx, netconfig.FileScript, args, body, true)
	}

	edits, err := s.settings.GuestEdits(ctx, netconfig.Backend(s.backend), removing, read)
	if err != nil {
		slog.ErrorContext(ctx, "plan guest interface edits", "guest", s.guest, "err", err)

		return nil, fmt.Errorf("plan interface %s on %s: %w", s.settings.Name, s.guest, err)
	}

	return edits, nil
}

func (s guestNetworkSession) reconcile(
	ctx context.Context,
	action string,
	active bool,
) (bool, error) {
	payload, err := json.Marshal(s.settings)
	if err != nil {
		slog.ErrorContext(ctx, "encode guest settings", "err", err)

		return false, fmt.Errorf("encode guest settings: %w", err)
	}

	if action != deleteNetworkAction {
		if _, err := s.helper(
			ctx,
			netconfig.RuntimeScript,
			[]string{"prerequisites", s.backend},
			payload,
			true,
		); err != nil {
			return false, err
		}
	}

	edits, err := s.edits(ctx, action == deleteNetworkAction)
	if err != nil {
		return false, err
	}

	if len(edits) > 0 && action == "read" {
		return false, nil
	}

	if action == deleteNetworkAction && len(s.settings.ObsoleteProxyNeighbors) > 0 {
		if _, err := s.helper(
			ctx,
			netconfig.RuntimeScript,
			[]string{"remove-proxy-neighbors", s.backend},
			payload,
			false,
		); err != nil {
			return false, err
		}
	}

	if len(edits) > 0 {
		if err := s.writeChanges(ctx, edits, action == deleteNetworkAction); err != nil {
			return false, err
		}
	}

	if action == deleteNetworkAction || !active {
		return true, nil
	}

	return s.reconcileRuntime(ctx, action, payload, len(edits) == 0)
}

func (s guestNetworkSession) reconcileRuntime(
	ctx context.Context,
	action string,
	payload []byte,
	filesUnchanged bool,
) (bool, error) {
	if action == applyNetworkAction && filesUnchanged &&
		len(s.settings.ObsoleteProxyNeighbors) == 0 {
		ready, err := s.isLiveStateReady(ctx, payload)
		if err != nil || ready {
			return ready, err
		}
	}

	operation := networkStatusAction
	if action == applyNetworkAction {
		operation = "activate"
	}

	status, err := s.runRuntimeOperation(ctx, operation, payload)
	if err != nil {
		return false, err
	}

	if action == applyNetworkAction && status.NeedsReboot {
		return s.rebootAndActivate(ctx, operation, payload, status.Reason)
	}

	return status.Ready, nil
}

func (s guestNetworkSession) rebootAndActivate(
	ctx context.Context,
	operation string,
	payload []byte,
	reason string,
) (bool, error) {
	slog.InfoContext(
		ctx,
		"rebooting guest to load staged network interface configuration",
		"guest",
		s.guest.String(),
		"interface",
		s.settings.Name,
		"reason",
		reason,
	)

	if err := s.rebootAndWait(ctx, payload); err != nil {
		return false, err
	}

	status, err := s.runRuntimeOperation(ctx, operation, payload)
	if err != nil {
		return false, err
	}

	if status.NeedsReboot {
		slog.ErrorContext(
			ctx,
			"guest network interface still requires reboot after restarting",
			"guest",
			s.guest.String(),
			"interface",
			s.settings.Name,
			"reason",
			status.Reason,
			"err",
			errGuestNetwork,
		)

		return false, fmt.Errorf(
			"%w: %s still requires reboot after restarting: %s",
			errGuestNetwork,
			s.guest,
			status.Reason,
		)
	}

	return status.Ready, nil
}

func (s guestNetworkSession) isLiveStateReady(
	ctx context.Context,
	payload []byte,
) (bool, error) {
	status, err := s.runRuntimeOperation(ctx, networkStatusAction, payload)
	if err != nil {
		return false, err
	}

	return status.Ready, nil
}

func (s guestNetworkSession) runRuntimeOperation(
	ctx context.Context,
	operation string,
	payload []byte,
) (guestNetworkStatus, error) {
	raw, err := s.helper(
		ctx,
		netconfig.RuntimeScript,
		[]string{operation, s.backend},
		payload,
		operation == networkStatusAction,
	)
	if err != nil {
		return guestNetworkStatus{}, err
	}

	var status guestNetworkStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		slog.ErrorContext(ctx, "decode guest network status", "err", err)

		return guestNetworkStatus{}, fmt.Errorf("decode runtime status: %w", err)
	}

	return status, nil
}

func (s guestNetworkSession) rebootAndWait(ctx context.Context, payload []byte) error {
	if err := rebootGuestForNetwork(ctx, s.client, s.guest); err != nil {
		slog.ErrorContext(
			ctx,
			"reboot guest for staged network configuration failed",
			"guest",
			s.guest.String(),
			"err",
			err,
		)

		return fmt.Errorf("reboot %s for staged network configuration: %w", s.guest, err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, guestRebootReadyTimeout)
	defer cancel()

	delay := guestRebootPollInitialDelay

	for {
		_, err := s.helper(
			waitCtx,
			netconfig.RuntimeScript,
			[]string{"prerequisites", s.backend},
			payload,
			true,
		)
		if err == nil {
			return nil
		}

		if _, ok := errors.AsType[*transport.UnreachableError](err); !ok {
			return err
		}

		if err := waitGuestRebootPoll(waitCtx, delay); err != nil {
			return fmt.Errorf("wait for %s after network reboot: %w", s.guest, err)
		}

		delay = min(delay*guestRebootPollBackoffFactor, guestRebootPollMaximumDelay)
	}
}

// privateSetter is the private state of a Create or Update response.
type privateSetter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

func (r *guestNetworkResource) apply(
	ctx context.Context,
	plan tfsdk.Plan,
	owned []string,
	private privateSetter,
	state *tfsdk.State,
	diags *diag.Diagnostics,
) {
	var model guestNetworkModel
	diags.Append(plan.Get(ctx, &model)...)
	if diags.HasError() {
		return
	}

	wanted := r.execute(ctx, &model, owned, diags, applyNetworkAction)
	if diags.HasError() {
		return
	}

	if model.Phase.ValueString() != string(unitActive) {
		wanted = append(wanted, difference(owned, wanted)...)
	}

	if len(owned) > 0 || len(wanted) > 0 {
		var data []byte
		if len(wanted) > 0 {
			var err error
			data, err = json.Marshal(wanted)
			if err != nil {
				diags.AddError("Save guest IPv6 proxy neighbor ownership", err.Error())

				return
			}
		}

		diags.Append(private.SetKey(ctx, guestProxyOwnershipKey, data)...)
	}

	diags.Append(state.Set(ctx, &model)...)
}

func (s guestNetworkSession) writeChanges(
	ctx context.Context,
	edits map[string]netconfig.Edit,
	removing bool,
) error {
	data, err := json.Marshal(edits)
	if err != nil {
		slog.ErrorContext(ctx, "encode guest configuration edits", "err", err)

		return fmt.Errorf("encode guest configuration edits: %w", err)
	}

	if _, err := s.helper(
		ctx,
		netconfig.FileScript,
		[]string{s.backend, "write", s.settings.Name},
		data,
		false,
	); err != nil {
		return err
	}

	edits, err = s.edits(ctx, removing)
	if err != nil {
		return err
	}

	if len(edits) > 0 {
		slog.ErrorContext(
			ctx,
			"guest network operation failed",
			"guest",
			s.guest,
			"backend",
			s.backend,
			"err",
			errGuestNetwork,
		)

		return fmt.Errorf(
			"%w: %s persistent settings on %s differ after writing",
			errGuestNetwork,
			s.backend,
			s.settings.Name,
		)
	}

	return nil
}
