package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agoodkind/terraform-provider-pveguest/internal/netconfig"
	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

type fakeNetworkGuestAPI struct {
	mutex                sync.Mutex
	readFiles            map[string]string
	statusResponse       string
	statusCalls          int
	writeCalls           int
	activateResponses    []string
	activateIndex        int
	unreachableRemaining int
	reboots              int
	nextPID              int64
	results              map[int64]string
}

func (api *fakeNetworkGuestAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	api.mutex.Lock()
	defer api.mutex.Unlock()

	path := request.URL.Path
	switch {
	case request.Method == http.MethodPost && path == "/api2/json/nodes/pve/qemu/131/status/reboot":
		api.reboots++
		_, _ = writer.Write([]byte(`{"data":"UPID:pve:reboot"}`))
	case request.Method == http.MethodGet && path == "/api2/json/nodes/pve/tasks/UPID:pve:reboot/status":
		_, _ = writer.Write([]byte(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
	case request.Method == http.MethodPost && path == "/api2/json/nodes/pve/qemu/131/exec":
		api.handleExec(writer, request)
	case request.Method == http.MethodGet && path == "/api2/json/nodes/pve/qemu/131/exec-status":
		api.handleExecStatus(writer, request)
	case request.Method == http.MethodPost && path == "/api2/json/nodes/pve/qemu/131/exec-ack":
		_, _ = writer.Write([]byte(`{"data":null}`))
	default:
		http.NotFound(writer, request)
	}
}

func (api *fakeNetworkGuestAPI) handleExec(writer http.ResponseWriter, request *http.Request) {
	if api.unreachableRemaining > 0 {
		api.unreachableRemaining--
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = writer.Write([]byte(`{"data":null,"message":"QEMU guest agent is not running\n"}`))

		return
	}

	var body struct {
		Command []string `json:"command"`
	}
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	var stdout string
	switch {
	case slices.Contains(body.Command, "prerequisites"):
		stdout = ""
	case slices.Contains(body.Command, "read"):
		filesMap := api.readFiles
		if filesMap == nil {
			filesMap = map[string]string{
				"/etc/systemd/network/05-pveguest-eth0.link":    "# Managed by pveguest_network_interface\n[Match]\nMACAddress=bc:24:11:00:01:31\n\n[Link]\nName=eth0\n",
				"/etc/systemd/network/05-pveguest-eth0.network": "# Managed by pveguest_network_interface\n[Match]\nMACAddress=bc:24:11:00:01:31\n\n[Network]\nDHCP=no\nIPv6AcceptRA=false\n",
			}
		}

		files, _ := json.Marshal(filesMap)
		stdout = string(files)
	case slices.Contains(body.Command, "write"):
		api.writeCalls++
		api.readFiles = map[string]string{
			"/etc/systemd/network/05-pveguest-eth0.link":    "# Managed by pveguest_network_interface\n[Match]\nMACAddress=bc:24:11:00:01:31\n\n[Link]\nName=eth0\n",
			"/etc/systemd/network/05-pveguest-eth0.network": "# Managed by pveguest_network_interface\n[Match]\nMACAddress=bc:24:11:00:01:31\n\n[Network]\nDHCP=no\nIPv6AcceptRA=false\n",
		}
		stdout = ""
	case slices.Contains(body.Command, networkStatusAction):
		api.statusCalls++
		stdout = api.statusResponse
		if stdout == "" {
			stdout = `{"ready":false,"reason":"live state not ready"}`
		}
	case slices.Contains(body.Command, "activate"):
		idx := min(api.activateIndex, len(api.activateResponses)-1)
		stdout = api.activateResponses[idx]
		api.activateIndex++
	default:
		stdout = `{}`
	}

	api.nextPID++
	if api.results == nil {
		api.results = map[int64]string{}
	}

	api.results[api.nextPID] = stdout
	_ = json.NewEncoder(writer).Encode(map[string]any{"data": map[string]int64{"pid": api.nextPID}})
}

func (api *fakeNetworkGuestAPI) handleExecStatus(
	writer http.ResponseWriter,
	request *http.Request,
) {
	rawPID := request.URL.Query().Get("pid")
	var stdout string

	for pid, data := range api.results {
		if rawPID == jsonNumber(pid) {
			stdout = data

			break
		}
	}

	encoded := base64.StdEncoding.EncodeToString([]byte(stdout))
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"data": map[string]any{
			"exited":   1,
			"exitcode": 0,
			"out-data": encoded,
			"err-data": "",
		},
	})
}

func jsonNumber(pid int64) string {
	data, _ := json.Marshal(pid)

	return string(data)
}

func newTestNetworkSession(t *testing.T, handler http.Handler) guestNetworkSession {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client, err := transport.NewClient(
		map[string]transport.NodeConfig{
			"pve": {
				Endpoint: server.URL,
				APIToken: "root@pam!test=secret",
			},
		},
		transport.DefaultMaxRequests,
	)
	if err != nil {
		t.Fatalf("create transport client: %v", err)
	}

	return guestNetworkSession{
		client:  client,
		guest:   transport.Guest{Node: "pve", VMID: 131, Kind: transport.KindQEMU},
		backend: string(netconfig.Networkd),
		settings: netconfig.Settings{
			Name:      "eth0",
			MAC:       "bc:24:11:00:01:31",
			Addresses: []string{},
			DNS:       []string{},
			Search:    []string{},
		},
	}
}

