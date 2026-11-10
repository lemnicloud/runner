/*-
 * mac_angelcloud - hide host resource information from AngelCloud workloads.
 *
 * AngelCloud cell jails are named c<id>g<generation>; build jails are named
 * b<id>.  Reads of host load, dynamic CPU telemetry, memory, ZFS ARC and swap
 * sysctls from those jails fail with EPERM.  CPU identity, capacity, topology
 * and time counters remain available.  The host and unrelated jails are
 * unaffected.
 */

#include <sys/param.h>
#include <sys/systm.h>
#include <sys/kernel.h>
#include <sys/module.h>
#include <sys/jail.h>
#include <sys/mount.h>
#include <sys/proc.h>
#include <sys/sysctl.h>
#include <sys/ucred.h>

#include <security/mac/mac_policy.h>

#define ANGELCLOUD_POLICY_VERSION "5"

static SYSCTL_NODE(_security_mac, OID_AUTO, angelcloud,
    CTLFLAG_RD | CTLFLAG_MPSAFE, 0, "AngelCloud resource filter");

static char angelcloud_version[] = ANGELCLOUD_POLICY_VERSION;
SYSCTL_STRING(_security_mac_angelcloud, OID_AUTO, version, CTLFLAG_RD,
    angelcloud_version, sizeof(angelcloud_version), "Policy version");

static u_long angelcloud_denied;
SYSCTL_ULONG(_security_mac_angelcloud, OID_AUTO, denied, CTLFLAG_RD,
    &angelcloud_denied, 0, "Number of refused sysctl accesses");

/* A trailing dot denies a whole subtree; all other entries match exactly. */
static const char *const angelcloud_deny[] = {
	/* Host load. CPU time counters remain available for runtime APIs. */
	"vm.loadavg",
	"vm.vmtotal",
	/* Physical memory capacity and use. */
	"hw.physmem",
	"hw.realmem",
	"hw.usermem",
	"vm.stats.",
	"vm.domain.",
	"vm.phys_free",
	"vm.phys_segs",
	"vm.kmem_size",
	"vm.kmem_size_max",
	"vm.kmem_map_size",
	"vm.kmem_map_free",
	"vfs.bufspace",
	"vfs.bufspacethresh",
	/* ZFS ARC statistics expose host memory pressure and capacity. */
	"kstat.zfs.misc.arcstats.",
	"vfs.zfs.arc.",
	"vfs.zfs.arc_max",
	"vfs.zfs.arc_min",
	"vfs.zfs.arc_free_target",
	"vfs.zfs.arc_no_grow_shift",
	/* Swap capacity and use. */
	"vm.swap_info",
	"vm.swap_total",
	"vm.swap_reserved",
	"vm.swap_maxpages",
	"vm.swap_objects",
	"vm.swap_fragmentation",
	"vm.nswapdev",
};

/* Dynamic per-CPU telemetry; static dev.cpu information remains readable. */
static const char *const angelcloud_cpu_metric_suffix[] = {
	".cx_usage",
	".cx_usage_counters",
	".freq",
	".temperature",
};

/* Runtime libraries need the page size, which is not host resource capacity. */
static const char *const angelcloud_allow[] = {
	"vm.stats.vm.v_page_size",
};

static bool
angelcloud_jail_name(const char *name)
{
	const char *generation, *p;

	if (name[0] == 'b') {
		if (name[1] == '\0')
			return (false);
		for (p = name + 1; *p != '\0'; p++)
			if (!((*p >= 'a' && *p <= 'z') ||
			    (*p >= '0' && *p <= '9')))
				return (false);
		return (true);
	}
	if (name[0] != 'c' || name[1] == '\0')
		return (false);
	generation = strrchr(name + 1, 'g');
	if (generation == NULL || generation == name + 1)
		return (false);
	for (p = name + 1; p < generation; p++)
		if (!((*p >= 'a' && *p <= 'z') || (*p >= '0' && *p <= '9')))
			return (false);
	p = generation + 1;
	if (*p < '1' || *p > '9')
		return (false);
	for (; *p != '\0'; p++)
		if (*p < '0' || *p > '9')
			return (false);
	return (true);
}

