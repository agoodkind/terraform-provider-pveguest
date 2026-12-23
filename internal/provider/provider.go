package provider

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/agoodkind/terraform-provider-pveguest/transport"
)

type pveguestProvider struct {
	version string
}

type providerModel struct {
	Nodes       types.Map   `tfsdk:"nodes"`
	MaxRequests types.Int64 `tfsdk:"max_requests"`

	ControllerCAFile types.String `tfsdk:"controller_ca_file"`

	SMTP2GOAPIKey types.String `tfsdk:"smtp2go_api_key"`
	SMTP2GOAPIURL types.String `tfsdk:"smtp2go_api_url"`
}

const (
	standardEthernetAPI = "standard"
	scopedEthernetAPI   = "scoped"
)

type nodeModel struct {
	EthernetAPI types.String `tfsdk:"ethernet_api"`
	Endpoint    types.String `tfsdk:"endpoint"`
	APIToken    types.String `tfsdk:"api_token"`
	Insecure    types.Bool   `tfsdk:"insecure"`
	NodeName    types.String `tfsdk:"node_name"`

	MaxExecRequests types.Int64 `tfsdk:"max_exec_requests"`
}

type providerData struct {
	scopedEthernet  map[string]bool
	client          *transport.Client
	aptLocks        *guestLocks
	sysrepoLocks    *guestLocks
	hostTargetLocks *hostTargetLocks

	controllerCAFile string

	smtp2go *smtp2goClient
}

// guestLocks serializes mutations for one guest within this provider instance.
// Separate provider instances do not share these locks.
type guestLocks struct {
	mutex sync.Mutex
	locks map[transport.Guest]*sync.Mutex
}

func (locks *guestLocks) lock(guest transport.Guest) func() {
	locks.mutex.Lock()
	guestLock, found := locks.locks[guest]
	if !found {
		guestLock = &sync.Mutex{}
		locks.locks[guest] = guestLock
	}

	locks.mutex.Unlock()

	guestLock.Lock()

	return guestLock.Unlock
}

const hostTargetLockSeparator = "\x00"

// Serialize mutations for one API endpoint, node, and host artifact target
// within this provider instance.
type hostTargetLocks struct {
	nodes map[string]string
	locks *hashLocks
}

var defaultEndpointPorts = map[string]string{"http": "80", "https": "443"}

func newHostTargetLocks(nodes map[string]transport.NodeConfig) (*hostTargetLocks, error) {
	identities := make(map[string]string, len(nodes))
	for name, node := range nodes {
		nodeName := node.NodeName
		if nodeName == "" {
			nodeName = name
		}

		endpoint, err := url.Parse(node.Endpoint)
		if err != nil {
			slog.Error("parse node endpoint failed", "node", name, "err", err)
			return nil, fmt.Errorf("node %q: parse endpoint: %w", name, err)
		}

		identities[name] = hostTargetNode(endpoint, nodeName)
	}

	return &hostTargetLocks{
		nodes: identities,
		locks: &hashLocks{locks: map[string]*sync.Mutex{}},
	}, nil
}

func hostTargetNode(parsed *url.URL, nodeName string) string {
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port == defaultEndpointPorts[scheme] {
		port = ""
	}

	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}

	identity := scheme + "://" + host + strings.TrimRight(parsed.EscapedPath(), "/")

	return identity + hostTargetLockSeparator + nodeName
}

func (locks *hostTargetLocks) lock(node string, target string) func() {
	return locks.locks.lock(locks.nodes[node] + hostTargetLockSeparator + target)
}

// New returns the factory of the pveguest provider. OpenTofu receives version
// as the provider version.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &pveguestProvider{version: version}
	}
}

func (p *pveguestProvider) Metadata(
	_ context.Context,
	_ provider.MetadataRequest,
	resp *provider.MetadataResponse,
) {
	resp.TypeName = "pveguest"
	resp.Version = p.version
}

