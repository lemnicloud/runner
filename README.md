# angelcloud runner

The per-host agent for **angelcloud**, a self-hosted PaaS that runs every service in its own FreeBSD jail.

One runner process runs on each FreeBSD 15 host. It registers with the backend, watches its desired state, and converges the host toward it: runtime templates, source checkouts, build jails, service cells, volumes, private networks, environment files, logs and metrics. It is a level-triggered reconciler — a new revision makes the next reconcile happen sooner, and a backend outage never stops already-running cells.

The runner is the only component that touches workloads. The [backend](../backend) holds desired state; [kproxy](../kproxy) serves traffic; the runner runs the jails.

## Contents

- [What a runner does](#what-a-runner-does)
- [Requirements](#requirements)
- [Quick start with Ansible](#quick-start-with-ansible)
- [Configuration](#configuration)
- [Manual host setup](#manual-host-setup)
- [Kernel resource policy](#kernel-resource-policy)
- [Firewall ownership](#firewall-ownership)
- [IPv6](#ipv6)
- [Metrics](#metrics)
- [Direct S3 listener](#direct-s3-listener)
- [Updates](#updates)
- [Testing](#testing)
- [Related repositories](#related-repositories)

## What a runner does

| Area | Responsibility |
|---|---|
| Runtimes | Builds operator-defined FreeBSD userlands into read-only ZFS templates, validates ELF dependencies and smoke tests, publishes versions, retires unused ones |
| Source | Fetches Git repositories over an egress-checked loopback proxy, snapshots editor source, keeps one dataset per release, never stores credentials in the checkout |
| Builds | Runs a service's build script in a throwaway jail with the tier's limits, a shared build cache, the service's environment, and a namespace time/quota limit |
| Cells | Creates one jail per cell with a VNET, rctl limits, dummynet caps, pf anchors, read-only runtime and release mounts, writable scratch, and environment files on tmpfs |
| Volumes | Creates, resizes, snapshots, clones, copies, mounts and destroys ZFS datasets; runs scheduled exports |
| Networks | Creates bridges, VXLAN interfaces and private DNS records; joins cells to namespace networks |
| Observability | Streams application and build logs to VictoriaLogs; serves Prometheus metrics; reports cell, release, runtime and volume status to the backend |
| Lifecycle | Reconciles desired state, cleans orphaned repositories, handles shells and one-shot exec, and removes retired templates |

Git traffic goes through a temporary loopback CONNECT proxy for HTTPS and SSH (SSH uses FreeBSD's base `/usr/bin/nc`). Each connection resolves once, rejects non-public addresses, and connects to the checked IP, so private Git servers are unsupported, including public names that resolve privately. Redirects get the same checks. Captured host-command output is capped at 8 MiB; exceeding it cancels the command and its process group.

## Requirements

- **FreeBSD 15** with ZFS. The default dataset prefix is `zroot/angelcloud`.
- Root access. The runner creates jails, mounts filesystems, changes firewall anchors and writes under `/var/db` and `/angelcloud`.
- `git` on the host (checkouts run on the host, not in jails) and a working `pkg`/`fetch`.
- `rctl` enabled (`kern.racct.enable=1`), `dummynet` for network caps, `pf`, and `local_unbound` for the cell resolver.
- Go 1.27.3+ on the build machine. The runner itself is a static FreeBSD binary.
- Ansible only if you use the provided playbook.
- Network reachability to the backend's gRPC listener. The runner does not call the backend over HTTP.

## Quick start with Ansible

The playbook is the supported path. It sets up the devfs ruleset, the `/var/run/angel` tmpfs, `lo1`, `unbound`, the ZFS dataset, pf, dummynet, the kernel module (or optional resource-view kernel), the rc service, and a generated `runner.json`.

On the host, under `/data/srv/apps/angelcloud-runner.service` (or your own app directory):

```text
bin/angelcloud-runner       the FreeBSD binary, built elsewhere
join-token                  the pool's join token, mode 0600
ansible.yaml                this repository's deploy/angelcloud-runner.service/ansible.yaml
host.yaml                   optional per-host overrides (see below)
```

Run:

```sh
cd /data/srv/apps/angelcloud-runner.service
ansible-playbook ansible.yaml
```

A deploy replaces `ansible.yaml` but never `host.yaml`. The playbook validates its pf blocks with `pfctl -n` but does not load them; reload pf yourself when it suits. Settings for one host belong in `host.yaml`:

```yaml
acr_ipv6: true
acr_ipv6_address: "2001:db8::10"
acr_resource_view: true
acr_metrics_listen: "127.0.0.1:9101"
acr_storage_endpoint: "10.67.67.1:7444"
```

> The playbook's defaults describe the maintainers' development environment. Review `acr_backend_url`, `acr_private_address`, `acr_zfs_dataset`, `acr_pf_conf` and the package repository settings before running it.

For routine binary or configuration updates:

```sh
ansible-playbook ansible.yaml --tags application
```

This applies the prebuilt runner and host settings without rebuilding the kernel module, installing packages, reconfiguring networking or touching pf. Run the full playbook only for host provisioning.

## Configuration

`runner.json` is deliberately small: only what the runner needs before it can reach the backend. Everything else comes from the backend's watch feed.

| Key | Default | Meaning |
|---|---|---|
| `backend_url` | required | Required configuration; all control traffic currently uses gRPC |
| `name` | required | Unique runner name |
| `join_token` | — | Pool join token; used only for the first registration |
| `credentials_file` | `/var/db/angelcloud/runner.cred` | Stored credentials after registration |
| `state_file` | `/var/db/angelcloud/runner.state` | Local reconcile state |
| `zfs_prefix` | `zroot/angelcloud` | Parent dataset for templates, repos, jails and volumes |
| `private_address` | — | Host address runners and the backend use for private traffic |
| `ipv6` | `false` | Outbound IPv6 for cells and builds through NAT66 (`fd00:b1e5:5ed::/48`); requires `net.inet6.ip6.forwarding=1` |
| `resource_view` | `false` | Use the resource-view kernel policy when KKERNEL is running |
| `dns_conf_file` | `/var/unbound/conf.d/angel-networks.conf` | Private-network DNS include file |
| `dns_control` | `local-unbound-control` | Command used to reload the resolver |
| `jail_conf_dir` | `/var/db/angel/jails` | Generated `jail.conf`, fstab and rctl files per cell; set before the first cell starts |
| `known_hosts_dir` | `/var/db/angelcloud/known_hosts` | Trusted Git host keys, one file per namespace |
| `metrics_listen` | off | Prometheus exporter address, for example `127.0.0.1:9101` |
| `grpc_target` | required | Backend runner gRPC `host:port` |
| `grpc_ca_file` | system pool | PEM CA bundle for the backend |
| `grpc_server_name` | target host | TLS server name override |
| `grpc_plaintext` | `true` | Set `false` for verified TLS |
| `storage_endpoint` | off | Address for the direct S3 gRPC listener; must bind `private_address` |
| `storage_cert`, `storage_key` | — | TLS for the S3 listener (IP SAN required) |

Cell environment files always live on the `/var/run/angel` tmpfs because they contain secrets.

The backend listens for runner gRPC on `127.0.0.1:7443` by default. Set `--grpcListen` on the backend to move it, or pass an empty value to disable it. TLS is optional on the backend: provide both `--grpcCert` and `--grpcKey`. Plaintext is the default, including over WireGuard; no transport flag is needed for it. Set `grpc_plaintext: false` to require verified TLS.

## Manual host setup

The playbook automates these steps. Use them when you manage a host yourself.

### 1. Kernel and sysctls

The default mode requires `mac_angelcloud`. Build [`kmod/mac_angelcloud.c`](kmod/mac_angelcloud.c) against sources matching the host kernel, install `mac_angelcloud.ko` in `/boot/modules`, add `mac_angelcloud_load="YES"` to `/boot/loader.conf`, and load it before starting the runner.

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

Size `vfs.zfs.arc.max` for the host. Runners are dedicated machines and cell memory caps can add up to all of RAM (or more when a pool oversells memory), so a capped ARC keeps host memory predictable.

For the optional resource-view mode, see [Kernel resource policy](#kernel-resource-policy).

### 2. Networking and firewall

```sh
sysrc pf_enable=YES gateway_enable=YES local_unbound_enable=YES
sysrc cloned_interfaces+=lo1 ifconfig_lo1="inet 100.96.0.53/32"
install -m 0600 etc/pf.conf /etc/pf.conf            # then set ext_if
cat etc/devfs.rules >> /etc/devfs.rules
```

[`etc/pf.conf`](etc/pf.conf) is the whole firewall. Set `ext_if` to the host's outbound interface; nothing else is host-specific. To record blocked packets, set `pflog_enable=YES`.

For outbound IPv6, give `ext_if` a static global IPv6 address (not a SLAAC temporary or deprecated one) and set `ext_ip6` in `pf.conf`. Cells' IPv6 is NATed to that one address; `($ext_if)` would rotate through every address on the interface, including link-local and deprecated ones. Then:

```sh
sysrc ipv6_gateway_enable=YES && sysctl net.inet6.ip6.forwarding=1
```

Set `"ipv6": true` in `runner.json` and reload pf.

### 3. Cell DNS resolver

```sh
service local_unbound setup
install -m 0644 etc/unbound-angel.conf /var/unbound/conf.d/angel.conf
```

On a VM behind a resolver that breaks DNSSEC (for example the macOS NAT resolver), add `module-config: "iterator"` to that file.

### 4. Storage and directories

```sh
zfs create -o compression=zstd -o atime=off -o setuid=off \
  -o mountpoint=/angelcloud zroot/angelcloud
echo 'tmpfs /var/run/angel tmpfs rw,mode=0700 0 0' >> /etc/fstab
install -d -m 0700 /var/run/angel /var/db/angel/jails
```

The runner creates `templates`, `repos`, `jails` and `volumes` under `zfs_prefix` as needed. They inherit the parent dataset's `/angelcloud` mountpoint. A different prefix goes in `zfs_prefix`.

### 5. Install, register and start

```sh
install -m 0755 angelcloud-runner /usr/local/bin/
install -m 0555 rc.d/angelcloud_runner /usr/local/etc/rc.d/
install -d -m 0700 /usr/local/etc/angelcloud
install -m 0600 etc/runner.json.sample /usr/local/etc/angelcloud/runner.json
sysrc angelcloud_runner_enable=YES
reboot
```

Edit `runner.json` first: set `backend_url`, a unique `name`, `grpc_target`, and a join token for the pool the host belongs to. On first start the runner registers, stores credentials in `/var/db/angelcloud/runner.cred`, and receives its cell subnet. The join token is not used again.

Operators create pools and join tokens in the backend. A join token is stored as a SHA-256 hash; generate the token, keep it, and paste only its hash into the `pool_join_tokens` record.

## Kernel resource policy

FreeBSD host resource sysctls are global. The runner can hide host load, memory, swap and ZFS ARC counters from cells while leaving CPU identity, topology, page size and CPU-time counters readable. There are two modes:

**Default: stock kernel + `mac_angelcloud`.** The playbook builds the module from `kmod/`, installs it in `/boot/modules`, loads it, and verifies `security.mac.angelcloud.version`. The runner fails closed if the module is absent or its policy version is wrong. A policy update needs a maintenance reboot because the active policy is deliberately not unloadable.

**Optional: resource-view kernel (`acr_resource_view: true`).** The playbook installs `FreeBSD-kernel-kkernel` from a configured `kkernel` package repository, boots it by default, and leaves the stock kernel without the policy as a fallback. This mode gives cells their own CPU, memory and swap view. Build the kernel package with [`.github/workflows/kkernel.yml`](.github/workflows/kkernel.yml) or provide an equivalent repository. Until the host reboots into KKERNEL, cells run without the view.

In both modes, cells use `enforce_statfs=1`. The policy permits mount statistics for customer volumes strictly below `/srv/` and for `/tmp` and `/var/tmp`; `df` and `getfsstat(2)` omit the jail root, release, devfs and private runtime mounts, and direct `statfs(2)` calls on them fail with `EPERM`. Attached volumes report their own ZFS `refquota`; scratch reports the tmpfs cap. Build jails have no volume mounts, so they see no filesystem-capacity information.

### Activating a kernel-policy update

The policy cannot be replaced while loaded. Use a maintenance window for each runner:

1. Announce the window and pause user deploys. angelcloud does not yet have a runner-drain/evacuation workflow, so cells on this runner are unavailable during its reboot.
2. Run `make deploy HOST=<runner-host>`. The playbook installs the new module in `/boot/modules`. If an older `mac_angelcloud` is active, the final version check fails on purpose and the new runner refuses to start until reboot.
3. Reboot: `ssh <runner-host> sudo shutdown -r now`. The new kernel policy loads before the runner and every cell is recreated with the new parameters.
4. Verify `sysctl -n security.mac.angelcloud.version` matches the version required by `internal/agent/resourcehide.go`, `kldstat -q -m mac_angelcloud` succeeds, and `service angelcloud_runner status` reports running.
5. Run the host tests below, or at minimum enter a cell and check `df -h` lists only attached volumes and `sysctl -n hw.physmem` returns no value.
6. Resume deploys after all expected cells report healthy.

## Firewall ownership

| Object | Changed by | When |
|---|---|---|
| `/etc/pf.conf` | The admin, once | At host setup. The backend never touches pf, and the runner never edits this file. |
| `angel/<jail>` anchors | The runner | Cell start: egress, edge access to the web port, dummynet pipes. Flushed when the cell stops. |
| `angnet*` bridges and `ajn*` interfaces (group `angelnet`) | The runner | When a cell in a private network starts or stops. The `angel` rules do not apply to them. |
| `/var/unbound/conf.d/angel-networks.conf` | The runner | When a network's healthy cells change; then it reloads the resolver. |

Reloading `/etc/pf.conf` at any time is safe: per-cell anchors are loaded separately and survive it, and established connections keep their state.

### If the host denies by default

`pf.conf` passes host traffic (`pass all`) and restricts only the `angel` interface group, the cells' platform interfaces. Traffic between cells in a network crosses a bridge, whose interfaces are in `angelnet`; `pass all` lets it through. To replace `pass all` with a default-deny host policy, keep the `angel` rules unchanged after it and add:

```text
block all
pass out quick on $ext_if                              # host egress, and cell egress after NAT
pass quick on angelnet                                 # traffic between cells in a network
pass in on $ext_if proto tcp to port { 80, 443 }       # only on hosts that also run kproxy
pass in on $ext_if proto udp to port 443               # HTTP/3 on kproxy hosts
```

Add whatever the host itself needs (SSH, the backend, WireGuard UDP 51820 from peer runners, VXLAN UDP 4789 only on `wg0`). This variant has not been tested on the dev VM.

## IPv6

Cells get outbound IPv6 through NAT66 when `ipv6` is on:

- The host needs a static global IPv6 address and `net.inet6.ip6.forwarding=1`.
- `pf.conf` references `$ext_ip6` in the cell NAT66 rule.
- Cells get addresses from `fd00:b1e5:5ed::/48` (the same prefix on every host), routed through the host.
- Running cells pick it up at their next start.

The Ansible playbook checks the address and maintains the pf entry when `acr_ipv6: true` and `acr_ipv6_address` are set in `host.yaml`.

## Metrics

With `metrics_listen` set, the runner serves Prometheus text at `GET /metrics`. A scrape reports the cells and volumes as of the last reconcile and never waits for one.

Cells (running cells, not build jails), labeled `namespace_id`, `service_id`, `service`, `cell_id`, `slot`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_cell_cpu_percent` | gauge | rctl `pcpu`, percent of one core |
| `angelcloud_cell_memory_bytes` | gauge | rctl `memoryuse` |
| `angelcloud_cell_disk_read_bytes_total` | counter | ZFS kstat `nread`, per dataset (`root`, `volume`) |
| `angelcloud_cell_disk_write_bytes_total` | counter | ZFS kstat `nwritten`, same datasets |
| `angelcloud_cell_network_receive_bytes_total` | counter | the cell's epair (`platform` or `private`) |
| `angelcloud_cell_network_transmit_bytes_total` | counter | same |

Services with cells here, labeled `namespace_id`, `service_id`, `service`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_repo_used_bytes` | gauge | `zfs used` of `repos/<namespace>` |
| `angelcloud_repo_quota_bytes` | gauge | `zfs quota`, omitted when 0 |

Volumes, labeled `namespace_id`, `service_id` (`(none)` when detached), `volume_id`, `storage_type` (`disk`, `s3_private`, `s3_public`):

| Series | Type | Source |
|---|---|---|
| `angelcloud_volume_used_bytes` | gauge | `zfs used` |
| `angelcloud_volume_quota_bytes` | gauge | `zfs refquota` |

Service logging:

| Series | Type | Source |
|---|---|---|
| `angelcloud_log_queue_entries`, `angelcloud_log_queue_bytes` | gauge | entries and bytes waiting in the in-memory VictoriaLogs queue |
| `angelcloud_log_entries_dropped_total` | counter | dropped entries, labeled by `reason` (`queue_full`, `disabled`, `rejected`) |
| `angelcloud_log_entries_truncated_total` | counter | messages shortened to 16 KiB |
| `angelcloud_log_delivery_errors_total` | counter | failed VictoriaLogs upload attempts |

Disk I/O counts bytes through the filesystem, ARC hits included, per dataset. rctl's `readbps`/`writebps` reset every second, so they cannot be totaled. Sum a cell's datasets after `rate()`, never before: its root series starts over at each jail start. Network counters are read on the host side of each epair with the directions swapped to the cell's point of view. rctl, interface and ZFS counters come from system calls; each dataset's `objsetid` is looked up once with `zfs get`, and volume space is one `zfs get` per scrape.

Keep the exporter off public networks: its labels include namespace and service IDs.

## Direct S3 listener

Set `acr_storage_endpoint` in the host's `host.yaml`, for example `10.67.67.1:7444` (written to `runner.json` as `storage_endpoint`). It must bind the runner's registered private address; empty disables it. The listener registers `runners.grpc_endpoint` and its process instance with the backend and stays unavailable until ordinary volume state and an acknowledged, leased authorization snapshot are applied. Only authenticated kproxy requests reach storage, with SigV4 verified locally.

Plain HTTP gRPC is the default on the private/WireGuard network. Optional `https://IP:port` requires `storage_cert` and `storage_key` with a valid IP SAN and a chain trusted by kproxy. Do not expose the port publicly. No pf reload is required where the VPN interface already permits private traffic. The playbook installs a prebuilt binary; build elsewhere.

## Updates

```sh
make all                       # cross-compile angelcloud-runner for FreeBSD
make deploy HOST=<host>        # back up, install, run the playbook, check service status
```

`make deploy` defaults to the maintainers' development host; pass `HOST` and `APP`. It installs the binary, the playbook and the kernel module sources, backs up the previous files, and runs `ansible-playbook`. A new binary restarts the runner; running cells keep running. For routine updates use the playbook's `application` tag as above.

## Testing

```sh
go test ./...
```

The default suite runs on any platform for logic that does not need FreeBSD. Host-only tests use build tags and must run on the target runner as root:

| Test | What it checks |
|---|---|
| `nethost` | Links a throwaway VNET jail at epair index 100 and measures upload/download through the edge path and the internet |
| `loghost` | Nullfs visibility of `/var/run/log`, combined stdout/stderr, startup EOF behavior, listener replacement, and that no `service.log`/`console.log` is written |
| `kmodhost` | CPU identity/topology/time counters remain readable; protected sysctls are unavailable only in angelcloud jails; disk visibility with a mounted volume; resource-view behavior for cells, build jails and unrelated jails |

Build and run them on the host:

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags nethost -o agent.test ./internal/agent
NETTEST_HOST=1 NETTEST_CASES=0:0,20:50,50:50 ./agent.test -test.run '^TestNetCapsOnHost$' -test.v
```

The network test removes its jail, anchor, pipes and interface after each case; index 100 must be free. The log test needs a throwaway writable clone of a ready runtime root:

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags loghost -o agent.test ./internal/agent
ANGEL_LOGHOST_ROOT=/path/to/throwaway-runtime-root \
  ./agent.test -test.run '^TestFreeBSDDaemonSyslogReconnect$' -test.v
```

The kernel tests:

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags kmodhost -o agent.test ./internal/agent
sudo ANGEL_KMODHOST=1 ./agent.test -test.run '^TestResourceHidingOnHost$' -test.v
sudo ANGEL_KMODHOST=1 ANGEL_KMODHOST_ROOT=/path/to/throwaway-runtime-clone \
  ./agent.test -test.run '^TestDiskVisibilityOnHost$' -test.v
```

Every host test removes what it creates. Use `GOARCH=arm64` on an arm64 host.

## Related repositories

| Repository | Role |
|---|---|
| `backend` | Desired state, deployment orchestration, runner gRPC |
| `kproxy` | Public edge |
| `kproxy-logs-ingest` | Access-log shipping |
| `runtimes` | Editable runtime catalog |
| `frontend` | Console |
| `docs` | [`runner-grpc.md`](../docs/runner-grpc.md), [`install.md`](../docs/install.md), [`jail-resource-spoofing.md`](../docs/jail-resource-spoofing.md) |

## License

BSD-3-Clause. See [LICENSE](LICENSE).
