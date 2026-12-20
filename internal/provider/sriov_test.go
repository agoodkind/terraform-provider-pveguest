package provider_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

const (
	sriovNode         = "pve"
	sriovPF           = "enp2s0f0np0"
	sriovPath         = "/api2/json/nodes/pve/sriov/enp2s0f0np0"
	sriovResourceType = "pveguest_host_sriov"
	sriovVFType       = "pveguest_host_sriov_vf"
	zeroMAC           = "00:00:00:00:00:00"
)

type fakeSRIOVAPI struct {
	mu          sync.Mutex
	totalVFs    int64
	numVFs      int64
	desired     *transport.SRIOVDeclaration
	runtimeVFs  map[int64]transport.VFState
	putCount    int
	deleteCount int
	lastPut     *transport.SRIOVDeclaration

	// Optional concurrency verification hooks.
	trackMutations bool
	getDelay       time.Duration
	inFlightRead   bool
	overlaps       int
}

func newFakeSRIOVAPI(totalVFs int64) *fakeSRIOVAPI {
	return &fakeSRIOVAPI{
		totalVFs:   totalVFs,
		runtimeVFs: map[int64]transport.VFState{},
	}
}

func fakePCIForVF(index int64) string {
	return fmt.Sprintf("0000:02:%02x.%d", index/8, index%8+1)
}

func (api *fakeSRIOVAPI) seedPF(numVFs int64, vfs ...transport.VFDeclaration) {
	api.mu.Lock()
	defer api.mu.Unlock()

	copied := make([]transport.VFDeclaration, len(vfs))
	copy(copied, vfs)
	slices.SortFunc(
		copied,
		func(a, b transport.VFDeclaration) int {
			return cmp.Compare(a.Index, b.Index)
		},
	)

	api.numVFs = numVFs
	api.desired = &transport.SRIOVDeclaration{
		NumVFs: numVFs,
		VFs:    copied,
	}
	api.runtimeVFs = make(map[int64]transport.VFState, numVFs)

	desiredByIndex := make(map[int64]transport.VFDeclaration, len(copied))
	for _, entry := range copied {
		desiredByIndex[entry.Index] = entry
	}

	for index := range numVFs {
		if entry, ok := desiredByIndex[index]; ok {
			ifname := entry.Ifname
			if entry.Driver != "vfio-pci" && ifname == "" {
				ifname = fmt.Sprintf("%sv%d", sriovPF, index)
			}

			api.runtimeVFs[index] = transport.VFState{
				VFDeclaration: transport.VFDeclaration{
					Index:  index,
					MAC:    entry.MAC,
					Driver: entry.Driver,
					Ifname: ifname,
				},
				PCI:         fakePCIForVF(index),
				InContainer: false,
			}

			continue
		}

		api.runtimeVFs[index] = transport.VFState{
			VFDeclaration: transport.VFDeclaration{
				Index:  index,
				MAC:    zeroMAC,
				Driver: "iavf",
				Ifname: fmt.Sprintf("%sv%d", sriovPF, index),
			},
			PCI:         fakePCIForVF(index),
			InContainer: false,
		}
	}
}

func (api *fakeSRIOVAPI) snapshotLocked() transport.SRIOVState {
	vfs := make([]transport.VFState, 0, api.numVFs)
	for index := range api.numVFs {
		vfs = append(vfs, api.runtimeVFs[index])
	}

	var desired *transport.SRIOVDeclaration
	if api.desired != nil {
		copied := make([]transport.VFDeclaration, len(api.desired.VFs))
		copy(copied, api.desired.VFs)
		desired = &transport.SRIOVDeclaration{
			NumVFs: api.desired.NumVFs,
			VFs:    copied,
		}
	}

	return transport.SRIOVState{
		NumVFs:   api.numVFs,
		TotalVFs: api.totalVFs,
		Desired:  desired,
		VFs:      vfs,
	}
}

