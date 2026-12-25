package netconfig_test

import (
	"strings"
	"testing"

	"github.com/agoodkind/terraform-provider-pveguest/internal/netconfig"
)

func TestGateway4Backends(t *testing.T) {
	settings := netconfig.Settings{
		Name:      "eth0",
		MAC:       "02:01:02:03:04:05",
		DHCP4:     false,
		SLAAC:     true,
		Gateway4:  "192.0.2.1",
		Addresses: []string{"192.0.2.10/24", "2001:db8::10/64"},
	}

	ifupdownFiles := map[string]string{
		"/etc/network/interfaces": "auto lo\niface lo inet loopback\n",
	}
	ifupdownEdits, err := settings.Plan(netconfig.Ifupdown, ifupdownFiles, false)
	if err != nil {
		t.Fatal(err)
	}

	ifupdownContent := *ifupdownEdits["/etc/network/pveguest/eth0"].After
	if !strings.Contains(
		ifupdownContent,
		"    up ip -4 route replace default via 192.0.2.1 dev eth0\n",
	) ||
		!strings.Contains(
			ifupdownContent,
			"    down ip -4 route del default via 192.0.2.1 dev eth0 || true\n",
		) {
		t.Fatalf("missing ifupdown gateway4 routes:\n%s", ifupdownContent)
	}

	networkdEdits, err := settings.Plan(netconfig.Networkd, map[string]string{}, false)
	if err != nil {
		t.Fatal(err)
	}

	networkdContent := *networkdEdits["/etc/systemd/network/05-pveguest-eth0.network"].After
	if !strings.Contains(networkdContent, "Gateway=192.0.2.1\n") {
		t.Fatalf("missing networkd Gateway directive:\n%s", networkdContent)
	}

	netplanEdits, err := settings.Plan(netconfig.Netplan, map[string]string{}, false)
	if err != nil {
		t.Fatal(err)
	}

	netplanContent := *netplanEdits["/etc/netplan/90-pveguest-eth0.yaml"].After
	if !strings.Contains(netplanContent, "to: default") ||
		!strings.Contains(netplanContent, "via: 192.0.2.1") {
		t.Fatalf("missing netplan default route:\n%s", netplanContent)
	}
}

func TestGateway4Validation(t *testing.T) {
	base := netconfig.Settings{
		Name:      "eth0",
		MAC:       "02:01:02:03:04:05",
		Addresses: []string{"192.0.2.10/24"},
	}

	withDHCP := base
	withDHCP.DHCP4 = true
	withDHCP.Gateway4 = "192.0.2.1"
	if _, err := withDHCP.Plan(netconfig.Ifupdown, map[string]string{}, false); err == nil {
		t.Fatal("expected error when both dhcp4 and gateway4 are set")
	}

	for _, bad := range []string{
		"2001:db8::1",
		"192.0.2.1/24",
		"0.0.0.0",
		"127.0.0.1",
		"224.0.0.1",
		"not-an-ip",
	} {
		invalid := base
		invalid.Gateway4 = bad
		if _, err := invalid.Plan(netconfig.Ifupdown, map[string]string{}, false); err == nil {
			t.Fatalf("expected error for invalid gateway4 %q", bad)
		}
	}
}
