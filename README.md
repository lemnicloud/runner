# angelcloud runner

Agent on each FreeBSD host: builds runtimes (defined in the backend's `runtimes` collection) into ZFS templates, checks out services from git into ZFS datasets and runs their build scripts in throwaway build jails, and reconciles desired state from the backend into cells, one jail each (ZFS clones, VNET, rctl limits including disk throttles, dummynet bandwidth caps, pf, network bridges, private DNS). It also creates, resizes, mounts and destroys volumes, injects environment variables, captures logs, and destroys runtime templates the backend retires.

Design docs live in the `docs` repository.

## Host setup

An admin prepares each host once; after that the runner manages everything per cell. The files referenced here are in [`etc/`](etc). Requires FreeBSD 15 with ZFS.

On a host managed with per-service Ansible playbooks under `/data/srv/apps`, use [`deploy/angelcloud-runner.service/`](deploy/angelcloud-runner.service/ansible.yaml) instead of the steps below. Copy the folder there, add the binary to `bin/` and the pool's join token to `join-token` (`0600`), and run its `ansible.yaml`. It sets up the devfs ruleset, the `/var/run/angel` tmpfs, `lo1`, the `unbound` package as the cells' resolver (the host's own DNS is untouched), the ZFS dataset (mounted in the folder), the pf blocks (checked with `pfctl -n` but not loaded: reloading pf also resets tables defined in `pf.conf`, so you pick the moment), and the `angelcloud_runner` service. It also writes `dummynet_load="YES"` to `/boot/loader.conf` and loads dummynet immediately, so per-cell network caps survive a reboot without one now. Runner process logs go to `/data/log/angelcloud/`; service logs go directly from in-memory Unix sockets to VictoriaLogs.

### Settings in `runner.json`

| Key | Default | |
|---|---|---|
| `backend_url`, `name`, `join_token` | | Required; the join token is only used for the first registration |
| `credentials_file`, `state_file` | `/var/db/angelcloud/runner.cred`, `.state` | |
| `zfs_prefix` | `zroot/angelcloud` | |
| `private_address` | | |
| `dns_conf_file`, `dns_control` | `/var/unbound/conf.d/angel-networks.conf`, `local-unbound-control` | Networks' private DNS: the file the runner writes, and the command it runs with `reload` |
| `cell_log_dir` | `/var/log/angel` | Deprecated migration input. Legacy cell directories are deleted after restart; new cells never create or mount this path |
| `jail_conf_dir` | `/var/db/angel/jails` | Generated `jail.conf`, fstab and rctl files per cell. Set it before the first cell starts: stopping a cell reads its config from here |
| `metrics_listen` | (off) | Address of the Prometheus exporter, for example `127.0.0.1:9101`. Serves `GET /metrics` (see below) |

Cell environment files always live on the `/var/run/angel` tmpfs: they hold secrets.

### 1. Kernel and sysctls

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

### 3. Cell DNS resolver

```sh
service local_unbound setup
install -m 0644 etc/unbound-angel.conf /var/unbound/conf.d/angel.conf
```

On a VM behind a resolver that breaks DNSSEC (the macOS NAT resolver, for example), add `module-config: "iterator"` to that file.

### 4. Storage and directories

```sh
zfs create -o compression=zstd -o atime=off -o setuid=off zroot/angelcloud
echo 'tmpfs	/var/run/angel	tmpfs	rw,mode=0700	0	0' >> /etc/fstab   # cell env files (secrets) never touch ZFS
install -d -m 0700 /var/run/angel /var/db/angel/jails
```

The runner creates the datasets under `zroot/angelcloud` (`templates`, `repos`, `jails`, `volumes`) as it needs them. A different prefix goes in `zfs_prefix`.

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

For a manual upgrade from file-based service logs, leave `cell_log_dir` set for this release so the runner can remove each cell's legacy directory. Wait for `<state_file>.log-capture-v1`; the runner writes that marker after every running legacy cell is healthy on socket capture. It restarts running legacy cells one at a time. A restarted cell that never turns healthy holds back only the other running legacy cells, which keep running on file logs. New cells, and cells whose jail died (after a host reboot, for example), still start. Then remove the old managed directory (with the default setting, `rm -rf /var/log/angel`). Service log retention is configured in VictoriaLogs.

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
pass in on $ext_if proto tcp to port { 80, 443 }   # only on hosts that also run Caddy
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
| `angelcloud_service_repo_read_bytes_total` | counter | ZFS kstat `nread` of the checkout at `/srv`, shared by the service's cells |

Volumes, labeled `namespace_id`, `service_id` (the service it's attached to, `(none)` when detached), `volume_id`:

| Series | Type | Source |
|---|---|---|
| `angelcloud_volume_used_bytes` | gauge | `zfs used` |
| `angelcloud_volume_quota_bytes` | gauge | `zfs refquota` (the volume's size) |

Service logging:

| Series | Type | Source |
|---|---|---|
| `angelcloud_log_queue_entries`, `angelcloud_log_queue_bytes` | gauge | Entries and bytes waiting in the in-memory VictoriaLogs queue |
| `angelcloud_log_entries_dropped_total` | counter | Entries dropped because the queue was full or logging was disabled, labeled by `reason` |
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
