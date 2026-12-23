package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
)

// NetworkFlag encodes a host network option as a Proxmox numeric flag.
type NetworkFlag bool

var errNetworkFlag = errors.New("invalid network flag: expected a boolean, 0 or 1")

// UnmarshalJSON reads a network flag as a boolean, a number or a quoted digit.
//
// Proxmox reports 1 for the DHCP wait setting on this node.
// The node waits for a lease before it finishes starting the interface.
//
// Example:
//
//	1
func (value *NetworkFlag) UnmarshalJSON(data []byte) error {
	text := string(data)
	if text == `"0"` || text == `"1"` {
		text = text[1:2]
	}

	parsed, err := strconv.ParseBool(text)
	if err != nil {
		return errNetworkFlag
	}

	*value = NetworkFlag(parsed)

	return nil
}

// MarshalJSON writes a flag as 0 or 1 for the Proxmox API.
//
// This policy lets startup continue while the DHCP client requests an
// address. Proxmox still controls which DNS servers the node uses.
//
// Example:
//
//	{"wait":0,"use_dns":0}
func (value NetworkFlag) MarshalJSON() ([]byte, error) {
	if value {
		return []byte("1"), nil
	}

	return []byte("0"), nil
}

// HostEthernet sets optional static addresses on a port.
type HostEthernet struct {
	CIDR      string      `json:"cidr,omitempty"`
	CIDR6     string      `json:"cidr6,omitempty"`
	Gateway   string      `json:"gateway,omitempty"`
	Gateway6  string      `json:"gateway6,omitempty"`
	Autostart NetworkFlag `json:"autostart"`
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
	HostBridge | HostDHCP | HostMasquerade | HostEthernet
	endpoint(name string) (string, string)
	fields() []string
}

func (HostEthernet) fields() []string {
	return []string{"autostart"}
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

func (HostEthernet) endpoint(name string) (string, string) {
	return "host-network/ethernet", name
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
// Bridge and Ethernet port lookups require an interface name.
//
// This Ethernet port reports both static addresses and its IPv4 gateway.
// The node starts this port at boot.
//
// Example:
//
//	&HostEthernet{
//		CIDR: "192.0.2.4/24",
//		CIDR6: "2001:db8::4/64",
//		Gateway: "192.0.2.1",
//		Autostart: true,
//	}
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
// The node applies Ethernet port changes immediately.
//
// The node activates bridge changes when it reloads networking.
// This bridge requests an IPv4 lease and uses router advertisements
// to configure its IPv6 address.
//
// Example:
//
//	HostBridge{Port: "nic1", Autostart: true, DHCP4: true, SLAAC: true}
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
