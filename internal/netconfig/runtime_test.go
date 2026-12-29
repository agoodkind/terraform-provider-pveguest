package netconfig_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agoodkind/terraform-provider-pveguest/internal/netconfig"
)

func writeStubExecutable(t *testing.T, dir, name, body string) {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", name, err)
	}
}

func runRuntimeWithStubs(
	t *testing.T,
	binDir string,
	networkdDir string,
	backend netconfig.Backend,
	operation string,
	settings netconfig.Settings,
) ([]byte, error) {
	t.Helper()

	cmd := exec.CommandContext(
		t.Context(),
		"perl",
		"-e",
		netconfig.RuntimeScript,
		"--",
		operation,
		string(backend),
	)
	cmd.Env = append(
		os.Environ(),
		"PATH="+binDir+":/usr/bin:/bin",
		"PVEGUEST_NETWORKD_DIR="+networkdDir,
	)
	cmd.Stdin = bytes.NewReader(jsonBytes(t, settings))

	return cmd.CombinedOutput()
}

func TestRuntimeSignalsNeedsRebootOnInterfaceRename(t *testing.T) {
	binDir := t.TempDir()
	writeStubExecutable(t, binDir, "systemctl", "echo enabled\n")
	writeStubExecutable(t, binDir, "netplan", "exit 0\n")
	writeStubExecutable(t, binDir, "networkctl", "exit 0\n")
	writeStubExecutable(
		t,
		binDir,
		"ip",
		`echo '[{"ifname":"ens18","address":"bc:24:11:00:01:31","flags":["UP"]}]'`+"\n",
	)

	settings := netconfig.Settings{
		Name:      "eth0",
		MAC:       "bc:24:11:00:01:31",
		Addresses: []string{"10.230.0.131/24"},
		DNS:       []string{},
		Search:    []string{},
	}

	output, err := runRuntimeWithStubs(
		t,
		binDir,
		t.TempDir(),
		netconfig.Netplan,
		"activate",
		settings,
	)
	if err != nil {
		t.Fatalf("expected needs_reboot JSON exit 0, got err=%v output=%s", err, output)
	}

	var status struct {
		Ready       bool   `json:"ready"`
		NeedsReboot bool   `json:"needs_reboot"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(output, &status); err != nil {
		t.Fatalf("parse output %q: %v", output, err)
	}

	if status.Ready || !status.NeedsReboot || !strings.Contains(status.Reason, "ens18") {
		t.Fatalf("unexpected status: %+v", status)
	}
}

func TestRuntimeSignalsNeedsRebootOnMissingBond(t *testing.T) {
	binDir := t.TempDir()
	writeStubExecutable(t, binDir, "systemctl", "echo enabled\n")
	writeStubExecutable(t, binDir, "netplan", "exit 0\n")
	writeStubExecutable(t, binDir, "networkctl", "exit 0\n")
	writeStubExecutable(t, binDir, "ip", `echo '[]'`+"\n")

	settings := bondSettings()
	output, err := runRuntimeWithStubs(
		t,
		binDir,
		t.TempDir(),
		netconfig.Netplan,
		"activate",
		settings,
	)
	if err != nil {
		t.Fatalf("expected needs_reboot JSON exit 0, got err=%v output=%s", err, output)
	}

	var status struct {
		Ready       bool   `json:"ready"`
		NeedsReboot bool   `json:"needs_reboot"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(output, &status); err != nil {
		t.Fatalf("parse output %q: %v", output, err)
	}

	if status.Ready || !status.NeedsReboot || !strings.Contains(status.Reason, "staged bond") {
		t.Fatalf("unexpected status: %+v", status)
	}
}

func TestRuntimeRestartsNetworkdWhenNameMatches(t *testing.T) {
	binDir := t.TempDir()
	networkdDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "restarted")

	for _, suffix := range []string{".network", ".link"} {
		unitPath := filepath.Join(networkdDir, "05-pveguest-eth0"+suffix)
		if err := os.WriteFile(unitPath, []byte("# unit\n"), 0o644); err != nil {
			t.Fatalf("write unit %s: %v", unitPath, err)
		}
	}

	writeStubExecutable(
		t,
		binDir,
		"systemctl",
		`if [ "$1" = "is-enabled" ]; then echo enabled; exit 0; fi
if [ "$1" = "restart" ] && [ "$2" = "systemd-networkd.service" ]; then touch "`+marker+`"; exit 0; fi
exit 1
`,
	)
	writeStubExecutable(t, binDir, "netplan", "exit 0\n")
	writeStubExecutable(
		t,
		binDir,
		"networkctl",
		`if [ "$1" = "reconfigure" ]; then exit 0; fi
if [ -f "`+marker+`" ]; then
  echo '{"NetworkFile":"`+networkdDir+`/05-pveguest-eth0.network","Addresses":[]}'
else
  echo '{"NetworkFile":"/run/systemd/network/10-netplan-eth0.network","Addresses":[]}'
fi
`,
	)
	writeStubExecutable(t, binDir, "busctl", `echo 't 9999999999000000'`+"\n")
	writeStubExecutable(
		t,
		binDir,
		"ip",
		`case "$2" in
  link) echo '[{"ifname":"eth0","address":"bc:24:11:00:01:31","flags":["UP"],"mtu":1500}]' ;;
  address) echo '[{"addr_info":[{"local":"10.230.0.131","prefixlen":24,"scope":"global","family":"inet"}]}]' ;;
  *) echo '[]' ;;
esac
`,
	)

	settings := netconfig.Settings{
		Name:      "eth0",
		MAC:       "bc:24:11:00:01:31",
		Addresses: []string{"10.230.0.131/24"},
		DNS:       []string{},
		Search:    []string{},
	}

	output, err := runRuntimeWithStubs(
		t,
		binDir,
		networkdDir,
		netconfig.Netplan,
		"activate",
		settings,
	)
	if err != nil {
		t.Fatalf("activate failed: %v %s", err, output)
	}

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected activate to restart systemd-networkd.service, marker err=%v", err)
	}

	if !bytes.Contains(output, []byte(`"ready":true`)) {
		t.Fatalf("expected ready=true, got %s", output)
	}
}
