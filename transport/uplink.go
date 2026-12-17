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

// UnmarshalJSON reads Proxmox numeric and boolean flags.
//
// A GET can represent disabled as 0 or false.
//
// Example:
//
//	var enabled NetworkFlag
//	if err := enabled.UnmarshalJSON([]byte("1")); err != nil {
//	    return err
//	}
//	fmt.Println(enabled) // true
func (value *NetworkFlag) UnmarshalJSON(data []byte) error {
	return (*flag)(value).UnmarshalJSON(data)
}

// MarshalJSON encodes a numeric Proxmox flag.
//
// The network API accepts 0 and 1 in PUT requests.
//
// Example:
//
//	data, err := NetworkFlag(false).MarshalJSON()
//	if err != nil {
//	    return err
//	}
//	fmt.Println(string(data)) // 0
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

// ReadHostNetwork reads one node's network policy.
//
// The node returns null when it has not configured that resource.
// Only bridge lookups need an interface name.
//
// Example:
//
//	policy, err := ReadHostNetwork[HostDHCP](ctx, client, node, "")
//	if err != nil {
//	    return err
//	}
//	fmt.Println(policy)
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

// StageHostNetwork writes network settings to disk.
//
// The caller controls when the network or firewall applies the change.
//
// Example:
//
//	err := StageHostNetwork(ctx, client, node, "vmbr0", bridge)
//	if err != nil {
//	    return err
//	}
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