func TestGuestNetworkReconcileActivatesWithoutReboot(t *testing.T) {
	api := &fakeNetworkGuestAPI{
		activateResponses: []string{`{"ready":true}`},
	}
	session := newTestNetworkSession(t, api)

	ready, err := session.reconcile(t.Context(), "apply", true)
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if !ready {
		t.Fatal("expected ready=true")
	}

	if api.reboots != 0 {
		t.Fatalf("expected 0 reboots, got %d", api.reboots)
	}
}

func TestGuestNetworkReconcileSkipsActivateWhenReady(t *testing.T) {
	api := &fakeNetworkGuestAPI{
		statusResponse: `{"ready":true}`,
	}
	session := newTestNetworkSession(t, api)

	ready, err := session.reconcile(t.Context(), "apply", true)
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if !ready {
		t.Fatal("expected ready=true")
	}

	if api.statusCalls != 1 {
		t.Fatalf("expected 1 status check, got %d", api.statusCalls)
	}

	if api.activateIndex != 0 {
		t.Fatalf("expected 0 activate calls when already ready, got %d", api.activateIndex)
	}
}

func TestGuestNetworkReconcileActivatesAfterFileChanges(t *testing.T) {
	api := &fakeNetworkGuestAPI{
		readFiles: map[string]string{
			"/etc/systemd/network/05-pveguest-eth0.link":    "# Managed by pveguest_network_interface\n[Match]\nMACAddress=bc:24:11:00:01:31\n\n[Link]\nName=eth0\n",
			"/etc/systemd/network/05-pveguest-eth0.network": "# Managed by pveguest_network_interface\n[Match]\nMACAddress=bc:24:11:00:01:31\n\n[Network]\nDHCP=ipv4\nIPv6AcceptRA=false\n",
		},
		statusResponse:    `{"ready":true}`,
		activateResponses: []string{`{"ready":true}`},
	}
	session := newTestNetworkSession(t, api)

	ready, err := session.reconcile(t.Context(), "apply", true)
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if !ready {
		t.Fatal("expected ready=true")
	}

	if api.writeCalls != 1 {
		t.Fatalf("expected 1 write call, got %d", api.writeCalls)
	}

	if api.statusCalls != 0 {
		t.Fatalf(
			"expected 0 pre-activate status checks after file changes, got %d",
			api.statusCalls,
		)
	}

	if api.activateIndex != 1 {
		t.Fatalf("expected 1 activate call after file changes, got %d", api.activateIndex)
	}
}

func TestGuestNetworkReconcileRebootsAndWaitsForRename(t *testing.T) {
	originalWait := waitGuestRebootPoll
	polls := 0
	waitGuestRebootPoll = func(_ context.Context, _ time.Duration) error {
		polls++

		return nil
	}
	t.Cleanup(func() { waitGuestRebootPoll = originalWait })

	api := &fakeNetworkGuestAPI{
		activateResponses: []string{
			`{"ready":false,"needs_reboot":true,"reason":"MAC bc:24:11:00:01:31 belongs to ens18, expected eth0"}`,
			`{"ready":true}`,
		},
	}

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost &&
			strings.HasSuffix(request.URL.Path, "/status/reboot") {
			api.mutex.Lock()
			api.unreachableRemaining = 2
			api.mutex.Unlock()
		}

		api.ServeHTTP(writer, request)
	})
	session := newTestNetworkSession(t, handler)

	ready, err := session.reconcile(t.Context(), "apply", true)
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if !ready {
		t.Fatal("expected ready=true after reboot")
	}

	if api.reboots != 1 {
		t.Fatalf("expected 1 reboot, got %d", api.reboots)
	}

	if polls != 2 {
		t.Fatalf("expected 2 post-reboot agent polls, got %d", polls)
	}
}

func TestGuestNetworkReconcileFailsIfRebootStillRequired(t *testing.T) {
	originalWait := waitGuestRebootPoll
	waitGuestRebootPoll = func(_ context.Context, _ time.Duration) error { return nil }
	t.Cleanup(func() { waitGuestRebootPoll = originalWait })

	api := &fakeNetworkGuestAPI{
		activateResponses: []string{
			`{"ready":false,"needs_reboot":true,"reason":"MAC bc:24:11:00:01:31 belongs to ens18, expected eth0"}`,
			`{"ready":false,"needs_reboot":true,"reason":"MAC bc:24:11:00:01:31 belongs to ens18, expected eth0"}`,
		},
	}
	session := newTestNetworkSession(t, api)

	_, err := session.reconcile(t.Context(), "apply", true)
	if err == nil || !strings.Contains(err.Error(), "still requires reboot") {
		t.Fatalf("expected still requires reboot error, got %v", err)
	}

	if api.reboots != 1 {
		t.Fatalf("expected exactly 1 reboot attempt, got %d", api.reboots)
	}
}