func (api *fakeSRIOVAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path != sriovPath {
		http.NotFound(writer, request)

		return
	}

	switch request.Method {
	case http.MethodGet:
		api.mu.Lock()
		if api.trackMutations {
			if api.inFlightRead {
				api.overlaps++
			}

			api.inFlightRead = true
		}

		snapshot := api.snapshotLocked()
		delay := api.getDelay
		api.mu.Unlock()

		if delay > 0 {
			time.Sleep(delay)
		}

		writeSRIOVData(writer, snapshot)
	case http.MethodPut:
		var incoming transport.SRIOVDeclaration
		if err := json.NewDecoder(request.Body).Decode(&incoming); err != nil {
			http.Error(writer, "invalid JSON", http.StatusBadRequest)

			return
		}

		if incoming.VFs == nil {
			http.Error(writer, "vfs must be an array", http.StatusBadRequest)

			return
		}

		api.mu.Lock()
		if api.trackMutations {
			api.inFlightRead = false
		}

		if incoming.NumVFs > api.totalVFs {
			api.mu.Unlock()
			http.Error(writer, "numvfs exceeds totalvfs", http.StatusInternalServerError)

			return
		}

		for _, entry := range incoming.VFs {
			if entry.Index < 0 || entry.Index >= incoming.NumVFs {
				api.mu.Unlock()
				http.Error(writer, "VF index exceeds numvfs", http.StatusInternalServerError)

				return
			}
		}

		api.putCount++
		copiedPut := make([]transport.VFDeclaration, len(incoming.VFs))
		copy(copiedPut, incoming.VFs)
		api.lastPut = &transport.SRIOVDeclaration{NumVFs: incoming.NumVFs, VFs: copiedPut}

		oldRuntime := api.runtimeVFs
		api.numVFs = incoming.NumVFs
		api.desired = &transport.SRIOVDeclaration{NumVFs: incoming.NumVFs, VFs: copiedPut}
		api.runtimeVFs = make(map[int64]transport.VFState, incoming.NumVFs)

		desiredByIndex := make(map[int64]transport.VFDeclaration, len(copiedPut))
		for _, entry := range copiedPut {
			desiredByIndex[entry.Index] = entry
		}

		for index := range incoming.NumVFs {
			if entry, ok := desiredByIndex[index]; ok {
				ifname := entry.Ifname
				inContainer := false
				if prev, existed := oldRuntime[index]; existed && prev.InContainer &&
					prev.MAC == entry.MAC && prev.Driver == entry.Driver {
					ifname = prev.Ifname
					inContainer = true
				} else if entry.Driver != "vfio-pci" && ifname == "" {
					ifname = fmt.Sprintf("%sv%d", sriovPF, index)
				}

				api.runtimeVFs[index] = transport.VFState{
					VFDeclaration: transport.VFDeclaration{
						Index:  index,
						MAC:    entry.MAC,
						Driver: entry.Driver,
						Ifname: ifname,
					},
					PCI:         fakePCIForVF(index),
					InContainer: inContainer,
				}

				continue
			}

			// Released/undeclared VFs revert to host default driver and zero MAC.
			api.runtimeVFs[index] = transport.VFState{
				VFDeclaration: transport.VFDeclaration{
					Index:  index,
					MAC:    zeroMAC,
					Driver: "iavf",
					Ifname: fmt.Sprintf("%sv%d", sriovPF, index),
				},
				PCI:         fakePCIForVF(index),
				InContainer: false,
			}
		}

		snapshot := api.snapshotLocked()
		api.mu.Unlock()

		writeSRIOVData(writer, snapshot)
	case http.MethodDelete:
		api.mu.Lock()
		api.deleteCount++
		api.numVFs = 0
		api.desired = nil
		api.runtimeVFs = map[int64]transport.VFState{}
		api.mu.Unlock()

		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"data":null}`))
	default:
		http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeSRIOVData(writer http.ResponseWriter, state transport.SRIOVState) {
	writer.Header().Set("Content-Type", "application/json")
	payload, err := json.Marshal(map[string]any{"data": state})
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)

		return
	}

	_, _ = writer.Write(payload)
}

func sriovResourceSchemaType(
	t *testing.T,
	server tfprotov6.ProviderServer,
	typeName string,
) tftypes.Type {
	t.Helper()
	schemaResp, err := server.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}

	resourceSchema, ok := schemaResp.ResourceSchemas[typeName]
	if !ok {
		t.Fatalf("provider does not register %s", typeName)
	}

	return resourceSchema.ValueType()
}

func sriovVFConfigValue(
	t *testing.T,
	typ tftypes.Type,
	vf int64,
	mac string,
	driver string,
	vfIfname *string,
) *tfprotov6.DynamicValue {
	t.Helper()
	vfIfnameVal := tftypes.NewValue(tftypes.String, nil)
	if vfIfname != nil {
		vfIfnameVal = tftypes.NewValue(tftypes.String, *vfIfname)
	}

	val, err := tfprotov6.NewDynamicValue(
		typ,
		tftypes.NewValue(
			typ,
			map[string]tftypes.Value{
				"node":          tftypes.NewValue(tftypes.String, sriovNode),
				"ifname":        tftypes.NewValue(tftypes.String, sriovPF),
				"vf":            tftypes.NewValue(tftypes.Number, vf),
				"mac":           tftypes.NewValue(tftypes.String, mac),
				"driver":        tftypes.NewValue(tftypes.String, driver),
				"vf_ifname":     vfIfnameVal,
				"pci":           tftypes.NewValue(tftypes.String, nil),
				"actual_ifname": tftypes.NewValue(tftypes.String, nil),
				"in_container":  tftypes.NewValue(tftypes.Bool, nil),
				"reconciled":    tftypes.NewValue(tftypes.Bool, nil),
			},
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	return &val
}

func planAndApply(
	t *testing.T,
	server tfprotov6.ProviderServer,
	typeName string,
	prior *tfprotov6.DynamicValue,
	config *tfprotov6.DynamicValue,
) (*tfprotov6.PlanResourceChangeResponse, *tfprotov6.ApplyResourceChangeResponse) {
	t.Helper()
	plan, err := server.PlanResourceChange(
		t.Context(),
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:         typeName,
			PriorState:       prior,
			ProposedNewState: config,
			Config:           config,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(plan.Diagnostics) > 0 {
		t.Fatalf("plan %s: %v", typeName, plan.Diagnostics)
	}

	applied, err := server.ApplyResourceChange(
		t.Context(),
		&tfprotov6.ApplyResourceChangeRequest{
			TypeName:     typeName,
			PriorState:   prior,
			PlannedState: plan.PlannedState,
			Config:       config,
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	return plan, applied
}

func TestHostSRIOVVFLifecycle(t *testing.T) {
	api := newFakeSRIOVAPI(16)
	api.seedPF(
		16,
		transport.VFDeclaration{
			Index:  9,
			MAC:    "bc:24:11:00:01:27",
			Driver: "vfio-pci",
		},
	)

	httpServer := httptest.NewServer(api)
	defer httpServer.Close()

	server := configuredOptionsServer(t, httpServer.URL)
	typ := sriovResourceSchemaType(t, server, sriovVFType)
	nullState := &tfprotov6.DynamicValue{JSON: []byte("null")}

	// 1. Create a vfio-pci VF (index 0) and verify computed pci and sibling preservation.
	vmConfig := sriovVFConfigValue(t, typ, 0, "bc:24:11:00:01:24", "vfio-pci", nil)
	_, createdVM := planAndApply(t, server, sriovVFType, nullState, vmConfig)
	if len(createdVM.Diagnostics) > 0 {
		t.Fatalf("create VF 0: %v", createdVM.Diagnostics)
	}

	vmAttrs := networkAttributes(t, createdVM.NewState, typ)
	if !vmAttrs["pci"].Equal(tftypes.NewValue(tftypes.String, fakePCIForVF(0))) {
		t.Fatalf("VF 0 pci = %v, want %s", vmAttrs["pci"], fakePCIForVF(0))
	}

	if !vmAttrs["actual_ifname"].IsNull() {
		t.Fatalf("VF 0 actual_ifname = %v, want null for vfio-pci", vmAttrs["actual_ifname"])
	}

	if !vmAttrs["in_container"].Equal(tftypes.NewValue(tftypes.Bool, false)) {
		t.Fatalf("VF 0 in_container = %v, want false", vmAttrs["in_container"])
	}

	if !vmAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("VF 0 reconciled = %v, want true", vmAttrs["reconciled"])
	}

	// Sibling VF 9 must still be preserved in desired state.
	api.mu.Lock()
	if len(api.desired.VFs) != 2 || api.desired.VFs[0].Index != 0 || api.desired.VFs[1].Index != 9 {
		t.Fatalf("desired VFs after creating VF 0 = %+v, want indices 0 and 9", api.desired.VFs)
	}

	api.mu.Unlock()

	// 2. Create an LXC native-driver VF (index 4) with vf_ifname = "vfct117".
	ctIfname := "vfct117"
	ctConfig := sriovVFConfigValue(t, typ, 4, "bc:24:11:00:01:17", "iavf", &ctIfname)
	_, createdCT := planAndApply(t, server, sriovVFType, nullState, ctConfig)
	if len(createdCT.Diagnostics) > 0 {
		t.Fatalf("create VF 4: %v", createdCT.Diagnostics)
	}

	ctAttrs := networkAttributes(t, createdCT.NewState, typ)
	if !ctAttrs["vf_ifname"].Equal(tftypes.NewValue(tftypes.String, "vfct117")) {
		t.Fatalf("VF 4 vf_ifname = %v, want vfct117", ctAttrs["vf_ifname"])
	}

	if !ctAttrs["actual_ifname"].Equal(tftypes.NewValue(tftypes.String, "vfct117")) {
		t.Fatalf("VF 4 actual_ifname = %v, want vfct117", ctAttrs["actual_ifname"])
	}

	// Simulate container running: VF 4 moves into container netns and is named eth0.
	api.mu.Lock()
	moved := api.runtimeVFs[4]
	moved.Ifname = "eth0"
	moved.InContainer = true
	api.runtimeVFs[4] = moved
	api.mu.Unlock()

	readCT, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovVFType,
			CurrentState: createdCT.NewState,
		},
	)
	if err != nil || len(readCT.Diagnostics) > 0 {
		t.Fatalf("read VF 4 in container: err=%v diags=%v", err, readCT.Diagnostics)
	}

	ctReadAttrs := networkAttributes(t, readCT.NewState, typ)
	if !ctReadAttrs["vf_ifname"].Equal(tftypes.NewValue(tftypes.String, "vfct117")) ||
		!ctReadAttrs["actual_ifname"].Equal(tftypes.NewValue(tftypes.String, "eth0")) ||
		!ctReadAttrs["in_container"].Equal(tftypes.NewValue(tftypes.Bool, true)) ||
		!ctReadAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("unexpected VF 4 in-container state: %+v", ctReadAttrs)
	}

	// Switch VF 4 from iavf+vf_ifname to vfio-pci (clearing vf_ifname and actual_ifname).
	api.mu.Lock()
	stopped := api.runtimeVFs[4]
	stopped.Ifname = "vfct117"
	stopped.InContainer = false
	api.runtimeVFs[4] = stopped
	api.mu.Unlock()

	ctToVMConfig := sriovVFConfigValue(t, typ, 4, "bc:24:11:00:01:17", "vfio-pci", nil)
	switchPlan, switchedVF4 := planAndApply(
		t,
		server,
		sriovVFType,
		createdCT.NewState,
		ctToVMConfig,
	)
	if len(switchedVF4.Diagnostics) > 0 {
		t.Fatalf("switch VF 4 to vfio-pci: %v", switchedVF4.Diagnostics)
	}

	switchPlanAttrs := networkAttributes(t, switchPlan.PlannedState, typ)
	if !switchPlanAttrs["pci"].Equal(tftypes.NewValue(tftypes.String, fakePCIForVF(4))) {
		t.Fatalf(
			"planned pci on driver switch = %v, want %s",
			switchPlanAttrs["pci"],
			fakePCIForVF(4),
		)
	}

	if switchPlanAttrs["actual_ifname"].IsKnown() {
		t.Fatalf(
			"planned actual_ifname on driver switch = %v, want unknown",
			switchPlanAttrs["actual_ifname"],
		)
	}

	switchedAttrs := networkAttributes(t, switchedVF4.NewState, typ)
	if !switchedAttrs["actual_ifname"].IsNull() || !switchedAttrs["vf_ifname"].IsNull() {
		t.Fatalf("switched VF 4 attrs = %+v, want null vf_ifname and actual_ifname", switchedAttrs)
	}

	// 3. Update VF 0 MAC and verify pci stays known during plan (UseStateForUnknown).
	updatedVMConfig := sriovVFConfigValue(t, typ, 0, "bc:24:11:00:01:99", "vfio-pci", nil)
	updatePlan, updatedVM := planAndApply(
		t,
		server,
		sriovVFType,
		createdVM.NewState,
		updatedVMConfig,
	)
	if len(updatedVM.Diagnostics) > 0 {
		t.Fatalf("update VF 0: %v", updatedVM.Diagnostics)
	}

	plannedVMAttrs := networkAttributes(t, updatePlan.PlannedState, typ)
	if !plannedVMAttrs["pci"].Equal(tftypes.NewValue(tftypes.String, fakePCIForVF(0))) {
		t.Fatalf(
			"planned pci on MAC update = %v, want preserved %s",
			plannedVMAttrs["pci"],
			fakePCIForVF(0),
		)
	}

	// 4. Runtime MAC drift on VF 0 -> Read marks reconciled=false -> Plan marks reconciled=true and pci unknown -> Apply repairs.
	api.mu.Lock()
	drifted := api.runtimeVFs[0]
	drifted.MAC = "02:aa:bb:cc:dd:ee"
	api.runtimeVFs[0] = drifted
	api.mu.Unlock()

	readDrifted, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovVFType,
			CurrentState: updatedVM.NewState,
		},
	)
	if err != nil || len(readDrifted.Diagnostics) > 0 {
		t.Fatalf("read drifted VF 0: err=%v diags=%v", err, readDrifted.Diagnostics)
	}

	driftedAttrs := networkAttributes(t, readDrifted.NewState, typ)
	if !driftedAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, false)) {
		t.Fatalf("drifted VF 0 reconciled = %v, want false", driftedAttrs["reconciled"])
	}

	repairPlan, repairedVM := planAndApply(
		t,
		server,
		sriovVFType,
		readDrifted.NewState,
		updatedVMConfig,
	)
	if len(repairedVM.Diagnostics) > 0 {
		t.Fatalf("repair drifted VF 0: %v", repairedVM.Diagnostics)
	}

	repairPlanAttrs := networkAttributes(t, repairPlan.PlannedState, typ)
	if repairPlanAttrs["pci"].IsKnown() {
		t.Fatalf(
			"repair plan pci = %v, want unknown when prior reconciled is false",
			repairPlanAttrs["pci"],
		)
	}

	repairedAttrs := networkAttributes(t, repairedVM.NewState, typ)
	if !repairedAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("repaired VF 0 reconciled = %v, want true", repairedAttrs["reconciled"])
	}

	// 4b. Runtime numvfs drops to 0 (reboot without restore): Read sets pci=null and reconciled=false, Apply restores.
	api.mu.Lock()
	api.numVFs = 0
	api.runtimeVFs = map[int64]transport.VFState{}
	api.mu.Unlock()

	readMissingRuntime, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovVFType,
			CurrentState: repairedVM.NewState,
		},
	)
	if err != nil || len(readMissingRuntime.Diagnostics) > 0 {
		t.Fatalf("read VF 0 with numvfs=0: err=%v diags=%v", err, readMissingRuntime.Diagnostics)
	}

	missingRuntimeAttrs := networkAttributes(t, readMissingRuntime.NewState, typ)
	if !missingRuntimeAttrs["pci"].IsNull() ||
		!missingRuntimeAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, false)) {
		t.Fatalf(
			"VF 0 with numvfs=0 = %+v, want null pci and reconciled=false",
			missingRuntimeAttrs,
		)
	}

	_, restoredVM := planAndApply(
		t,
		server,
		sriovVFType,
		readMissingRuntime.NewState,
		updatedVMConfig,
	)
	if len(restoredVM.Diagnostics) > 0 {
		t.Fatalf("restore VF 0 after numvfs=0: %v", restoredVM.Diagnostics)
	}

	restoredAttrs := networkAttributes(t, restoredVM.NewState, typ)
	if !restoredAttrs["pci"].Equal(tftypes.NewValue(tftypes.String, fakePCIForVF(0))) ||
		!restoredAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("restored VF 0 = %+v", restoredAttrs)
	}

	// 5. Delete VF 0 -> removed from desired, reset to iavf + zero MAC, siblings VF 4 and VF 9 preserved.
	_, deletedVM := planAndApply(t, server, sriovVFType, repairedVM.NewState, nullState)
	if len(deletedVM.Diagnostics) > 0 {
		t.Fatalf("delete VF 0: %v", deletedVM.Diagnostics)
	}

	api.mu.Lock()
	if len(api.desired.VFs) != 2 || api.desired.VFs[0].Index != 4 || api.desired.VFs[1].Index != 9 {
		t.Fatalf("desired VFs after deleting VF 0 = %+v, want indices 4 and 9", api.desired.VFs)
	}

	released := api.runtimeVFs[0]
	api.mu.Unlock()
	if released.Driver != "iavf" || released.MAC != zeroMAC {
		t.Fatalf("released VF 0 = %+v, want driver iavf and MAC %s", released, zeroMAC)
	}

	// 6. Deleting an already-absent VF is idempotent and does not issue a PUT.
	api.mu.Lock()
	putsBefore := api.putCount
	api.mu.Unlock()

	_, deletedAgain := planAndApply(t, server, sriovVFType, repairedVM.NewState, nullState)
	if len(deletedAgain.Diagnostics) > 0 {
		t.Fatalf("idempotent delete VF 0: %v", deletedAgain.Diagnostics)
	}

	api.mu.Lock()
	putsAfter := api.putCount
	api.mu.Unlock()
	if putsAfter != putsBefore {
		t.Fatalf("idempotent delete issued %d PUTs, want 0", putsAfter-putsBefore)
	}
}

func TestHostSRIOVVFImportState(t *testing.T) {
	api := newFakeSRIOVAPI(16)
	api.seedPF(
		16,
		transport.VFDeclaration{
			Index:  4,
			MAC:    "bc:24:11:00:01:17",
			Driver: "iavf",
			Ifname: "vfct117",
		},
	)

	httpServer := httptest.NewServer(api)
	defer httpServer.Close()

	server := configuredOptionsServer(t, httpServer.URL)
	typ := sriovResourceSchemaType(t, server, sriovVFType)

	imported, err := server.ImportResourceState(
		t.Context(),
		&tfprotov6.ImportResourceStateRequest{
			TypeName: sriovVFType,
			ID:       "pve/enp2s0f0np0/4",
		},
	)
	if err != nil || len(imported.Diagnostics) > 0 || len(imported.ImportedResources) != 1 {
		t.Fatalf("import VF 4: err=%v diags=%v", err, imported.Diagnostics)
	}

	readResp, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovVFType,
			CurrentState: imported.ImportedResources[0].State,
		},
	)
	if err != nil || len(readResp.Diagnostics) > 0 {
		t.Fatalf("read imported VF 4: err=%v diags=%v", err, readResp.Diagnostics)
	}

	attrs := networkAttributes(t, readResp.NewState, typ)
	if !attrs["mac"].Equal(tftypes.NewValue(tftypes.String, "bc:24:11:00:01:17")) ||
		!attrs["driver"].Equal(tftypes.NewValue(tftypes.String, "iavf")) ||
		!attrs["vf_ifname"].Equal(tftypes.NewValue(tftypes.String, "vfct117")) ||
		!attrs["pci"].Equal(tftypes.NewValue(tftypes.String, fakePCIForVF(4))) ||
		!attrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("imported VF 4 state = %+v", attrs)
	}

	// Plan against matching config must require zero changes.
	ctIfname := "vfct117"
	cfg := sriovVFConfigValue(t, typ, 4, "bc:24:11:00:01:17", "iavf", &ctIfname)
	plan, err := server.PlanResourceChange(
		t.Context(),
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:         sriovVFType,
			PriorState:       readResp.NewState,
			ProposedNewState: cfg,
			Config:           cfg,
		},
	)
	if err != nil || len(plan.Diagnostics) > 0 {
		t.Fatalf("plan imported VF 4: err=%v diags=%v", err, plan.Diagnostics)
	}

	plannedAttrs := networkAttributes(t, plan.PlannedState, typ)

	for key, expected := range attrs {
		if !plannedAttrs[key].Equal(expected) {
			t.Errorf(
				"plan after import changed %s: got %v, want %v",
				key,
				plannedAttrs[key],
				expected,
			)
		}
	}

	// Importing an undeclared VF index removes the resource from state on Read.
	missingImport, err := server.ImportResourceState(
		t.Context(),
		&tfprotov6.ImportResourceStateRequest{
			TypeName: sriovVFType,
			ID:       "pve/enp2s0f0np0/7",
		},
	)
	if err != nil || len(missingImport.Diagnostics) > 0 {
		t.Fatalf("import syntax for VF 7: err=%v diags=%v", err, missingImport.Diagnostics)
	}

	readMissing, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovVFType,
			CurrentState: missingImport.ImportedResources[0].State,
		},
	)
	if err != nil || len(readMissing.Diagnostics) > 0 {
		t.Fatalf("read undeclared VF 7: err=%v diags=%v", err, readMissing.Diagnostics)
	}

	missingVal, err := readMissing.NewState.Unmarshal(typ)
	if err != nil {
		t.Fatal(err)
	}

	if !missingVal.IsNull() {
		t.Fatalf("read undeclared VF 7 returned non-null state: %v", missingVal)
	}

	// Invalid import ID formats must fail.
	for _, badID := range []string{
		"pve:enp2s0f0np0:4",
		"pve/enp2s0f0np0",
		"pve/enp2s0f0np0/-1",
		"pve/enp2s0f0np0/01",
		"pve/enp2s0f0np0/abc",
		"/enp2s0f0np0/0",
		"pve/enp2s0f0np0/0/extra",
	} {
		bad, err := server.ImportResourceState(
			t.Context(),
			&tfprotov6.ImportResourceStateRequest{
				TypeName: sriovVFType,
				ID:       badID,
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		if len(bad.Diagnostics) == 0 {
			t.Errorf("expected error for invalid import ID %q", badID)
		}
	}
}

func TestHostSRIOVVFValidationAndGuards(t *testing.T) {
	api := newFakeSRIOVAPI(16)
	httpServer := httptest.NewServer(api)
	defer httpServer.Close()

	server := configuredOptionsServer(t, httpServer.URL)
	typ := sriovResourceSchemaType(t, server, sriovVFType)
	nullState := &tfprotov6.DynamicValue{JSON: []byte("null")}

	// Config validation rejects bad MAC, vfio-pci with vf_ifname, vf_ifname == lo, vf_ifname == PF.
	vfct := "vfct1"
	loName := "lo"

	pfName := sriovPF
	for _, tc := range []struct {
		name     string
		mac      string
		driver   string
		vfIfname *string
	}{
		{"uppercase MAC", "BC:24:11:00:01:24", "vfio-pci", nil},
		{"multicast MAC", "01:24:11:00:01:24", "vfio-pci", nil},
		{"zero MAC", zeroMAC, "vfio-pci", nil},
		{"vfio-pci with vf_ifname", "bc:24:11:00:01:24", "vfio-pci", &vfct},
		{"vf_ifname lo", "bc:24:11:00:01:24", "iavf", &loName},
		{"vf_ifname matches PF", "bc:24:11:00:01:24", "iavf", &pfName},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				cfg := sriovVFConfigValue(t, typ, 0, tc.mac, tc.driver, tc.vfIfname)
				validated, err := server.ValidateResourceConfig(
					t.Context(),
					&tfprotov6.ValidateResourceConfigRequest{
						TypeName: sriovVFType,
						Config:   cfg,
					},
				)
				if err != nil {
					t.Fatal(err)
				}

				if len(validated.Diagnostics) == 0 {
					t.Fatalf("expected validation error for %s", tc.name)
				}
			},
		)
	}

	// Create before PF declaration exists must fail cleanly.
	cfg0 := sriovVFConfigValue(t, typ, 0, "bc:24:11:00:01:24", "vfio-pci", nil)
	_, missingPF := planAndApply(t, server, sriovVFType, nullState, cfg0)
	if len(missingPF.Diagnostics) == 0 {
		t.Fatal("expected error when PF has no saved SR-IOV declaration")
	}

	// Seed PF with 4 VFs and an existing VF 0 + VF 1.
	api.seedPF(
		4,
		transport.VFDeclaration{Index: 0, MAC: "bc:24:11:00:01:24", Driver: "vfio-pci"},
		transport.VFDeclaration{
			Index:  1,
			MAC:    "bc:24:11:00:01:17",
			Driver: "iavf",
			Ifname: "vfct117",
		},
	)

	// VF index >= numvfs must fail.
	cfgOutOfRange := sriovVFConfigValue(t, typ, 4, "bc:24:11:00:01:30", "vfio-pci", nil)
	_, outOfRange := planAndApply(t, server, sriovVFType, nullState, cfgOutOfRange)
	if len(outOfRange.Diagnostics) == 0 {
		t.Fatal("expected error when VF index >= numvfs")
	}

	// Creating an already-declared VF must prompt import instead of overwriting.
	_, existingErr := planAndApply(t, server, sriovVFType, nullState, cfg0)
	if len(existingErr.Diagnostics) == 0 {
		t.Fatal("expected error when creating already-declared VF 0")
	}

	// Duplicate MAC against VF 0 must fail before PUT.
	dupMAC := sriovVFConfigValue(t, typ, 2, "bc:24:11:00:01:24", "vfio-pci", nil)
	_, dupMACResp := planAndApply(t, server, sriovVFType, nullState, dupMAC)
	if len(dupMACResp.Diagnostics) == 0 {
		t.Fatal("expected error for duplicate MAC")
	}

	// Duplicate vf_ifname against VF 1 must fail before PUT.
	dupName := "vfct117"
	dupIfname := sriovVFConfigValue(t, typ, 2, "bc:24:11:00:01:31", "iavf", &dupName)
	_, dupIfnameResp := planAndApply(t, server, sriovVFType, nullState, dupIfname)
	if len(dupIfnameResp.Diagnostics) == 0 {
		t.Fatal("expected error for duplicate vf_ifname")
	}

	api.mu.Lock()
	puts := api.putCount
	api.mu.Unlock()
	if puts != 0 {
		t.Fatalf("guard checks issued %d PUTs, want 0", puts)
	}
}

func TestHostSRIOVVFConcurrentMutations(t *testing.T) {
	api := newFakeSRIOVAPI(16)
	api.seedPF(16)
	api.trackMutations = true
	api.getDelay = 15 * time.Millisecond

	httpServer := httptest.NewServer(api)
	defer httpServer.Close()

	server := configuredOptionsServer(t, httpServer.URL)
	typ := sriovResourceSchemaType(t, server, sriovVFType)
	nullState := &tfprotov6.DynamicValue{JSON: []byte("null")}

	const count = 8
	states := make([]*tfprotov6.DynamicValue, count)
	errCh := make(chan error, count)

	// Concurrently create VFs 0..7 on the same (node, ifname).
	var wg sync.WaitGroup

	for i := range count {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			mac := fmt.Sprintf("bc:24:11:00:02:%02d", idx)
			cfg := sriovVFConfigValue(t, typ, int64(idx), mac, "vfio-pci", nil)
			plan, err := server.PlanResourceChange(
				t.Context(),
				&tfprotov6.PlanResourceChangeRequest{
					TypeName:         sriovVFType,
					PriorState:       nullState,
					ProposedNewState: cfg,
					Config:           cfg,
				},
			)
			if err != nil {
				errCh <- err

				return
			}

			applied, err := server.ApplyResourceChange(
				t.Context(),
				&tfprotov6.ApplyResourceChangeRequest{
					TypeName:     sriovVFType,
					PriorState:   nullState,
					PlannedState: plan.PlannedState,
					Config:       cfg,
				},
			)
			if err != nil {
				errCh <- err

				return
			}

			if len(applied.Diagnostics) > 0 {
				errCh <- fmt.Errorf("VF %d create diagnostics: %v", idx, applied.Diagnostics)

				return
			}

			states[idx] = applied.NewState
		}(
			i,
		)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	api.mu.Lock()
	if api.overlaps != 0 {
		t.Fatalf(
			"detected %d overlapping GET->PUT mutations during concurrent creates",
			api.overlaps,
		)
	}

	if len(api.desired.VFs) != count {
		t.Fatalf(
			"got %d desired VFs after concurrent creates, want %d",
			len(api.desired.VFs),
			count,
		)
	}

	api.mu.Unlock()

	// Concurrently delete even VFs and update odd VFs on the same (node, ifname).
	errCh2 := make(chan error, count)
	for i := range count {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			if idx%2 == 0 {
				applied, err := server.ApplyResourceChange(
					t.Context(),
					&tfprotov6.ApplyResourceChangeRequest{
						TypeName:     sriovVFType,
						PriorState:   states[idx],
						PlannedState: nullState,
						Config:       nullState,
					},
				)
				if err != nil {
					errCh2 <- err

					return
				}

				if len(applied.Diagnostics) > 0 {
					errCh2 <- fmt.Errorf("VF %d delete diagnostics: %v", idx, applied.Diagnostics)
				}

				return
			}

			newMAC := fmt.Sprintf("bc:24:11:00:03:%02d", idx)
			cfg := sriovVFConfigValue(t, typ, int64(idx), newMAC, "vfio-pci", nil)
			plan, err := server.PlanResourceChange(
				t.Context(),
				&tfprotov6.PlanResourceChangeRequest{
					TypeName:         sriovVFType,
					PriorState:       states[idx],
					ProposedNewState: cfg,
					Config:           cfg,
				},
			)
			if err != nil {
				errCh2 <- err

				return
			}

			applied, err := server.ApplyResourceChange(
				t.Context(),
				&tfprotov6.ApplyResourceChangeRequest{
					TypeName:     sriovVFType,
					PriorState:   states[idx],
					PlannedState: plan.PlannedState,
					Config:       cfg,
				},
			)
			if err != nil {
				errCh2 <- err

				return
			}

			if len(applied.Diagnostics) > 0 {
				errCh2 <- fmt.Errorf("VF %d update diagnostics: %v", idx, applied.Diagnostics)
			}
		}(
			i,
		)
	}

	wg.Wait()
	close(errCh2)

	for err := range errCh2 {
		t.Fatal(err)
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	if api.overlaps != 0 {
		t.Fatalf(
			"detected %d overlapping GET->PUT mutations during concurrent updates/deletes",
			api.overlaps,
		)
	}

	if len(api.desired.VFs) != count/2 {
		t.Fatalf(
			"got %d desired VFs after mixed concurrent mutations, want %d: %+v",
			len(api.desired.VFs),
			count/2,
			api.desired.VFs,
		)
	}

	for pos, entry := range api.desired.VFs {
		wantIdx := int64(pos*2 + 1)
		wantMAC := fmt.Sprintf("bc:24:11:00:03:%02d", wantIdx)
		if entry.Index != wantIdx || entry.MAC != wantMAC {
			t.Errorf("desired.VFs[%d] = %+v, want index=%d mac=%s", pos, entry, wantIdx, wantMAC)
		}
	}
}

func sriovPFConfigValue(
	t *testing.T,
	typ tftypes.Type,
	numVFs int64,
	vfs map[string]map[string]tftypes.Value,
) *tfprotov6.DynamicValue {
	t.Helper()
	objType := typ.(tftypes.Object)
	vfsType := objType.AttributeTypes["vfs"].(tftypes.Map)
	actualVFsType := objType.AttributeTypes["actual_vfs"]

	vfsVal := tftypes.NewValue(vfsType, nil)
	if vfs != nil {
		elemType := vfsType.ElementType.(tftypes.Object)

		entries := make(map[string]tftypes.Value, len(vfs))
		for key, fields := range vfs {
			entries[key] = tftypes.NewValue(elemType, fields)
		}

		vfsVal = tftypes.NewValue(vfsType, entries)
	}

	val, err := tfprotov6.NewDynamicValue(
		typ,
		tftypes.NewValue(
			typ,
			map[string]tftypes.Value{
				"node":       tftypes.NewValue(tftypes.String, sriovNode),
				"ifname":     tftypes.NewValue(tftypes.String, sriovPF),
				"numvfs":     tftypes.NewValue(tftypes.Number, numVFs),
				"vfs":        vfsVal,
				"actual_vfs": tftypes.NewValue(actualVFsType, nil),
				"totalvfs":   tftypes.NewValue(tftypes.Number, nil),
				"reconciled": tftypes.NewValue(tftypes.Bool, nil),
			},
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	return &val
}

func TestHostSRIOVWithoutVFsPreservesExistingBindings(t *testing.T) {
	api := newFakeSRIOVAPI(32)
	httpServer := httptest.NewServer(api)
	defer httpServer.Close()

	server := configuredOptionsServer(t, httpServer.URL)
	pfType := sriovResourceSchemaType(t, server, sriovResourceType)
	vfType := sriovResourceSchemaType(t, server, sriovVFType)
	nullState := &tfprotov6.DynamicValue{JSON: []byte("null")}

	// 1. Create pveguest_host_sriov with vfs omitted (null).
	pfConfig16 := sriovPFConfigValue(t, pfType, 16, nil)
	_, createdPF := planAndApply(t, server, sriovResourceType, nullState, pfConfig16)
	if len(createdPF.Diagnostics) > 0 {
		t.Fatalf("create PF without vfs: %v", createdPF.Diagnostics)
	}

	pfAttrs := networkAttributes(t, createdPF.NewState, pfType)
	if !pfAttrs["vfs"].IsNull() {
		t.Fatalf("state vfs = %v, want null when vfs is omitted", pfAttrs["vfs"])
	}

	if !pfAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("state reconciled = %v, want true", pfAttrs["reconciled"])
	}

	// 2. Add two per-VF resources using pveguest_host_sriov_vf.
	ctIfname := "vfct117"
	_, createdVF0 := planAndApply(
		t,
		server,
		sriovVFType,
		nullState,
		sriovVFConfigValue(t, vfType, 0, "bc:24:11:00:01:24", "vfio-pci", nil),
	)
	if len(createdVF0.Diagnostics) > 0 {
		t.Fatalf("create VF 0: %v", createdVF0.Diagnostics)
	}

	_, createdVF4 := planAndApply(
		t,
		server,
		sriovVFType,
		nullState,
		sriovVFConfigValue(t, vfType, 4, "bc:24:11:00:01:17", "iavf", &ctIfname),
	)
	if len(createdVF4.Diagnostics) > 0 {
		t.Fatalf("create VF 4: %v", createdVF4.Diagnostics)
	}

	// 3. Read pveguest_host_sriov: state.vfs must stay null and Plan must propose zero changes!
	readPF, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovResourceType,
			CurrentState: createdPF.NewState,
		},
	)
	if err != nil || len(readPF.Diagnostics) > 0 {
		t.Fatalf("read PF without vfs: err=%v diags=%v", err, readPF.Diagnostics)
	}

	readPFAttrs := networkAttributes(t, readPF.NewState, pfType)
	if !readPFAttrs["vfs"].IsNull() {
		t.Fatalf("read PF vfs = %v, want null", readPFAttrs["vfs"])
	}

	if !readPFAttrs["reconciled"].Equal(tftypes.NewValue(tftypes.Bool, true)) {
		t.Fatalf("read PF reconciled = %v, want true", readPFAttrs["reconciled"])
	}

	noopPlan, err := server.PlanResourceChange(
		t.Context(),
		&tfprotov6.PlanResourceChangeRequest{
			TypeName:         sriovResourceType,
			PriorState:       readPF.NewState,
			ProposedNewState: pfConfig16,
			Config:           pfConfig16,
		},
	)
	if err != nil || len(noopPlan.Diagnostics) > 0 {
		t.Fatalf("plan PF without vfs: err=%v diags=%v", err, noopPlan.Diagnostics)
	}

	noopPlanAttrs := networkAttributes(t, noopPlan.PlannedState, pfType)
	if !noopPlanAttrs["vfs"].IsNull() || !noopPlanAttrs["numvfs"].Equal(readPFAttrs["numvfs"]) {
		t.Fatalf("unexpected plan diff on PF without vfs: %+v", noopPlanAttrs)
	}

	// 4. Update numvfs 16 -> 20 with vfs omitted must preserve VF 0 and VF 4!
	pfConfig20 := sriovPFConfigValue(t, pfType, 20, nil)
	_, updatedPF := planAndApply(t, server, sriovResourceType, readPF.NewState, pfConfig20)
	if len(updatedPF.Diagnostics) > 0 {
		t.Fatalf("update PF numvfs 16 -> 20: %v", updatedPF.Diagnostics)
	}

	api.mu.Lock()
	if api.lastPut == nil || api.lastPut.NumVFs != 20 || len(api.lastPut.VFs) != 2 ||
		api.lastPut.VFs[0].Index != 0 || api.lastPut.VFs[1].Index != 4 {
		t.Fatalf("PUT on PF update did not preserve VFs: %+v", api.lastPut)
	}

	api.mu.Unlock()

	// 5. Shrinking numvfs below existing declared VF 4 must fail cleanly without issuing a PUT.
	api.mu.Lock()
	putsBeforeShrink := api.putCount
	api.mu.Unlock()

	pfConfig4 := sriovPFConfigValue(t, pfType, 4, nil)
	_, shrinkResp := planAndApply(t, server, sriovResourceType, updatedPF.NewState, pfConfig4)
	if len(shrinkResp.Diagnostics) == 0 {
		t.Fatal("expected error when shrinking numvfs to 4 while VF 4 is declared")
	}

	api.mu.Lock()
	putsAfterShrink := api.putCount
	api.mu.Unlock()
	if putsAfterShrink != putsBeforeShrink {
		t.Fatalf("failed shrink issued %d PUTs, want 0", putsAfterShrink-putsBeforeShrink)
	}

	// 6. Migrating an existing legacy pveguest_host_sriov (with vfs map) to vfs omitted preserves existing VFs!
	legacyImport, err := server.ImportResourceState(
		t.Context(),
		&tfprotov6.ImportResourceStateRequest{
			TypeName: sriovResourceType,
			ID:       "pve:enp2s0f0np0",
		},
	)
	if err != nil || len(legacyImport.Diagnostics) > 0 {
		t.Fatalf("import legacy PF: err=%v diags=%v", err, legacyImport.Diagnostics)
	}

	legacyState, err := server.ReadResource(
		t.Context(),
		&tfprotov6.ReadResourceRequest{
			TypeName:     sriovResourceType,
			CurrentState: legacyImport.ImportedResources[0].State,
		},
	)
	if err != nil || len(legacyState.Diagnostics) > 0 {
		t.Fatalf("read imported legacy PF: err=%v diags=%v", err, legacyState.Diagnostics)
	}

	legacyAttrs := networkAttributes(t, legacyState.NewState, pfType)
	if legacyAttrs["vfs"].IsNull() {
		t.Fatal("imported PF should populate vfs for backward compatibility")
	}

	_, migratedPF := planAndApply(t, server, sriovResourceType, legacyState.NewState, pfConfig20)
	if len(migratedPF.Diagnostics) > 0 {
		t.Fatalf("migrate PF from vfs map to omitted vfs: %v", migratedPF.Diagnostics)
	}

	migratedAttrs := networkAttributes(t, migratedPF.NewState, pfType)
	if !migratedAttrs["vfs"].IsNull() {
		t.Fatalf("migrated PF vfs = %v, want null", migratedAttrs["vfs"])
	}

	api.mu.Lock()
	if len(api.desired.VFs) != 2 || api.desired.VFs[0].Index != 0 || api.desired.VFs[1].Index != 4 {
		t.Fatalf("migration clobbered existing VFs: %+v", api.desired.VFs)
	}

	api.mu.Unlock()
}