static bool
angelcloud_name_denied(const char *name)
{
	size_t i, len, namelen;

	for (i = 0; i < nitems(angelcloud_allow); i++)
		if (strcmp(name, angelcloud_allow[i]) == 0)
			return (false);
	for (i = 0; i < nitems(angelcloud_deny); i++) {
		len = strlen(angelcloud_deny[i]);
		if (angelcloud_deny[i][len - 1] == '.') {
			if (strncmp(name, angelcloud_deny[i], len) == 0)
				return (true);
		} else if (strcmp(name, angelcloud_deny[i]) == 0)
			return (true);
	}
	if (strncmp(name, "dev.cpu.", sizeof("dev.cpu.") - 1) != 0)
		return (false);
	namelen = strlen(name);
	for (i = 0; i < nitems(angelcloud_cpu_metric_suffix); i++) {
		len = strlen(angelcloud_cpu_metric_suffix[i]);
		if (namelen >= len &&
		    strcmp(name + namelen - len,
		    angelcloud_cpu_metric_suffix[i]) == 0)
			return (true);
	}
	return (false);
}

static void
angelcloud_oid_fullname(struct sysctl_oid *oidp, char *buf, size_t len)
{
	struct sysctl_oid *chain[CTL_MAXNAME];
	struct sysctl_oid *o;
	int n;

	n = 0;
	for (o = oidp; o != NULL && n < CTL_MAXNAME; o = SYSCTL_PARENT(o))
		chain[n++] = o;
	buf[0] = '\0';
	while (n-- > 0) {
		if (buf[0] != '\0')
			strlcat(buf, ".", len);
		strlcat(buf, chain[n]->oid_name, len);
	}
}

static int
angelcloud_system_check_sysctl(struct ucred *cred, struct sysctl_oid *oidp,
    void *arg1 __unused, int arg2 __unused, struct sysctl_req *req __unused)
{
	char name[256];

	if (!jailed(cred) || !angelcloud_jail_name(cred->cr_prison->pr_name))
		return (0);
	angelcloud_oid_fullname(oidp, name, sizeof(name));
	if (!angelcloud_name_denied(name))
		return (0);
	atomic_add_long(&angelcloud_denied, 1);
	return (EPERM);
}

/*
 * With enforce_statfs=1 FreeBSD considers every mount below the jail root
 * visible.  AngelCloud mounts the release at /srv, private runtime state at
 * /var/run, scratch at /tmp and /var/tmp, and customer volumes strictly below
 * /srv.  Expose scratch and customer volumes.  getfsstat(2) omits every
 * rejected mount and direct statfs(2) calls on the root or release fail
 * with EPERM.
 */
static int
angelcloud_mount_check_stat(struct ucred *cred, struct mount *mp,
    struct label *mplabel __unused)
{
	const char *mountpoint, *root, *suffix;
	size_t rootlen;

	if (!jailed(cred) || !angelcloud_jail_name(cred->cr_prison->pr_name))
		return (0);
	root = cred->cr_prison->pr_path;
	mountpoint = mp->mnt_stat.f_mntonname;
	rootlen = strlen(root);
	if (rootlen > 1 && strncmp(mountpoint, root, rootlen) == 0) {
		suffix = mountpoint + rootlen;
		if (strcmp(suffix, "/tmp") == 0 || strcmp(suffix, "/var/tmp") == 0)
			return (0);
		if (strncmp(suffix, "/srv/", sizeof("/srv/") - 1) == 0 &&
		    suffix[sizeof("/srv/") - 1] != '\0')
			return (0);
	}
	return (EPERM);
}

static struct mac_policy_ops angelcloud_ops = {
	.mpo_mount_check_stat = angelcloud_mount_check_stat,
	.mpo_system_check_sysctl = angelcloud_system_check_sysctl,
};

/* Deliberately not UNLOADOK: running workloads must never lose the filter. */
MAC_POLICY_SET(&angelcloud_ops, mac_angelcloud,
    "AngelCloud resource information filter", 0, NULL);

