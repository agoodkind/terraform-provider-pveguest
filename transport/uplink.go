package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
)

// NetworkFlag encodes a host network option as a Proxmox numeric flag.
type NetworkFlag bool

// UnmarshalJSON reads a Proxmox flag as a number or a boolean.
//
// Proxmox reports 1 for the DHCP wait setting on this node.
// The node waits for a lease before it finishes starting the interface.
//
// Example:
//
//	var policy HostDHCP
//	if err := policy.Wait.UnmarshalJSON([]byte("1")); err != nil {
//		return err
//	}
//	if policy.Wait {
//		fmt.Println("A slow DHCP server can delay network startup.")
//	}
//	// Output: A slow DHCP server can delay network startup.
func (value *NetworkFlag) UnmarshalJSON(data []byte) error {
	return (*flag)(value).UnmarshalJSON(data)
}

// MarshalJSON writes a flag as 0 or 1 for the Proxmox API.
//
// This policy lets startup continue while the DHCP client requests an
// address. Proxmox still controls which DNS servers the node uses.
//
// Example:
//
//	policy := HostDHCP{Wait: false, UseDNS: false}
//	data, err := json.Marshal(policy)
//	if err != nil {
//		return err
//	}
//	fmt.Println(string(data))
//	// Output: {"wait":0,"use_dns":0}
func (value NetworkFlag) MarshalJSON() ([]byte, error) {
	if value {
		return []byte("1"), nil
	}

	return []byte("0"), nil
}

// HostBridge configures a single-port uplink in interfaces.d.
type HostBridge struct {
	Port         string      `json:"port"`
	Autostart    NetworkFlag `json:"autostart"`
	DHCP4        NetworkFlag `json:"dhcp4"`
	SLAAC        NetworkFlag `json:"slaac"`
	STP          NetworkFlag `json:"stp"`
	ForwardDelay int64       `json:"forward_delay"`
}

// HostDHCP controls the node's DHCP client and startup policy.
type HostDHCP struct {
	Wait   NetworkFlag `json:"wait"`
	UseDNS NetworkFlag `json:"use_dns"`
}

// HostMasquerade selects the node's source networks and outgoing interface.
type HostMasquerade struct {
	Interface     string `json:"interface"`
	TableName     string `json:"table_name"`
	IPv4CIDR      string `json:"ipv4_cidr"`
	IPv6CIDR      string `json:"ipv6_cidr"`
	ConntrackZone int64  `json:"conntrack_zone"`
}

// HostNetworkSettings limits requests to supported network options.
type HostNetworkSettings interface {
	HostBridge | HostDHCP | HostMasquerade
	endpoint(name string) (string, string)
	fields() []string
}

func (HostBridge) fields() []string {
	return []string{"port", "autostart", "dhcp4", "slaac", "stp", "forward_delay"}
}

func (HostDHCP) fields() []string {
	return []string{"wait", "use_dns"}
}

func (HostMasquerade) fields() []string {
	return []string{"interface", "table_name", "ipv4_cidr", "ipv6_cidr", "conntrack_zone"}
}

func (HostBridge) endpoint(name string) (string, string) {
	return "host-network/bridges", name
}

func (HostDHCP) endpoint(string) (string, string) {
	return "host-network", "dhcp"
}

func (HostMasquerade) endpoint(string) (string, string) {
	return "host-network", "masquerade"
}

var errIncompleteNetwork = errors.New("incomplete host network configuration")

// ReadHostNetwork reads the settings a node has saved for a network resource.
//
// It returns nil without an error when the node lacks that configuration.
// Only bridge lookups require an interface name.
//
// On the host suburban, guests share the address of the external bridge.
// This lookup identifies the guest networks that use that bridge.
//
// Example:
//
//	rules, err := ReadHostNetwork[HostMasquerade](ctx, client, "suburban", "")
//	if err != nil {
//		return err
//	}
//	if rules == nil {
//		return errors.New("suburban lacks address translation rules")
//	}
//	fmt.Printf("Guests on %s and %s share the address of %s.\n",
//		rules.IPv4CIDR, rules.IPv6CIDR, rules.Interface)
//	// Output: Guests on 10.240.0.0/16 and fd00::/56 share the address of vmbr0.
func ReadHostNetwork[T HostNetworkSettings](
	ctx context.Context,
	client *Client,
	node string,
	name string,
) (*T, error) {
	var settings T
	group, key := settings.endpoint(name)
	data, err := client.hostNetworkCall(ctx, node, group, key, http.MethodGet, nil)
	if err != nil {
		return nil, err
	}

	if string(data) == "null" {
		return nil, nil
	}

	// An omitted flag or delay must never appear as false or zero during import.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		slog.ErrorContext(ctx, "decode host network fields", "node", node, "err", err)

		return nil, fmt.Errorf("read %s/%s: %w", group, key, err)
	}

	for _, key := range settings.fields() {
		raw := fields[key]
		if len(raw) == 0 || string(raw) == "null" {
			slog.Error(
				"host network response omits a field",
				"field",
				key,
				"err",
				errIncompleteNetwork,
			)

			return nil, fmt.Errorf("%w: missing %s", errIncompleteNetwork, key)
		}
	}

	if err := json.Unmarshal(data, &settings); err != nil {
		slog.ErrorContext(ctx, "decode host network settings", "node", node, "err", err)

		return nil, fmt.Errorf("read %s/%s: %w", group, key, err)
	}

	return &settings, nil
}

// StageHostNetwork saves network settings on a node.
//
// The external bridge on suburban already obtains an IPv4 address from
// the router. This change enables automatic IPv6 addressing on the same
// port. The new settings take effect when the node reloads networking.
//
// Example:
//
//	bridge, err := ReadHostNetwork[HostBridge](ctx, client, "suburban", "vmbr0")
//	if err != nil {
//		return err
//	}
//	if bridge == nil {
//		return errors.New("suburban lacks the vmbr0 bridge")
//	}
//	bridge.SLAAC = true
//	if err := StageHostNetwork(ctx, client, "suburban", "vmbr0", *bridge); err != nil {
//		return err
//	}
//	saved, err := ReadHostNetwork[HostBridge](ctx, client, "suburban", "vmbr0")
//	if err != nil {
//		return err
//	}
//	if saved == nil || !saved.SLAAC || !saved.DHCP4 {
//		return errors.New("vmbr0 needs automatic addressing for both IP versions")
//	}
//	fmt.Printf("The bridge on %s will configure both addresses automatically.\n", saved.Port)
//	// Output: The bridge on nic1 will configure both addresses automatically.
func StageHostNetwork[T HostNetworkSettings](
	ctx context.Context,
	client *Client,
	node string,
	name string,
	settings T,
) error {
	group, key := settings.endpoint(name)
	data, err := json.Marshal(settings)
	if err != nil {
		slog.ErrorContext(ctx, "encode host network settings", "node", node, "err", err)

		return fmt.Errorf("encode %s/%s: %w", group, key, err)
	}

	_, err = client.hostNetworkCall(ctx, node, group, key, http.MethodPut, data)

	return err
}
