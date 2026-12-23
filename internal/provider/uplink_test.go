package provider_test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const hostNetworkPrefix = "/api2/json/nodes/pve/host-network/"

type hostNetworkAPI struct {
	mu      sync.Mutex
	path    string
	data    string
	writes  int
	discard bool
}

func (api *hostNetworkAPI) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()
	if req.URL.Path != api.path {
		http.NotFound(w, req)

		return
	}

	switch req.Method {
	case http.MethodGet:
		_, _ = fmt.Fprintf(w, `{"data":%s}`, api.data)
	case http.MethodPut:
		raw, err := io.ReadAll(req.Body)
		if err != nil || !json.Valid(raw) {
			http.Error(w, "invalid request", http.StatusBadRequest)

			return
		}

		api.writes++
		if !api.discard {
			api.data = string(raw)
		}

		_, _ = io.WriteString(w, `{"data":null}`)
	default:
		http.Error(w, "unexpected network operation", http.StatusMethodNotAllowed)
	}
}

type networkCase struct {
	ethernetAPI   string
	wantAutostart bool
	resource      string
	path          string
	id            string
	initial       string
	desired       string
	wire          string
}

func TestHostNetworkLifecycle(t *testing.T) {
	cases := []networkCase{
		{
			resource: "pveguest_host_ethernet",
			path:     "ethernet/lan-0",
			id:       "pve:lan-0",
			initial:  `{"autostart":"0"}`,
			desired:  `{"node":"pve","name":"lan-0","cidr":"192.0.2.4/24","autostart":true,"change_id":null}`,
			wire:     `{"cidr":"192.0.2.4/24","autostart":1}`,
		},
		{
			resource:      "pveguest_host_network_interface",
			ethernetAPI:   "scoped",
			wantAutostart: true,
			path:          "ethernet/ens1f1",
			id:            "pve:ens1f1",
			initial:       `{"cidr":"192.0.2.4/24","cidr6":"2001:db8::4/64","gateway":"192.0.2.1","autostart":"1"}`,
			desired:       `{"node":"pve","name":"ens1f1","cidr":"192.0.2.4/24","cidr6":"2001:db8::5/64","gateway":"192.0.2.1","autostart":true,"change_id":null}`,
			wire:          `{"cidr":"192.0.2.4/24","cidr6":"2001:db8::5/64","gateway":"192.0.2.1","autostart":1}`,
		},
		{
			resource:      "pveguest_host_network_bridge",
			wantAutostart: true,
			path:          "bridges/vmbr0",
			id:            "pve:vmbr0",
			initial:       `{"port":"nic1","autostart":1,"dhcp4":1,"slaac":0,"stp":0,"forward_delay":0}`,
			desired:       `{"node":"pve","name":"vmbr0","port":"nic1","autostart":true,"dhcp4":true,"slaac":true,"stp":false,"forward_delay":0,"change_id":null}`,
			wire:          `{"port":"nic1","autostart":1,"dhcp4":1,"slaac":1,"stp":0,"forward_delay":0}`,
		},
		{
			resource: "pveguest_host_dhcp",
			path:     "dhcp",
			id:       "pve",
			initial:  `{"wait":1,"use_dns":1}`,
			desired:  `{"node":"pve","wait":false,"use_dns":false,"change_id":null}`,
			wire:     `{"wait":0,"use_dns":0}`,
		},
		{
			resource: "pveguest_host_masquerade",
			path:     "masquerade",
			id:       "pve",
			initial:  `{"interface":"vmbr0","table_name":"site_nat","ipv4_cidr":"10.1.0.0/16","ipv6_cidr":"fd00::/56","conntrack_zone":2}`,
			desired:  `{"node":"pve","interface":"vmbr0","table_name":"site_nat","ipv4_cidr":"10.1.0.0/16","ipv6_cidr":"fd00::/56","conntrack_zone":1,"change_id":null}`,
			wire:     `{"interface":"vmbr0","table_name":"site_nat","ipv4_cidr":"10.1.0.0/16","ipv6_cidr":"fd00::/56","conntrack_zone":1}`,
		},
	}
	for _, tc := range cases {
		t.Run(
			tc.resource,
			func(t *testing.T) {
				exerciseHostNetwork(t, tc)
			},
		)
	}
}

func networkServer(t *testing.T, endpoint, mode string) tfprotov6.ProviderServer {
	t.Helper()
	if mode == "" {
		return configuredOptionsServer(t, endpoint)
	}

	unset := tftypes.NewValue(tftypes.String, nil)

	return configuredNodeServer(t, endpoint, unset, unset, tftypes.NewValue(tftypes.String, mode))
}

