package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

func ethernetError(ctx context.Context, node, name, action string, err error) error {
	slog.ErrorContext(ctx, action, "node", node, "interface", name, "err", err)

	return fmt.Errorf("%s %s:%s: %w", action, node, name, err)
}

func (r *hostEthernetResource) scoped(node string) bool {
	return r.legacyScoped || r.data.scopedEthernet[node]
}

func (r *hostEthernetResource) ValidateConfig(
	ctx context.Context,
	req resource.ValidateConfigRequest,
	resp *resource.ValidateConfigResponse,
) {
	var model hostEthernetModel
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

var errScopedFields = errors.New(
	"the scoped Ethernet API preserves MTU and comments. Omit mtu and comments",
)

func checkScopedFields(model hostEthernetModel) error {
	if !model.MTU.IsNull() || !model.Comments.IsNull() {
		return errScopedFields
	}

	return nil
}

func (r *hostEthernetResource) requireNewPort(ctx context.Context, node, name string) error {
	if !r.scoped(node) {
		current, err := r.data.client.ReadEthernet(ctx, node, name)
		if err != nil {
			return ethernetError(ctx, node, name, "read Ethernet port", err)
		}

		if !current.Configured {
			return nil
		}
	}

	return ethernetError(ctx, node, name, "import the existing Ethernet port", errNetworkSettings)
}

func (r *hostEthernetResource) readEthernet(
	ctx context.Context,
	node string,
	name string,
) (transport.EthernetPort, error) {
	if !r.scoped(node) {
		port, err := r.data.client.ReadEthernet(ctx, node, name)
		if err != nil {
			return transport.EthernetPort{}, ethernetError(
				ctx,
				node,
				name,
				"read staged Ethernet settings",
				err,
			)
		}

		return port, nil
	}

	port, err := transport.ReadHostNetwork[transport.HostEthernet](ctx, r.data.client, node, name)
	if err != nil {
		return transport.EthernetPort{}, ethernetError(
			ctx,
			node,
			name,
			"read scoped Ethernet settings",
			err,
		)
	}

	if port == nil {
		return transport.EthernetPort{}, ethernetError(
			ctx,
			node,
			name,
			"missing Ethernet port",
			errNetworkSettings,
		)
	}

	return transport.EthernetPort{
		Configured: true,
		Method:     desiredEthernetMethod(optionalNetworkString(port.CIDR)).ValueString(),
		Method6:    desiredEthernetMethod(optionalNetworkString(port.CIDR6)).ValueString(),
		Settings: transport.EthernetSettings{
			CIDR:      port.CIDR,
			CIDR6:     port.CIDR6,
			Gateway:   port.Gateway,
			Gateway6:  port.Gateway6,
			Autostart: bool(port.Autostart),
		},
	}, nil
}

func (r *hostEthernetResource) writeEthernet(
	ctx context.Context,
	node string,
	name string,
	desired transport.EthernetSettings,
) (transport.EthernetPort, error) {
	if !r.scoped(node) {
		if err := r.data.client.StageEthernet(ctx, node, name, desired); err != nil {
			return transport.EthernetPort{}, ethernetError(
				ctx,
				node,
				name,
				"stage Ethernet settings",
				err,
			)
		}

		return r.readEthernet(ctx, node, name)
	}

	if desired.MTU != nil || desired.Comments != "" {
		return transport.EthernetPort{}, errScopedFields
	}

	port := transport.HostEthernet{
		CIDR:      desired.CIDR,
		CIDR6:     desired.CIDR6,
		Gateway:   desired.Gateway,
		Gateway6:  desired.Gateway6,
		Autostart: transport.NetworkFlag(desired.Autostart),
	}
	if err := transport.StageHostNetwork(ctx, r.data.client, node, name, port); err != nil {
		return transport.EthernetPort{}, ethernetError(
			ctx,
			node,
			name,
			"apply scoped Ethernet settings",
			err,
		)
	}

	current, err := r.readEthernet(ctx, node, name)
	if err != nil {
		return transport.EthernetPort{}, err
	}

	if current.Settings != desired {
		return transport.EthernetPort{}, ethernetError(
			ctx,
			node,
			name,
			"saved Ethernet settings differ",
			errNetworkSettings,
		)
	}

	return current, nil
}
