# angelcloud runner

Agent on each FreeBSD host: builds runtimes (defined in the backend's `runtimes` collection) into ZFS templates, checks out services from git into ZFS datasets and runs their build scripts in throwaway build jails, and reconciles desired state from the backend into cells, one jail each (ZFS clones, VNET, rctl limits including disk throttles, dummynet bandwidth caps, pf, network bridges, private DNS). It also creates, resizes, mounts and destroys volumes, injects environment variables, captures logs, and destroys runtime templates the backend retires.

Design docs live in the `docs` repository.

Git repository traffic uses a temporary loopback CONNECT proxy for HTTPS and SSH
(the latter uses FreeBSD's base `/usr/bin/nc`). Each connection resolves once,
rejects nonpublic addresses, and connects to the checked IP. Private Git servers
are therefore unsupported, including public names that resolve privately. Redirects
receive the same checks. Captured cancellable host-command output is limited to 8 MiB; exceeding
it cancels the command and its process group.

## Host setup

An admin prepares each host once; after that the runner manages everything per cell. The files referenced here are in [`etc/`](etc). Requires FreeBSD 15 with ZFS.

On a host managed with per-service Ansible playbooks under `/data/srv/apps`, use [`deploy/angelcloud-runner.service/`](deploy/angelcloud-runner.service/ansible.yaml) instead of the steps below. Copy the folder there, add the binary to `bin/` and the pool's join token to `join-token` (`0600`), and run its `ansible.yaml`. It sets up the devfs ruleset, the `/var/run/angel` tmpfs, `lo1`, the `unbound` package as the cells' resolver (the host's own DNS is untouched), the ZFS dataset (mounted at `/angelcloud`), the pf blocks (checked with `pfctl -n` but not loaded: reloading pf also resets tables defined in `pf.conf`, so you pick the moment), and the `angelcloud_runner` service. It also writes `dummynet_load="YES"` to `/boot/loader.conf` and loads dummynet immediately, so per-cell network caps survive a reboot without one now. Settings for one host go in `host.yaml` next to the playbook (a deploy replaces `ansible.yaml`, never `host.yaml`). With `acr_ipv6: true` and `acr_ipv6_address` (the host's stable global IPv6 address) there, it also checks that address is on the host and usable, maintains `ext_ip6` in the PF configuration and references `$ext_ip6` in the cell NAT66 rule, turns on IPv6 forwarding (now and at boot), and sets `ipv6` in `runner.json`, so cells get outbound IPv6. Runner process logs go to `/data/log/angelcloud/`; service logs go directly from in-memory Unix sockets to VictoriaLogs.

The playbook also builds and loads `mac_angelcloud`, a non-unloadable FreeBSD MAC policy that lets cells inspect CPU identity, count, nominal capacity, topology and time counters while denying host load averages, dynamic CPU telemetry, RAM, ZFS ARC and swap sysctls. CPU time counters remain readable because Node-compatible `os.cpus()` implementations require them even when callers only access the CPU model. Current frequency, temperature and C-state usage remain hidden. The policy also hides filesystem statistics for the jail root, release and runtime mounts. Attached customer volumes below `/srv`, plus `/tmp` and `/var/tmp`, remain visible to `df` and `statfs`. It downloads the matching release's `src.txz`, verifies it against the FreeBSD release `MANIFEST`, installs the module in `/boot/modules`, and loads it at boot. The runner fails closed when the module is absent or its policy version is wrong. A policy update needs a maintenance reboot because the active policy is intentionally not unloadable.

Cells use `enforce_statfs=1`, while the policy permits mount statistics for customer volumes strictly below `/srv/` and for `/tmp` and `/var/tmp`. `df` and `getfsstat(2)` omit the jail root, release, devfs and private runtime mounts. Direct `statfs(2)` calls on them fail with `EPERM`. Attached volumes report their own ZFS `refquota`. Scratch reports the tmpfs cap. Build jails have no volume mounts, so they see no filesystem-capacity information.

### Activating a kernel-policy update

The policy cannot be replaced while loaded. Use a maintenance window for each runner:

1. Announce a maintenance window and pause user deploys. AngelCloud does not have a working runner-drain/evacuation workflow yet, so cells on this runner will be unavailable during its reboot.
2. Run `make deploy HOST=<runner-host>`. The playbook installs the new module in `/boot/modules`. If an older `mac_angelcloud` is already active, the final version check intentionally fails and the new runner refuses to start until reboot.
3. Reboot the host with `ssh <runner-host> sudo shutdown -r now`. This loads the new module before the runner and recreates every cell with the new jail parameters.
4. After the host returns, verify `sysctl -n security.mac.angelcloud.version` prints the version required by `internal/agent/resourcehide.go`, `kldstat -q -m mac_angelcloud` succeeds, and `service angelcloud_runner status` reports running.
5. Run the host tests below, or at minimum enter a cell and verify `df -h` lists only attached volumes and `sysctl -n hw.physmem` returns no value.
6. Resume user deploys after all expected cells report healthy.

### Settings in `runner.json`

| Key | Default | |
|---|---|---|
| `backend_url`, `name`, `join_token` | | Required; the join token is only used for the first registration |
| `credentials_file`, `state_file` | `/var/db/angelcloud/runner.cred`, `.state` | |
| `zfs_prefix` | `zroot/angelcloud` | |
| `private_address` | | |
| `ipv6` | false | Outbound IPv6 for cells and builds through NAT66 (`fd00:b1e5:5ed::/48`). The runner won't start with it on unless `net.inet6.ip6.forwarding` is `1`. Running cells get it at their next start |
| `dns_conf_file`, `dns_control` | `/var/unbound/conf.d/angel-networks.conf`, `local-unbound-control` | Networks' private DNS: the file the runner writes, and the command it runs with `reload` |
| `jail_conf_dir` | `/var/db/angel/jails` | Generated `jail.conf`, fstab and rctl files per cell. Set it before the first cell starts: stopping a cell reads its config from here |
| `metrics_listen` | (off) | Address of the Prometheus exporter, for example `127.0.0.1:9101`. Serves `GET /metrics` (see below) |
| `grpc_target` | | Required `host:port` of the backend runner gRPC service. Control, file transfer, and shells use gRPC |
| `grpc_ca_file`, `grpc_server_name` | system pool, target host | PEM CA bundle and optional TLS server name |
| `grpc_plaintext` | true | Defaults to plaintext; set false to enable verified TLS |

Cell environment files always live on the `/var/run/angel` tmpfs: they hold secrets.

The backend listens for runner gRPC on `127.0.0.1:7443` with no extra flags. Set `--grpcListen` to move it, or pass an empty value to turn it off. TLS is optional on the backend: provide both `--grpcCert` and `--grpcKey` to enable it. No transport flag is needed for plaintext, including over WireGuard. Set `grpc_plaintext: false` to enable verified TLS. The runner does not call the backend over HTTP. Log ingest and Prometheus stay on their own ports.

### 1. Kernel and sysctls

`mac_angelcloud` is mandatory. The Ansible playbook installs it automatically. A manually managed host must build [`kmod/mac_angelcloud.c`](kmod/mac_angelcloud.c) against sources matching its kernel, install `mac_angelcloud.ko` in `/boot/modules`, add `mac_angelcloud_load="YES"` to `/boot/loader.conf`, and load it before starting the runner.

```sh
echo 'kern.racct.enable=1' >> /boot/loader.conf     # rctl (needs a reboot)
echo 'dummynet_load="YES"' >> /boot/loader.conf     # network caps; the runner loads dummynet on demand (and sets net.inet.ip.dummynet.io_fast=1), this keeps it after a reboot
cat >> /etc/sysctl.conf.local <<'EOF'
security.bsd.see_other_uids=0
security.bsd.unprivileged_read_msgbuf=0
kern.coredump=0
vfs.zfs.arc.max=536870912
EOF
```

Size `vfs.zfs.arc.max` for the host: runners are dedicated machines and cell memory caps can add up to all of RAM (or more, when the pool oversells memory), so a capped ARC keeps the host's own memory predictable.

### 2. Networking and firewall

```sh
sysrc pf_enable=YES gateway_enable=YES local_unbound_enable=YES
sysrc cloned_interfaces+=lo1 ifconfig_lo1="inet 100.96.0.53/32"
install -m 0600 etc/pf.conf /etc/pf.conf            # then set ext_if
cat etc/devfs.rules >> /etc/devfs.rules
```

[`etc/pf.conf`](etc/pf.conf) is the whole firewall. Set `ext_if` to the host's outbound interface; nothing else in it is host-specific. To also record blocked packets, set `pflog_enable=YES`.

For outbound IPv6 from cells, give `ext_if` a static global IPv6 address (not a SLAAC temporary or deprecated one) and set `ext_ip6` in `pf.conf` to it: cells' IPv6 is NATed to that one address. `($ext_if)` would rotate through every address on the interface, link-local and deprecated ones included. Then:

```sh
sysrc ipv6_gateway_enable=YES && sysctl net.inet6.ip6.forwarding=1
```

and set `"ipv6": true` in `runner.json`, and reload pf.

### 3. Cell DNS resolver

```sh
service local_unbound setup
install -m 0644 etc/unbound-angel.conf /var/unbound/conf.d/angel.conf
```

On a VM behind a resolver that breaks DNSSEC (the macOS NAT resolver, for example), add `module-config: "iterator"` to that file.

### 4. Storage and directories

```sh
zfs create -o compression=zstd -o atime=off -o setuid=off -o mountpoint=/angelcloud zroot/angelcloud
echo 'tmpfs	/var/run/angel	tmpfs	rw,mode=0700	0	0' >> /etc/fstab   # cell env files (secrets) never touch ZFS
install -d -m 0700 /var/run/angel /var/db/angel/jails
```

The runner creates the datasets under `zroot/angelcloud` (`templates`, `repos`, `jails`, `volumes`) as it needs them. They inherit the parent dataset's `/angelcloud` mountpoint. A different dataset prefix goes in `zfs_prefix`.

### 5. Install, register and start

```sh
install -m 0755 angelcloud-runner /usr/local/bin/
install -m 0555 rc.d/angelcloud_runner /usr/local/etc/rc.d/
install -d -m 0700 /usr/local/etc/angelcloud
install -m 0600 etc/runner.json.sample /usr/local/etc/angelcloud/runner.json   # then edit it
sysrc angelcloud_runner_enable=YES
reboot
```

In `runner.json`, set the backend URL, a unique runner name, and a join token for the pool the host belongs to (operators create pools and join tokens in the backend). On first start the runner registers, stores its credentials in `/var/db/angelcloud/runner.cred`, and gets its cell subnet; the join token isn't used again.
## Who changes the firewall

| | Changes | When |
|---|---|---|
| `/etc/pf.conf` | The admin, once | At host setup. The backend never touches pf, and the runner never edits this file. |
| `angel/<jail>` anchors | The runner | When a cell starts: allow its egress, and let the edge reach its web port, through the tier's dummynet pipes when it sets network caps. Flushed when the cell stops, and the pipes are deleted. |
| Network bridges (`angnet*`) and interfaces (`ajn*`), in group `angelnet` | The runner | When a cell in a network starts or stops. The `angel` rules don't apply to them (see below). |
| `/var/unbound/conf.d/angel-networks.conf` | The runner | When a network's healthy cells change; then it reloads the resolver. |

Reloading `/etc/pf.conf` (`pfctl -f /etc/pf.conf`) is safe at any time: the per-cell anchors are loaded separately and survive it, and established connections keep their state.

### If the host denies by default

`pf.conf` passes host traffic (`pass all`) and restricts only the `angel` interface group, the cells' platform interfaces. Traffic between cells in a network crosses a bridge, whose interfaces are in a separate group, `angelnet`, and `pass all` is what lets it through. To replace `pass all` with a default-deny host policy, keep the `angel` rules unchanged after it and add:

```
block all                       # instead of "pass all"
pass out quick on $ext_if       # host egress, and cell egress after NAT (cells reach the internet, the resolver forwards)
pass quick on angelnet          # traffic between cells inside a network
pass in on $ext_if proto tcp to port { 80, 443 }   # only on hosts that also run kproxy
pass in on $ext_if proto udp to port 443         # HTTP/3 on kproxy hosts
```

plus whatever the host itself needs (SSH, the backend, and across hosts WireGuard on UDP 51820 from peer runners, VXLAN on UDP 4789 only on `wg0`). This variant hasn't been tested on the dev VM yet.

## Metrics

With `metrics_listen` set, the runner serves Prometheus text at `GET /metrics`. A scrape reports the cells and volumes as of the last reconcile and never waits for one.

Cells (running ones, not build jails), labeled `namespace_id`, `service_id`, `service`, `cell_id`, `slot`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_cell_cpu_percent` | gauge | rctl `pcpu`, percent of one core (the tier's CPU unit) |
| `angelcloud_cell_memory_bytes` | gauge | rctl `memoryuse` (what the tier's memory cap counts) |
| `angelcloud_cell_disk_read_bytes_total` | counter | ZFS kstat `nread`, one series per dataset: the jail root (`dataset="root"`) and each volume (`dataset="volume"`, `volume_id`) |
| `angelcloud_cell_disk_write_bytes_total` | counter | ZFS kstat `nwritten`, same datasets |
| `angelcloud_cell_network_receive_bytes_total` | counter | the cell's epair, labeled `iface` `platform` or `private` |
| `angelcloud_cell_network_transmit_bytes_total` | counter | same |

Services with cells here, labeled `namespace_id`, `service_id`, `service`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_repo_used_bytes` | gauge | `zfs used` of `repos/<namespace>`, labeled `namespace_id` |
| `angelcloud_repo_quota_bytes` | gauge | `zfs quota` of that dataset. Left out when the value is 0 |

Volumes, labeled `namespace_id`, `service_id` (the service it's attached to, `(none)` when detached), `volume_id`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_volume_used_bytes` | gauge | `zfs used`, labeled `storage_type`: `disk`, `s3_private` or `s3_public`. Changing a volume's S3 access starts a new series |
| `angelcloud_volume_quota_bytes` | gauge | `zfs refquota` (the volume's size), labeled `storage_type` |

Service logging:

| Series | Type | Source |
|---|---|---|
| `angelcloud_log_queue_entries`, `angelcloud_log_queue_bytes` | gauge | Entries and bytes waiting in the in-memory VictoriaLogs queue |
| `angelcloud_log_entries_dropped_total` | counter | Entries dropped because the queue was full, logging was disabled, or VictoriaLogs rejected the batch, labeled by `reason` (`queue_full`, `disabled`, `rejected`) |
| `angelcloud_log_entries_truncated_total` | counter | Messages shortened to 16 KiB |
| `angelcloud_log_delivery_errors_total` | counter | Failed VictoriaLogs upload attempts |

Disk IO counts bytes through the filesystem, ARC hits included, per dataset (rctl's `readbps` and `writebps` reset every second, so they can't be totaled). Sum a cell's datasets after `rate()`, never before: its root series starts over at each jail start. Network counts are read on the host side of each epair, with the directions swapped to the cell's point of view. rctl, interface and ZFS counters are read with system calls (`rctl_get_racct`, `NET_RT_IFLIST`, `__sysctlbyname`). Each dataset's `objsetid` is looked up once with `zfs get`, and volume space is one `zfs get` per scrape.

## Checking network caps on a host

`internal/agent/nethost_test.go` (build tag `nethost`, skipped by `go test ./...`) links a throwaway VNET jail with the same code a cell uses, at epair index 100, and measures each direction through the load balancer path and through the internet. Build it for the host and run it there as root; each case is `up:down` in Mbit/s, 0 for none:

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags nethost -o agent.test ./internal/agent   # GOARCH=arm64 for an arm64 host
NETTEST_HOST=1 NETTEST_CASES=0:0,20:50,50:50 ./agent.test -test.run '^TestNetCapsOnHost$' -test.v
```

It removes its jail, anchor, pipes and interface after each case. Index 100 must be free on the runner.

## Checking socket logging on a host

`internal/agent/loghost_test.go` (build tag `loghost`) verifies nullfs visibility of `/var/run/log`, combined stdout and stderr through `daemon -S`, that `daemon -f` lets the jail's startup output reach EOF at once (otherwise `jail -c` never returns to the runner), listener replacement without restarting the workload, and the absence of `service.log` and `console.log`. Give it a throwaway writable clone of a ready runtime root; the test mounts over that clone's `/var/run` and removes its jail and mount afterward.

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags loghost -o agent.test ./internal/agent
ANGEL_LOGHOST_ROOT=/path/to/throwaway-runtime-root ./agent.test -test.run '^TestFreeBSDDaemonSyslogReconnect$' -test.v
```

## Checking resource hiding on a host

`internal/agent/kmodhost_test.go` creates temporary cell-shaped, build-shaped and unrelated jails. It verifies that CPU identity, topology and time counters remain readable, protected load and memory sysctls are unavailable only in AngelCloud workloads, harmless page-size information remains available, and the policy's denied counter advances. Its disk test additionally needs a throwaway writable clone of a runtime root; it verifies that only a volume mounted below `/srv` is visible:

```sh
GOOS=freebsd GOARCH=amd64 go test -c -tags kmodhost -o agent.test ./internal/agent
sudo ANGEL_KMODHOST=1 ./agent.test -test.run '^TestResourceHidingOnHost$' -test.v
sudo ANGEL_KMODHOST=1 ANGEL_KMODHOST_ROOT=/path/to/throwaway-runtime-clone \
  ./agent.test -test.run '^TestDiskVisibilityOnHost$' -test.v
```

Use `GOARCH=arm64` on an arm64 runner. The test removes every jail it creates.

### Direct S3 listener

Set `acr_storage_endpoint` in the host's `host.yaml`, for example
`10.67.67.1:7444`. It must bind the runner's registered private address; empty
(the default) disables it. The listener registers `runners.grpc_endpoint` and
its process instance with the backend. It stays unavailable until ordinary
volume state and an acknowledged, leased authorization snapshot are applied.
Only authenticated kproxy requests reach storage, with SigV4 verified locally.

Plain HTTP gRPC is the default on the private/WireGuard network. Optional
`https://IP:port` requires `acr_storage_cert` and `acr_storage_key` with a valid
IP SAN and a chain trusted by kproxy. Do not expose the port publicly. No PF
reload is required where the VPN interface already permits private traffic.
The playbook installs a prebuilt binary; build elsewhere.

For routine binary/configuration updates, run
`ansible-playbook ansible.yaml --tags application`. This applies the prebuilt
runner and host settings without running kernel-module builds, package installs,
network setup or PF changes. Run the full playbook only for host provisioning.

Every build jail mounts its service family's persistent cache at
`/var/cache/angel`. Use the platform setting `runner.build_cache_envs` to point
build tools at the cache.
