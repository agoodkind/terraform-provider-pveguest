# terraform-provider-pveguest

`terraform-provider-pveguest` is an OpenTofu provider that manages Proxmox VE nodes and Debian guests through the Proxmox VE HTTP API instead of SSH.

The provider address is `registry.tf.infra.goodkind.io/goodkind/pveguest`.

## Prerequisites

- OpenTofu with write-only attribute (`content_wo`) support.
- Proxmox VE nodes running the custom API overlay that provides `exec`, `exec-status`, and `exec-ack` with acknowledged result retention. Stock Proxmox VE does not provide these endpoints.
- A running QEMU guest agent inside every virtual machine that uses `kind = "qemu"`.
- Debian inside managed guests.

## Configure the provider

Declare the provider from the private registry and configure each Proxmox VE node with its API endpoint and token:

```hcl
terraform {
  required_providers {
    pveguest = {
      source = "registry.tf.infra.goodkind.io/goodkind/pveguest"
    }
  }
}

provider "pveguest" {
  nodes = {
    suburban = {
      endpoint  = "https://suburban.example.net:8006"
      api_token = var.suburban_api_token
    }
  }
}

variable "suburban_api_token" {
  type      = string
  sensitive = true
}

resource "pveguest_file" "sshd_base" {
  node     = "suburban"
  vmid     = 224
  kind     = "lxc"
  path     = "/etc/ssh/sshd_config.d/10-base.conf"
  content  = "PasswordAuthentication no\n"
  validate = "sshd -t -f %s"
}

resource "pveguest_systemd_unit" "ssh" {
  node    = "suburban"
  vmid    = 224
  kind    = "lxc"
  name    = "ssh.service"
  enabled = true
  active  = true
  restart_on = {
    base = pveguest_file.sshd_base.write_id
  }
}
```

To test a local build before publishing a release, run `make install-mirror`. That target compiles the provider for the host platform and writes the binary to the implied OpenTofu local plugin directory under `~/.terraform.d/plugins/registry.tf.infra.goodkind.io/goodkind/pveguest/`.

## Grant Proxmox API privileges

Each API token needs explicit Proxmox VE privileges matching the resources it manages. A token with privilege separation must have these privileges on its own ACL rather than inheriting them from its parent user.

The table maps each provider capability to its Proxmox ACL scope and required privileges.

Required Proxmox VE privileges:

| Capability | Scope | Privileges |
| --- | --- | --- |
| Guest commands (`lxc` and `qemu`) | `/vms/<vmid>` | `VM.Guest.Exec` |
| Container power (`pveguest_container_power`) | `/vms/<vmid>` | `VM.PowerMgmt` |
| Host kernel modules (`pveguest_host_kernel_modules`) | `/nodes/<node>` | `Sys.KernelModules.Audit`, `Sys.KernelModules.Modify` |
| Host network settings | `/nodes/<node>` | `Sys.HostNetwork.Audit`, `Sys.HostNetwork.Modify` |
| Host artifacts (`pveguest_host_artifact`) | `/nodes/<node>` | `Sys.HostArtifacts.Audit`, `Sys.HostArtifacts.Modify` |
| Host secrets (`pveguest_host_secret`) | `/nodes/<node>` | `Sys.HostArtifacts.Audit`, `Sys.HostSecrets.Modify` |

## Configure a host uplink

Install the [Proxmox overlay](https://github.com/agoodkind/proxmox-overlays) with the host network API before importing an existing uplink. The bridge resource manages one uplink in `interfaces.d`. Proxmox continues to manage the main interfaces file and SDN configuration.

This example uses automatic addressing and lets Proxmox manage DNS.

```hcl
resource "pveguest_host_network_bridge" "uplink" {
  node          = "suburban"
  name          = "vmbr0"
  port          = "nic1"
  autostart     = true
  dhcp4         = true
  slaac         = true
  stp           = false
  forward_delay = 0
}

resource "pveguest_host_dhcp" "client" {
  node    = "suburban"
  wait    = false
  use_dns = false
}

resource "pveguest_host_masquerade" "outbound" {
  node           = "suburban"
  interface      = pveguest_host_network_bridge.uplink.name
  table_name     = "site_nat"
  ipv4_cidr      = "10.240.0.0/16"
  ipv6_cidr      = "fd00::/56"
  conntrack_zone = 1
}
```

Import the bridge with `suburban:vmbr0`. Import each node policy with `suburban`. The provider reads the existing settings during import and verifies each write against the node.

Use the bridge and DHCP `change_id` values to trigger `proxmox_network_applier`. Use the masquerade `change_id` to trigger a systemd daemon reload and restart the nftables service. Removing a resource from the configuration leaves its settings on the host.

## Run the Docker socket proxy

This repository also includes `pveguest-docker-socket`, a local Unix socket proxy that forwards Docker Engine HTTP requests to `/var/run/docker.sock` inside a Proxmox guest over the Proxmox exec API. The guest must run a Docker daemon and provide `curl`, `mkdir`, `dd`, and `rm`. The API token must include `VM.Audit` and `VM.Guest.Exec` on `/vms/<vmid>`. The proxy rejects streaming and connection-upgrade endpoints.

1. Start the proxy before running OpenTofu:

   ```sh
   go run ./cmd/pveguest-docker-socket \
     -node suburban \
     -endpoint https://pve.example.com:8006/ \
     -token-file /path/to/token \
     -vmid 217 \
     -socket /tmp/pveguest-docker.sock
   ```

2. Configure the Docker provider to connect to the local socket:

   ```hcl
   provider "docker" {
     host = "unix:///tmp/pveguest-docker.sock"
   }
   ```

Run `go run ./cmd/pveguest-docker-socket -h` for the available command flags.

## Build and test

Run `make help` to list every build, lint, and test target from `go-makefile`.

- Run `make build` to run every lint and verification gate and compile the provider binary.
- Run `make test` to run unit tests. Acceptance tests skip unless `TF_ACC` has a value.
- Run `make testacc` with the `PVEGUEST_ACC_*` environment variables to run acceptance tests against a real guest and hypervisor. Use `TESTARGS` to filter specific tests, for example `make testacc TESTARGS="-run TestAccLink"`.

Acceptance tests mutate files, packages, units, and host fixtures on the target guest and node. Run acceptance tests only against a dedicated disposable test guest.
