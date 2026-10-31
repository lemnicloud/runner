# angelcloud runner

Agent on each FreeBSD host: builds runtimes (defined in the backend's `runtimes` collection) into ZFS templates, checks out services from git into ZFS datasets, and reconciles desired state from the backend into cells, one jail each (ZFS clones, VNET, rctl, pf, network bridges, private DNS). Also injects environment variables and captures logs.

Design docs live in the `docs` repository.

## Host setup

An admin prepares each host once; after that the runner manages everything per cell. The files referenced here are in [`etc/`](etc). Requires FreeBSD 15 with ZFS.

### 1. Kernel and sysctls

```sh
echo 'kern.racct.enable=1' >> /boot/loader.conf     # rctl (needs a reboot)
cat >> /etc/sysctl.conf.local <<'EOF'
security.bsd.see_other_uids=0
security.bsd.unprivileged_read_msgbuf=0
kern.coredump=0
vfs.zfs.arc.max=536870912
EOF
```

Size `vfs.zfs.arc.max` for the host, and count it in the pool's reserved memory: cell memory caps never overcommit RAM.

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
install -d -m 0700 /var/run/angel /var/log/angel /var/db/angel/jails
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

## Who changes the firewall

| | Changes | When |
|---|---|---|
| `/etc/pf.conf` | The admin, once | At host setup. The backend never touches pf, and the runner never edits this file. |
| `angel/<jail>` anchors | The runner | When a cell starts: allow its egress, and let the edge reach its web port. Flushed when the cell stops. |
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