func (p *pveguestProvider) Schema(
	_ context.Context,
	_ provider.SchemaRequest,
	resp *provider.SchemaResponse,
) {
	resp.Schema = schema.Schema{
		Description: "Declares files, links, apt packages, systemd units, and sysrepo state inside Proxmox guests. " +
			"Commands run through the Proxmox VE API of the hypervisor.",
		Attributes: map[string]schema.Attribute{
			"nodes": schema.MapNestedAttribute{
				Required: true,
				Description: "Hypervisors by name. A resource selects one with its node argument. " +
					"The map key is the node name in the API path unless the entry sets node_name.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"endpoint": schema.StringAttribute{
							Required:    true,
							Description: "URL of the Proxmox VE API, for example https://10.230.0.254:8006.",
						},
						"api_token": schema.StringAttribute{
							Required:    true,
							Sensitive:   true,
							Description: "API token in the form user@realm!tokenid=secret.",
						},
						"node_name": schema.StringAttribute{
							Optional:    true,
							Description: "Proxmox node name in the API path. The default is the map key.",
							Validators: []validator.String{
								stringvalidator.LengthAtLeast(1),
							},
						},
						"insecure": schema.BoolAttribute{
							Optional:    true,
							Description: "Skips TLS certificate verification. The default is false.",
						},
						"ethernet_api": schema.StringAttribute{
							Optional: true,
							Description: "The standard API stages Ethernet changes. " +
								"The scoped API applies changes to one port immediately. Defaults to standard.",
							Validators: []validator.String{
								stringvalidator.OneOf(standardEthernetAPI, scopedEthernetAPI),
							},
						},
						"max_exec_requests": schema.Int64Attribute{
							Optional:    true,
							Description: "This setting limits concurrent guest commands for this node configuration. The default is 4, and the minimum is 1.",
							Validators:  []validator.Int64{int64validator.AtLeast(1)},
						},
					},
				},
			},
			"max_requests": schema.Int64Attribute{
				Optional:    true,
				Description: "Concurrent API requests per hypervisor. The default is 4.",
				Validators:  []validator.Int64{int64validator.AtLeast(1)},
			},
			"controller_ca_file": schema.StringAttribute{
				Optional: true,
				Description: "The controller trusts certificate authorities from this PEM file in addition to " +
					"the system roots when a pveguest_download with fetch = \"controller\" or a pveguest_host_artifact downloads a URL.",
			},
			"smtp2go_api_key": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "The SMTP2GO API key authenticates requests for pveguest_mail_relay. The provider reads PVEGUEST_SMTP2GO_API_KEY when smtp2go_api_key is unset or empty.",
			},
			"smtp2go_api_url": schema.StringAttribute{
				Optional:    true,
				Description: "The SMTP2GO API base URL defaults to https://api.smtp2go.com/v3. The URL must use HTTPS, or HTTP with a loopback host.",
			},
		},
	}
}

