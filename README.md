# runner

[![License: BSD-3-Clause](https://img.shields.io/badge/license-BSD--3--Clause-blue.svg)](LICENSE)
[![kkernel](https://github.com/lemnicloud/runner/actions/workflows/kkernel.yml/badge.svg)](https://github.com/lemnicloud/runner/actions/workflows/kkernel.yml)

The per-host agent of [angelbase](https://angelbase.ai.id): it runs every service in its own FreeBSD jail.

One runner process runs on each FreeBSD 15 host. It registers with the control plane, watches its desired state over gRPC, and converges the host toward it: runtime templates, source checkouts, build jails, service cells, volumes, private networks, environment files, logs and metrics.

> **Naming.** angelbase is the product. `angelcloud` is its internal code name and still appears in the binary (`angelcloud-runner`), the rc.d service (`angelcloud_runner`), the kernel module (`mac_angelcloud`), sysctls, ZFS datasets and paths. These names are operational and are not going to change.

## Contents

- [How it fits into angelbase](#how-it-fits-into-angelbase)
- [Features](#features)
- [How it works](#how-it-works)
- [Requirements](#requirements)
- [Building](#building)
- [Configuration](#configuration)
- [Host setup](#host-setup)
- [Kernel resource policy](#kernel-resource-policy)
- [Firewall ownership](#firewall-ownership)
- [Metrics](#metrics)
- [Testing](#testing)
- [Deployment](#deployment)
- [Project layout](#project-layout)
- [Contributing](#contributing)
- [Security](#security)
- [License](#license)

## How it fits into angelbase

angelbase is a Heroku- and Fly.io-style platform as a service built on FreeBSD jails. Its components live in separate repositories in the [lemnicloud](https://github.com/lemnicloud) organization:

| Repository | Role |
|---|---|
| [backend](https://github.com/lemnicloud/backend) | Control plane: desired state, deployments, the runner and edge gRPC services |
| **runner** (this repository) | Per-host agent that runs builds and service cells in jails |
| [kproxy](https://github.com/lemnicloud/kproxy) | Stateless HTTP/QUIC edge proxy in front of the cells |
| [kproxy-logs-ingest](https://github.com/lemnicloud/kproxy-logs-ingest) | Ships kproxy access logs to VictoriaLogs |
| [runtimes](https://github.com/lemnicloud/runtimes) | Runtime catalog the runner builds templates from |
| [frontend](https://github.com/lemnicloud/frontend) | Web console |
| [cli](https://github.com/lemnicloud/cli) | Command-line client |
| [user-docs](https://github.com/lemnicloud/user-docs) | Source of the [user documentation](https://angelbase.ai.id/docs/) |

The backend holds desired state, kproxy serves public traffic, and the runner is the only component that touches workloads.

## Features

| Area | What the runner does |
|---|---|
| Runtimes | Builds operator-defined FreeBSD userlands into read-only ZFS templates, validates ELF dependencies, runs smoke tests and a package audit, publishes versions and retires unused ones |
| Source | Fetches Git repositories through an egress-checked loopback proxy, keeps one dataset per release, and never stores credentials in the checkout |
| Builds | Runs a service's build script in a throwaway jail with the tier's limits, a shared build cache and the service's environment |
| Cells | Creates one jail per cell with a VNET, rctl limits, dummynet bandwidth caps, pf anchors, read-only runtime and release mounts, writable scratch, and environment files on tmpfs |
| Volumes | Creates, resizes, snapshots, clones, copies, mounts and destroys ZFS datasets; runs scheduled exports |
| Encryption | Keeps each namespace's volumes and repositories under its own ZFS encryption root; keys come from the backend and are passed to `zfs` on stdin, never written to disk |
| Networks | Creates bridges, VXLAN interfaces and private DNS records, and joins cells to namespace networks |
| Direct S3 | Optionally serves S3 object storage on volumes to kproxy over a private gRPC listener |
| Observability | Streams application and build logs to VictoriaLogs, serves Prometheus metrics, and reports cell, release, runtime and volume status to the backend |
| Lifecycle | Handles shells and one-shot commands, cleans up orphaned repositories, and removes retired templates |
| Kernel policy | Hides host load, memory, swap and mount information from jails with the `mac_angelcloud` MAC policy, or gives jails their own resource view on the KKERNEL kernel |

## How it works

```text
             backend
     gRPC Watch │ ▲ gRPC Report
                ▼ │
            ┌────────┐   zfs, jail, rctl, pf, dummynet, ifconfig
            │ runner │ ─────────────────────────────────────────►  cells (jails)
            └────────┘
                │ logs                      metrics
                ▼                              ▲
           VictoriaLogs                   Prometheus
```

- **Level-triggered reconciler.** The runner repeatedly compares the backend's desired state with the host and fixes the difference. A new revision makes the next reconcile happen sooner. A backend outage never stops cells that are already running.
- **gRPC only.** All control traffic uses the backend's runner gRPC service. The runner registers once with a pool join token, then authenticates with stored credentials.
- **Small bootstrap config.** `runner.json` holds only what the runner needs to reach the backend; everything else arrives in the watch feed.
- **Egress-checked Git.** Git traffic goes through a temporary loopback CONNECT proxy for HTTPS and SSH (SSH uses FreeBSD's base `/usr/bin/nc`). Each connection resolves once, rejects non-public addresses, and connects to the checked IP, so private Git servers are not supported, including public names that resolve to private addresses. Redirects get the same checks.
- **Bounded host commands.** Captured command output is capped at 8 MiB; exceeding it cancels the command and its process group.

## Requirements

On the host:

- **FreeBSD 15** with ZFS. The default dataset is `zroot/angelcloud`.
- Root access. The runner creates jails, mounts filesystems, changes firewall anchors, and writes under `/var/db` and `/angelcloud`.
- `git` (checkouts run on the host, not in jails) and working `pkg` and `fetch`.
- `rctl` (`kern.racct.enable=1`), `dummynet`, `pf`, and `local_unbound` for the cell resolver.
- The `mac_angelcloud` kernel module (built by the playbook from [`kmod/`](kmod)), or the optional KKERNEL kernel.
- Network access to the backend's runner gRPC listener.
- Ansible, if you use the provided playbook.

On the build machine:

- Go 1.27.3 or newer.
- A checkout of [backend](https://github.com/lemnicloud/backend) next to this repository. `go.mod` replaces the `angelcloud/backend` module with `../backend`, from which the runner takes the shared API types and backup code:

  ```text
  src/
  ├── backend/
  └── runner/
  ```

## Building

The runner is a static Go binary. The Makefile cross-compiles it for FreeBSD from any platform:

```sh
make                    # GOOS=freebsd GOARCH=amd64 CGO_ENABLED=0 go build -o angelcloud-runner .
make GOARCH=arm64       # arm64 hosts
```

The result is `angelcloud-runner` in the repository root (ignored by Git).

## Configuration

The runner reads a JSON bootstrap file, by default `/usr/local/etc/angelcloud/runner.json` (override with `-c <path>`). Start from [`etc/runner.json.sample`](etc/runner.json.sample):

```json
{
  "backend_url": "https://backend.example.internal",
  "name": "runner-1",
  "join_token": "paste the pool's join token here",
  "private_address": "192.168.64.10",
  "zfs_prefix": "zroot/angelcloud"
}
```

Add `grpc_target`, which is required. Every key:

| Key | Default | Meaning |
|---|---|---|
| `backend_url` | required | Backend base URL |
| `name` | required | Unique runner name |
| `grpc_target` | required | Backend runner gRPC address, `host:port` |
| `grpc_plaintext` | `true` | Set `false` to require verified TLS |
| `grpc_ca_file` | system pool | PEM CA bundle for the backend |
| `grpc_server_name` | target host | TLS server name override |
| `join_token` | none | Pool join token, used only for the first registration |
| `credentials_file` | `/var/db/angelcloud/runner.cred` | Credentials stored after registration |
| `state_file` | `/var/db/angelcloud/runner.state` | Local reconcile state |
| `zfs_prefix` | `zroot/angelcloud` | Parent dataset for templates, repositories, jails and volumes |
| `private_address` | none | Host address that runners and the backend use for private traffic |
| `ipv6` | `false` | Outbound IPv6 for cells and builds through NAT66 (`fd00:b1e5:5ed::/48`); needs `net.inet6.ip6.forwarding=1` |
| `resource_view` | `false` | Use the resource-view policy when KKERNEL is running |
| `dns_conf_file` | `/var/unbound/conf.d/angel-networks.conf` | Private-network DNS include file |
| `dns_control` | `local-unbound-control` | Command used to reload the resolver |
| `jail_conf_dir` | `/var/db/angel/jails` | Generated `jail.conf`, fstab and rctl files per cell; set before the first cell starts |
| `known_hosts_dir` | `/var/db/angelcloud/known_hosts` | Trusted Git SSH host keys, one file per namespace |
| `metrics_listen` | off | Prometheus exporter address, for example `127.0.0.1:9101` |
| `storage_endpoint` | off | Direct S3 gRPC listener address; must bind `private_address` |
| `storage_cert`, `storage_key` | none | TLS for the S3 listener (needs an IP SAN) |

Cell environment files always live on the `/var/run/angel` tmpfs because they contain secrets.

The direct S3 listener (`storage_endpoint`) accepts only authenticated kproxy requests and verifies SigV4 locally. It uses plaintext gRPC on the private network by default; an `https://IP:port` endpoint needs `storage_cert` and `storage_key` with a chain kproxy trusts. Do not expose it publicly.

On the backend side, the runner gRPC listener is configured with the backend's `--grpcListen`, `--grpcCert` and `--grpcKey` flags; see the backend repository. Plaintext gRPC is the default, including over WireGuard. Set `grpc_plaintext: false` here to require verified TLS.

Operators create runner pools and join tokens in the backend. A join token is stored there only as a SHA-256 hash: generate the token, keep it, and store its hash in the pool's join-token record. On first start the runner registers, writes its credentials to `credentials_file`, and receives its cell subnet. The join token is not used again.

## Host setup

### With Ansible (recommended)

[`deploy/angelcloud-runner.service/ansible.yaml`](deploy/angelcloud-runner.service/ansible.yaml) provisions a host: the devfs ruleset, the `/var/run/angel` tmpfs, `lo1`, `unbound`, the ZFS dataset, pf rules, dummynet, the kernel module (or KKERNEL), the rc service and a generated `runner.json`. It runs locally on the host from a service directory, by default `/data/srv/apps/angelcloud-runner.service`:

```text
bin/angelcloud-runner       the FreeBSD binary, built elsewhere
join-token                  the pool's join token, mode 0600
ansible.yaml                deploy/angelcloud-runner.service/ansible.yaml
host.yaml                   optional per-host settings
```

```sh
cd /data/srv/apps/angelcloud-runner.service
ansible-playbook ansible.yaml
```

Review the variables at the top of the playbook before the first run. The defaults assume the backend runs on the same host (`acr_backend_url: http://127.0.0.1:3000`, `acr_grpc_target: 127.0.0.1:7443`) and that `/etc/pf.conf` is managed at `/data/etc/pf.conf`. Put per-host values in `host.yaml`; a deploy replaces `ansible.yaml` but never `host.yaml`. If you use another service directory, set `acr_root` there too:

```yaml
acr_root: /srv/apps/angelcloud-runner.service
acr_grpc_target: "10.0.0.1:7443"
acr_ipv6: true
acr_ipv6_address: "2001:db8::10"
acr_resource_view: true
acr_metrics_listen: "127.0.0.1:9101"
acr_storage_endpoint: "10.0.0.10:7444"
```

The playbook validates its pf blocks with `pfctl -n` but does not load them; reload pf when it suits you. For routine binary or configuration updates, skip host provisioning:

```sh
ansible-playbook ansible.yaml --tags application
```

### Manually

#### 1. Kernel and sysctls

The default mode requires `mac_angelcloud`. Build [`kmod/mac_angelcloud.c`](kmod/mac_angelcloud.c) against sources that match the host kernel, install `mac_angelcloud.ko` in `/boot/modules`, add `mac_angelcloud_load="YES"` to `/boot/loader.conf`, and load it before starting the runner.

```sh
echo 'kern.racct.enable=1' >> /boot/loader.conf     # rctl; needs a reboot
echo 'dummynet_load="YES"' >> /boot/loader.conf     # network caps
cat >> /etc/sysctl.conf.local <<'EOF'
security.bsd.see_other_uids=0
security.bsd.unprivileged_read_msgbuf=0
kern.coredump=0
vfs.zfs.arc.max=536870912
EOF
```

Size `vfs.zfs.arc.max` for the host. Cell memory caps can add up to all of RAM, so a capped ARC keeps host memory predictable.

#### 2. Networking and firewall

```sh
sysrc pf_enable=YES gateway_enable=YES local_unbound_enable=YES
sysrc cloned_interfaces+=lo1 ifconfig_lo1="inet 100.96.0.53/32"
install -m 0600 etc/pf.conf /etc/pf.conf            # then set ext_if
cat etc/devfs.rules >> /etc/devfs.rules
```

[`etc/pf.conf`](etc/pf.conf) is the whole firewall. Set `ext_if` to the host's outbound interface; nothing else is host-specific. Set `pflog_enable=YES` to record blocked packets.

For outbound IPv6, give `ext_if` a static global IPv6 address (not a temporary or deprecated SLAAC address) and set `ext_ip6` in `pf.conf`. Cells' IPv6 is NATed to that one address from `fd00:b1e5:5ed::/48`, the same prefix on every host. Then run `sysrc ipv6_gateway_enable=YES && sysctl net.inet6.ip6.forwarding=1`, set `"ipv6": true` in `runner.json`, and reload pf. Running cells pick it up at their next start.

#### 3. Cell DNS resolver

```sh
service local_unbound setup
install -m 0644 etc/unbound-angel.conf /var/unbound/conf.d/angel.conf
```

On a VM behind a resolver that breaks DNSSEC (for example the macOS NAT resolver), add `module-config: "iterator"` to that file.

#### 4. Storage

```sh
zfs create -o compression=zstd -o atime=off -o setuid=off \
  -o mountpoint=/angelcloud zroot/angelcloud
echo 'tmpfs /var/run/angel tmpfs rw,mode=0700 0 0' >> /etc/fstab
install -d -m 0700 /var/run/angel /var/db/angel/jails
```

The runner creates `templates`, `repos`, `jails` and `volumes` under `zfs_prefix` as needed.

[`etc/encrypt-namespace.sh`](etc/encrypt-namespace.sh) moves an existing namespace's datasets under encrypted roots (`move`, then `finish`, or `rollback`). Stop the namespace's services and the runner first.

#### 5. Install and start

```sh
install -m 0755 angelcloud-runner /usr/local/bin/
install -m 0555 rc.d/angelcloud_runner /usr/local/etc/rc.d/
install -d -m 0700 /usr/local/etc/angelcloud
install -m 0600 etc/runner.json.sample /usr/local/etc/angelcloud/runner.json
sysrc angelcloud_runner_enable=YES
reboot
```

Edit `runner.json` before the first start. The rc script logs to `/var/log/angelcloud/runner.log`.

## Kernel resource policy

FreeBSD resource sysctls are global. The runner can hide host load, memory, swap and ZFS ARC counters from jails while leaving CPU identity, topology, page size and CPU-time counters readable. There are two modes.

**Default: stock kernel and `mac_angelcloud`.** The playbook builds the module from [`kmod/`](kmod) against verified release sources, installs it in `/boot/modules`, loads it, and checks `security.mac.angelcloud.version`. The runner fails closed if the module is missing or has the wrong policy version. The policy is deliberately not unloadable, so an update needs a reboot.

**Optional: KKERNEL (`acr_resource_view: true`).** KKERNEL is GENERIC with a resource-view patch ([`kmod/freebsd/`](kmod/freebsd)) and `mac_angelcloud` built in; its kernel ident is `KKERNEL`. Jails get their own CPU, memory and swap view. The playbook installs the `FreeBSD-kernel-kkernel` package from a pkg repository named `kkernel` that you define on the host, boots it by default, and keeps the stock kernel without the policy as a fallback. The [kkernel workflow](.github/workflows/kkernel.yml) builds the package for the latest FreeBSD 15.1 patch level and publishes the repository; to build your own, run [`kmod/freebsd/build-package.sh`](kmod/freebsd/build-package.sh) on FreeBSD against a patched source tree. Until the host reboots into KKERNEL, jails run without the view.

In both modes, cells use `enforce_statfs=1`. `df` and `getfsstat(2)` show only customer volumes below `/srv/`, `/tmp` and `/var/tmp`; the jail root, release, devfs and runtime mounts are omitted, and `statfs(2)` on them fails with `EPERM`. Volumes report their ZFS `refquota`, and scratch reports its tmpfs cap.

### Activating a policy update

The loaded policy cannot be replaced, so plan a maintenance window per runner. angelbase has no runner drain yet, so cells on the runner are unavailable while it reboots.

1. Deploy the new runner (see [Deployment](#deployment)). If an older `mac_angelcloud` is active, the playbook's final version check fails on purpose and the new runner refuses to start until reboot.
2. Reboot the host. The new policy loads before the runner, and every cell is recreated.
3. Check that `sysctl -n security.mac.angelcloud.version` matches the version required by [`internal/agent/resourcehide.go`](internal/agent/resourcehide.go), `kldstat -q -m mac_angelcloud` succeeds, and `service angelcloud_runner status` reports running.
4. Run the `kmodhost` tests below, or at least enter a cell and check that `df -h` lists only attached volumes and `sysctl -n hw.physmem` returns nothing.

## Firewall ownership

| Object | Changed by | When |
|---|---|---|
| `/etc/pf.conf` | The administrator, once | At host setup. Neither the backend nor the runner edits it. |
| `angel/<jail>` anchors | The runner | At cell start: egress, edge access to the web port, dummynet pipes. Flushed when the cell stops. |
| `angnet*` bridges and `ajn*` interfaces (group `angelnet`) | The runner | When a cell in a private network starts or stops |
| `/var/unbound/conf.d/angel-networks.conf` | The runner | When a network's healthy cells change; the runner then reloads the resolver |

Reloading `/etc/pf.conf` is always safe: per-cell anchors are loaded separately and survive it.

`pf.conf` passes host traffic (`pass all`) and restricts only the `angel` interface group. To use a default-deny host policy instead, keep the `angel` rules and add something like:

```text
block all
pass out quick on $ext_if                              # host egress, and cell egress after NAT
pass quick on angelnet                                 # traffic between cells in a network
pass in on $ext_if proto tcp to port { 80, 443 }       # only on hosts that also run kproxy
pass in on $ext_if proto udp to port 443               # HTTP/3 on kproxy hosts
```

Add what the host itself needs: SSH, the backend, WireGuard (UDP 51820) from peer runners, and VXLAN (UDP 4789) only on the WireGuard interface. This variant is untested.

## Metrics

With `metrics_listen` set, the runner serves Prometheus text at `GET /metrics`. A scrape reports cells and volumes as of the last reconcile and never waits for one. Keep the exporter off public networks: its labels include namespace and service IDs.

Running cells, labeled `namespace_id`, `service_id`, `service`, `cell_id`, `slot`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_cell_cpu_percent` | gauge | rctl `pcpu`, percent of one core |
| `angelcloud_cell_memory_bytes` | gauge | rctl `memoryuse` |
| `angelcloud_cell_disk_read_bytes_total` | counter | ZFS kstat `nread`, per dataset (`root`, `volume`) |
| `angelcloud_cell_disk_write_bytes_total` | counter | ZFS kstat `nwritten`, same datasets |
| `angelcloud_cell_network_receive_bytes_total` | counter | The cell's epair (`platform` or `private`) |
| `angelcloud_cell_network_transmit_bytes_total` | counter | Same |

Services with cells on the host, labeled `namespace_id`, `service_id`, `service`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_repo_used_bytes` | gauge | `zfs used` of `repos/<namespace>` |
| `angelcloud_repo_quota_bytes` | gauge | `zfs quota`, omitted when 0 |

Volumes, labeled `namespace_id`, `service_id` (`(none)` when detached), `volume_id`, `storage_type` (`disk`, `s3_private`, `s3_public`):

| Series | Type | Source |
|---|---|---|
| `angelcloud_volume_used_bytes` | gauge | `zfs used` |
| `angelcloud_volume_quota_bytes` | gauge | `zfs refquota` |

Log shipping:

| Series | Type | Meaning |
|---|---|---|
| `angelcloud_log_queue_entries`, `angelcloud_log_queue_bytes` | gauge | Entries and bytes waiting for VictoriaLogs |
| `angelcloud_log_entries_dropped_total` | counter | Dropped entries, labeled by `reason` (`queue_full`, `disabled`, `rejected`) |
| `angelcloud_log_entries_truncated_total` | counter | Messages shortened to 16 KiB |
| `angelcloud_log_delivery_errors_total` | counter | Failed VictoriaLogs uploads |

A cell's root dataset counters restart at each jail start, so apply `rate()` before summing datasets. Network counters are read on the host side of each epair, with directions swapped to the cell's point of view.

## Testing

```sh
go vet ./...
go test ./...
```

The default suite runs on any platform and covers the logic that does not need FreeBSD. Host tests use build tags and must run as root on a FreeBSD runner:

| Tag | What it checks |
|---|---|
| `nethost` | Bandwidth caps through a throwaway VNET jail (epair index 100 must be free) |
| `loghost` | Syslog socket visibility, combined stdout/stderr and listener replacement in a jail |
| `kmodhost` | The kernel policy: readable CPU counters, hidden host resources, disk visibility and the resource view |

Cross-compile a test binary and run it on the host:

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags nethost -o agent.test ./internal/agent
NETTEST_HOST=1 NETTEST_CASES=0:0,20:50,50:50 ./agent.test -test.run '^TestNetCapsOnHost$' -test.v

GOOS=freebsd GOARCH=amd64 go test -c -tags loghost -o agent.test ./internal/agent
ANGEL_LOGHOST_ROOT=/path/to/throwaway-runtime-root \
  ./agent.test -test.run '^TestFreeBSDDaemonSyslogReconnect$' -test.v

GOOS=freebsd GOARCH=amd64 go test -c -tags kmodhost -o agent.test ./internal/agent
sudo ANGEL_KMODHOST=1 ./agent.test -test.run '^TestResourceHidingOnHost$' -test.v
sudo ANGEL_KMODHOST=1 ANGEL_KMODHOST_ROOT=/path/to/throwaway-runtime-clone \
  ./agent.test -test.run '^TestDiskVisibilityOnHost$' -test.v
```

Every host test removes what it creates. Use `GOARCH=arm64` on arm64 hosts.

## Deployment

`make deploy` builds the binary, copies it with the playbook and the kernel module sources to the host over SSH, backs up the installed files under `APP/data/backup-<timestamp>`, installs the new ones, runs `ansible-playbook`, and prints the service status. It needs `sudo` on the host.

```sh
make deploy HOST=admin@runner1.example.com APP=/data/srv/apps/angelcloud-runner.service
```

`HOST` is the SSH destination and `APP` is the service directory on the host. Both are required. To avoid typing them, put them in an untracked `local.mk`, which the Makefile includes:

```make
HOST ?= admin@runner1.example.com
APP  ?= /data/srv/apps/angelcloud-runner.service
```

`make -n deploy` prints the commands without running them. A new binary restarts the runner; running cells keep running.

## Project layout

```text
main.go                          entry point (angelcloud-runner)
internal/agent/                  reconciler, cells, builds, runtimes, volumes, networks, gRPC client, metrics
kmod/mac_angelcloud.c            MAC policy module for the stock kernel
kmod/freebsd/                    KKERNEL config, resource-view patch and package build script
etc/                             sample runner.json, pf.conf, devfs rules, unbound config, encryption script
rc.d/angelcloud_runner           FreeBSD rc script
deploy/angelcloud-runner.service/
                                 Ansible playbook for host provisioning and updates
.github/workflows/kkernel.yml    builds and publishes the KKERNEL package repository
```

## Contributing

Issues and pull requests are welcome. Keep changes focused, run `gofmt`, `go vet ./...` and `go test ./...` before submitting, and run the relevant host tests when you change jail, network or kernel behaviour. Commit messages use a short imperative title and a plain body.

## Security

Please report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## License

BSD-3-Clause. See [LICENSE](LICENSE).