func exerciseHostNetwork(t *testing.T, tc networkCase) {
	t.Helper()
	ctx := t.Context()
	api := &hostNetworkAPI{path: hostNetworkPrefix + tc.path, data: tc.initial}
	httpServer := httptest.NewServer(api)
	defer httpServer.Close()
	server := networkServer(t, httpServer.URL, tc.ethernetAPI)
	schema, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}

	typ := schema.ResourceSchemas[tc.resource].ValueType()
	imported, err := server.ImportResourceState(
		ctx,
		&tfprotov6.ImportResourceStateRequest{
			TypeName: tc.resource,
			ID:       tc.id,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(imported.Diagnostics) > 0 || len(imported.ImportedResources) != 1 {
		t.Fatalf("import failed: %v", imported.Diagnostics)
	}

	read := func(state *tfprotov6.DynamicValue) *tfprotov6.DynamicValue {
		t.Helper()
		result, err := server.ReadResource(
			ctx,
			&tfprotov6.ReadResourceRequest{
				TypeName:     tc.resource,
				CurrentState: state,
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(result.Diagnostics) > 0 {
			t.Fatal(result.Diagnostics[0].Detail)
		}

		return result.NewState
	}
	prior := read(imported.ImportedResources[0].State)
	state := networkAttributes(t, prior, typ)
	if value, ok := state["autostart"]; ok &&
		!value.Equal(tftypes.NewValue(tftypes.Bool, tc.wantAutostart)) {
		t.Fatalf("imported autostart = %v, want %v", value, tc.wantAutostart)
	}

	if !state["change_id"].Equal(tftypes.NewValue(tftypes.String, "imported")) {
		t.Fatal("import did not initialize change_id")
	}

	config := &tfprotov6.DynamicValue{JSON: []byte(tc.desired)}
	desired := networkAttributes(t, config, typ)
	desired["change_id"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	planned, err := tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, desired))
	if err != nil {
		t.Fatal(err)
	}

	updated, err := server.ApplyResourceChange(
		ctx,
		&tfprotov6.ApplyResourceChangeRequest{
			TypeName:     tc.resource,
			PriorState:   prior,
			PlannedState: &planned,
			Config:       config,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(updated.Diagnostics) > 0 {
		t.Fatal(updated.Diagnostics[0].Detail)
	}

	got := networkAttributes(t, read(updated.NewState), typ)
	if got["change_id"].Equal(state["change_id"]) || !got["change_id"].IsKnown() ||
		got["change_id"].IsNull() {
		t.Fatal("the applied settings did not advance change_id")
	}

	desired["change_id"] = got["change_id"]
	if _, ok := got["method"]; ok {
		desired["method"] = tftypes.NewValue(tftypes.String, "static")
		desired["method6"] = tftypes.NewValue(tftypes.String, "manual")
		if !desired["cidr6"].IsNull() {
			desired["method6"] = tftypes.NewValue(tftypes.String, "static")
		}
	}

	for key, expected := range desired {
		if !got[key].Equal(expected) {
			t.Errorf("read %s = %v, want %v", key, got[key], expected)
		}
	}

	empty := &tfprotov6.DynamicValue{JSON: []byte("null")}
	removed, err := server.ApplyResourceChange(
		ctx,
		&tfprotov6.ApplyResourceChangeRequest{
			TypeName:     tc.resource,
			PriorState:   updated.NewState,
			PlannedState: empty,
			Config:       empty,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(removed.Diagnostics) > 0 {
		t.Fatal(removed.Diagnostics[0].Detail)
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	if api.writes != 1 || !sameNetworkFields(t, api.data, tc.wire) {
		t.Fatalf("got %d writes with %s, want one write with %s", api.writes, api.data, tc.wire)
	}
}

func TestEthernetRequiresImport(t *testing.T) {
	api := &hostNetworkAPI{
		path: hostNetworkPrefix + "ethernet/ens1f1",
		data: `{"cidr":"192.0.2.4/24","cidr6":"2001:db8::4/64","gateway":"192.0.2.1","autostart":1}`,
	}
	httpServer := httptest.NewServer(api)
	defer httpServer.Close()
	server := configuredOptionsServer(t, httpServer.URL)
	config := &tfprotov6.DynamicValue{
		JSON: []byte(
			`{"node":"pve","name":"ens1f1","cidr":"192.0.2.4/24","cidr6":"2001:db8::4/64","gateway":"192.0.2.1","autostart":true,"change_id":null}`,
		),
	}
	result, err := server.ApplyResourceChange(
		t.Context(),
		&tfprotov6.ApplyResourceChangeRequest{
			TypeName:     "pveguest_host_ethernet",
			PriorState:   &tfprotov6.DynamicValue{JSON: []byte("null")},
			PlannedState: config,
			Config:       config,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Diagnostics) != 1 ||
		result.Diagnostics[0].Summary != "Import existing Ethernet configuration" {
		t.Fatalf("expected an import request for a matching port, got %v", result.Diagnostics)
	}
}

func networkAttributes(
	t *testing.T,
	state *tfprotov6.DynamicValue,
	typ tftypes.Type,
) map[string]tftypes.Value {
	t.Helper()
	value, err := state.Unmarshal(typ)
	if err != nil {
		t.Fatal(err)
	}

	var fields map[string]tftypes.Value
	if err := value.As(&fields); err != nil {
		t.Fatal(err)
	}

	return fields
}

func sameNetworkFields(t *testing.T, actual, expected string) bool {
	t.Helper()
	parse := func(s string) map[string]string {
		t.Helper()
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(s), &raw); err != nil {
			t.Fatal(err)
		}

		values := make(map[string]string, len(raw))
		for field, value := range raw {
			values[field] = string(value)
		}

		return values
	}

	return maps.Equal(parse(actual), parse(expected))
}

func TestHostDHCPCreate(t *testing.T) {
	const desired = `{"node":"pve","wait":false,"use_dns":false,"change_id":null}`

	for _, tc := range []struct {
		name      string
		existing  string
		discard   bool
		wantError bool
		writes    int
	}{
		{"create", "null", false, false, 1},
		{"retry after successful PUT", `{"wait":0,"use_dns":0}`, false, false, 0},
		{"unmanaged change needs import", `{"wait":1,"use_dns":1}`, false, true, 0},
		{"missing setting", `{"wait":0}`, false, true, 0},
		{"invalid flag", `{"wait":"2","use_dns":0}`, false, true, 0},
		{"server discards write", "null", true, true, 1},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				api := &hostNetworkAPI{
					path:    hostNetworkPrefix + "dhcp",
					data:    tc.existing,
					discard: tc.discard,
				}
				httpServer := httptest.NewServer(api)
				defer httpServer.Close()
				server := configuredOptionsServer(t, httpServer.URL)
				const typeName = "pveguest_host_dhcp"
				config := &tfprotov6.DynamicValue{JSON: []byte(desired)}
				empty := &tfprotov6.DynamicValue{JSON: []byte("null")}
				plan, err := server.PlanResourceChange(
					t.Context(),
					&tfprotov6.PlanResourceChangeRequest{
						TypeName:         typeName,
						PriorState:       empty,
						ProposedNewState: config,
						Config:           config,
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				if len(plan.Diagnostics) > 0 {
					t.Fatal(plan.Diagnostics[0].Detail)
				}

				applied, err := server.ApplyResourceChange(
					t.Context(),
					&tfprotov6.ApplyResourceChangeRequest{
						TypeName:     typeName,
						PriorState:   empty,
						PlannedState: plan.PlannedState,
						Config:       config,
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				api.mu.Lock()
				defer api.mu.Unlock()
				if (len(applied.Diagnostics) > 0) != tc.wantError || api.writes != tc.writes {
					t.Fatalf("diagnostics = %v, writes = %d", applied.Diagnostics, api.writes)
				}
			},
		)
	}
}

func TestStandardEthernetRefreshPreservesReloadTrigger(t *testing.T) {
	const resource = "pveguest_host_network_interface"

	for _, port := range []struct {
		name string
		data string
	}{
		{
			"enp4s0",
			`{"type":"eth","exists":1,"autostart":1,"priority":4,"method":"static","method6":"static","cidr":"192.0.2.4/24","cidr6":"2001:db8::4/64","gateway":"192.0.2.1"}`,
		},
		{
			"enp2s0f0np0",
			`{"type":"eth","exists":1,"autostart":1,"priority":7,"method":"manual","method6":"manual"}`,
		},
	} {
		t.Run(
			port.name,
			func(t *testing.T) {
				api := &hostNetworkAPI{
					path: "/api2/json/nodes/pve/network/" + port.name,
					data: port.data,
				}
				httpServer := httptest.NewServer(api)
				defer httpServer.Close()
				server := configuredOptionsServer(t, httpServer.URL)
				schema, err := server.GetProviderSchema(
					t.Context(),
					&tfprotov6.GetProviderSchemaRequest{},
				)
				if err != nil {
					t.Fatal(err)
				}

				prior := &tfprotov6.DynamicValue{
					JSON: []byte(
						fmt.Sprintf(`{"node":"pve","name":%q,"change_id":"existing"}`, port.name),
					),
				}
				read, err := server.ReadResource(
					t.Context(),
					&tfprotov6.ReadResourceRequest{TypeName: resource, CurrentState: prior},
				)
				if err != nil {
					t.Fatal(err)
				}

				if len(read.Diagnostics) > 0 {
					t.Fatal(read.Diagnostics[0].Detail)
				}

				state := networkAttributes(
					t,
					read.NewState,
					schema.ResourceSchemas[resource].ValueType(),
				)
				if !state["change_id"].Equal(tftypes.NewValue(tftypes.String, "existing")) {
					t.Fatal("refresh changed the network reload trigger")
				}
			},
		)
	}
}

func TestScopedEthernetDenied(t *testing.T) {
	httpServer := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != hostNetworkPrefix+"ethernet/eno1" {
				t.Errorf("unexpected request to %s", req.URL.Path)
			}

			http.Error(w, "permission denied", http.StatusForbidden)
		}),
	)
	defer httpServer.Close()

	server := networkServer(t, httpServer.URL, "scoped")
	result, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     "pveguest_host_network_interface",
			CurrentState: &tfprotov6.DynamicValue{JSON: []byte(`{"node":"pve","name":"eno1"}`)},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Diagnostics) == 0 {
		t.Fatal("denied Ethernet read succeeded")
	}
}
