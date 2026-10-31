# Jail spike

Shell scripts that do by hand what the runner will do in Go: prepare a FreeBSD host, build the `node` template with pkgbase, build a sample app in a build jail, and run it as VNET instances with pf and rctl. They exist to validate the design in the `docs` repository (`architecture.md`) before writing the driver. Last run on FreeBSD 15.1-RELEASE arm64.

Run on a FreeBSD 15 host as root, in order:

| Script | Does |
|---|---|
| `01-host-setup.sh` | loader/sysctl/rc.conf, pf, devfs ruleset, tmpfs, ZFS datasets, DNS for jails on `100.96.0.53`. Set `DEV_VM=1` behind the macOS NAT resolver. Reboot afterwards. |
| `02-template.sh` | Builds `zroot/angelcloud/templates/node@1` from `FreeBSD-set-minimal-jail`, `FreeBSD-libexecinfo`, `node24`, `npm-node24` |
| `03-build.sh <release> <app.tar>` | Clones the template, unpacks the app, runs `npm install` in a build jail, snapshots `@built` |
| `[ENTRYPOINT=...] 04-instance.sh <instance> <n> <release> [memory-MB] [cpu-percent]` | Clones the release and starts a VNET jail on the routed /31 `100.96.1.(2n)/31` |
| `05-stop.sh <instance>` | Stops and destroys an instance |
| `06-checks.sh` | Networking, anti-spoofing, ordering and memory checks against `i1` (n=11) and `i2` (n=12) |

`sample-app/` is a minimal Express service that reads `/run/angel/config.json` and reloads it on SIGHUP. Pack it with `tar --no-xattrs --no-mac-metadata` on macOS, or FreeBSD's tar fails on Apple extended attributes.

## Findings

All recorded in `architecture.md`; in short:

- **Bridged jails defeat per-jail pf rules** for anything the host routes. Jails now use routed /31 epairs, with `urpf-failed` for anti-spoofing.
- **Tables in the main pf ruleset are invisible inside anchors.** Shared policy (private ranges, DNS) lives in the main ruleset.
- **`swapuse` can't cap Node's memory:** V8 reserves ~800 MB of address space per process. `memoryuse:sigkill` works as a hard cap without touching swap.
- **`npm run start` keeps npm resident** (~100 MB). The runner resolves npm script entrypoints to their command.
- **The minimal jail set lacks `libexecinfo`** that `node24` needs, and jails need baked-in ldconfig hints.
- **Removed VNET jails linger as "dying"** for about a minute, keeping their dataset busy.
- **SIGHUP for config reload must go to the child PID**, not `daemon(8)`.
- **Dev VM only:** the macOS NAT resolver breaks unbound's DNSSEC validation, and its IPv6 link-local forwarder is unreachable. `DEV_VM=1` handles both.