func (p *pveguestProvider) Configure(
	ctx context.Context,
	req provider.ConfigureRequest,
	resp *provider.ConfigureResponse,
) {
	var config providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !knownProviderConfiguration(config, resp) {
		return
	}

	nodeModels := make(map[string]nodeModel, len(config.Nodes.Elements()))
	resp.Diagnostics.Append(config.Nodes.ElementsAs(ctx, &nodeModels, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	nodes := make(map[string]transport.NodeConfig, len(nodeModels))
	scoped := make(map[string]bool, len(nodeModels))

	for name, model := range nodeModels {
		if !model.known() {
			resp.Diagnostics.AddError(
				"Unknown provider configuration",
				fmt.Sprintf(
					"All configured arguments of node %q must be known when the provider is configured.",
					name,
				),
			)

			return
		}

		scoped[name] = model.EthernetAPI.ValueString() == scopedEthernetAPI
		nodes[name] = transport.NodeConfig{
			Endpoint: model.Endpoint.ValueString(),
			APIToken: model.APIToken.ValueString(),
			Insecure: model.Insecure.ValueBool(),
			NodeName: model.NodeName.ValueString(),

			MaxExecRequests: int(model.MaxExecRequests.ValueInt64()),
		}
	}

	maxRequests := transport.DefaultMaxRequests
	if !config.MaxRequests.IsNull() {
		maxRequests = int(config.MaxRequests.ValueInt64())
	}

	client, err := transport.NewClient(nodes, maxRequests)
	if err != nil {
		resp.Diagnostics.AddError("Invalid provider configuration", err.Error())
		return
	}

	hostTargetLocks, err := newHostTargetLocks(nodes)
	if err != nil {
		resp.Diagnostics.AddError("Invalid provider configuration", err.Error())
		return
	}

	smtp2goAPIKey := config.SMTP2GOAPIKey.ValueString()
	if smtp2goAPIKey == "" {
		smtp2goAPIKey = os.Getenv(smtp2goEnvironmentName)
	}

	smtp2goAPIURL := config.SMTP2GOAPIURL.ValueString()
	if smtp2goAPIURL == "" {
		smtp2goAPIURL = defaultSMTP2GOAPIURL
	}

	smtp2go, err := newSMTP2GOClient(smtp2goAPIURL, smtp2goAPIKey)
	if err != nil {
		resp.Diagnostics.AddError("Invalid provider configuration", err.Error())
		return
	}

	data := &providerData{
		scopedEthernet:  scoped,
		client:          client,
		aptLocks:        &guestLocks{locks: make(map[transport.Guest]*sync.Mutex)},
		sysrepoLocks:    &guestLocks{locks: make(map[transport.Guest]*sync.Mutex)},
		hostTargetLocks: hostTargetLocks,

		controllerCAFile: config.ControllerCAFile.ValueString(),

		smtp2go: smtp2go,
	}
	resp.ResourceData = data
	resp.DataSourceData = data
}

func (model nodeModel) known() bool {
	return !model.Endpoint.IsUnknown() &&
		!model.APIToken.IsUnknown() &&
		!model.Insecure.IsUnknown() &&
		!model.NodeName.IsUnknown() &&
		!model.MaxExecRequests.IsUnknown() &&
		!model.EthernetAPI.IsUnknown()
}

func knownProviderConfiguration(config providerModel, resp *provider.ConfigureResponse) bool {
	if config.Nodes.IsUnknown() || config.MaxRequests.IsUnknown() {
		resp.Diagnostics.AddError(
			"Unknown provider configuration",
			"The nodes and max_requests arguments must be known when the provider is configured.",
		)

		return false
	}

	if config.ControllerCAFile.IsUnknown() {
		resp.Diagnostics.AddError(
			"Unknown provider configuration",
			"The controller_ca_file argument must be known when the provider is configured.",
		)

		return false
	}

	if config.SMTP2GOAPIKey.IsUnknown() || config.SMTP2GOAPIURL.IsUnknown() {
		resp.Diagnostics.AddError(
			"Unknown provider configuration",
			"The smtp2go_api_key and smtp2go_api_url arguments must be known when the provider is configured.",
		)

		return false
	}

	return true
}

func (p *pveguestProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		newFileResource,
		newDownloadResource,
		newLinkResource,
		newFileAbsentResource,
		newAptPackagesResource,
		newDebPackagesResource,
		newSystemdUnitResource,
		newLocalesResource,
		newMailRelayResource,
		newSysrepoModuleResource,
		newSysrepoDataResource,
		newHostKernelModulesResource,
		func() resource.Resource { return &hostEthernetResource{legacyScoped: true} },
		func() resource.Resource { return newHostBridgeResource() },
		func() resource.Resource { return newHostDHCPResource() },
		func() resource.Resource { return newHostMasqueradeResource() },
		func() resource.Resource { return &hostEthernetResource{} },
		func() resource.Resource { return &hostSRIOVResource{} },
		func() resource.Resource { return &hostSRIOVVFResource{} },
		func() resource.Resource { return &guestNetworkResource{} },
		newHostArtifactResource,
		newHostSecretResource,
		newHostSystemdUnitResource,
		newContainerOptionsResource,
		newContainerPowerResource,
		newVMOptionsResource,
	}
}

func (p *pveguestProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		newHostKernelModulesDataSource,
		func() datasource.DataSource { return &sriovDataSource{} },
	}
}
