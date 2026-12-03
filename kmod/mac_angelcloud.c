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

#ifdef ANGELCLOUD_RESOURCE_VIEW
#include <sys/cpuset.h>
#include <sys/limits.h>
#include <sys/resource.h>
#include <sys/rctl.h>
#include <sys/sbuf.h>
#define ANGELCLOUD_POLICY_VERSION "5-resource-view"
#else
#define ANGELCLOUD_POLICY_VERSION "5"
#endif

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

#ifdef ANGELCLOUD_RESOURCE_VIEW
enum angelcloud_metric {
	AC_CPU_COUNT,
	AC_CPU_MAXID,
	AC_CPU_SLOTS,
	AC_CPU_SMP,
	AC_CPU_TIME,
	AC_CPU_TIMES,
	AC_CPU_TOPOLOGY,
	AC_LOAD,
	AC_MEMORY_BYTES,
	AC_TOTAL_PAGES_LONG,
	AC_TOTAL_PAGES,
	AC_FREE_PAGES,
	AC_USED_PAGES,
	AC_EMPTY_PAGES,
	AC_ZERO_INT,
	AC_ZERO_LONG,
	AC_ZERO_U64,
	AC_SWAP_DEVICE,
};

static const struct {
	const char *name;
	enum angelcloud_metric metric;
	int type;
} angelcloud_metrics[] = {
	{ "hw.ncpu", AC_CPU_COUNT, CTLTYPE_INT },
	{ "kern.smp.cpus", AC_CPU_COUNT, CTLTYPE_INT },
	{ "kern.smp.maxid", AC_CPU_MAXID, CTLTYPE_INT },
	{ "kern.smp.maxcpus", AC_CPU_SLOTS, CTLTYPE_INT },
	{ "kern.smp.active", AC_CPU_SMP, CTLTYPE_INT },
	{ "kern.cp_time", AC_CPU_TIME, CTLTYPE_LONG },
	{ "kern.cp_times", AC_CPU_TIMES, CTLTYPE_LONG },
	{ "kern.sched.topology_spec", AC_CPU_TOPOLOGY, CTLTYPE_STRING },
	{ "vm.loadavg", AC_LOAD, CTLTYPE_STRUCT },
	{ "hw.physmem", AC_MEMORY_BYTES, CTLTYPE_ULONG },
	{ "hw.realmem", AC_MEMORY_BYTES, CTLTYPE_ULONG },
	{ "hw.usermem", AC_MEMORY_BYTES, CTLTYPE_ULONG },
	{ "hw.availpages", AC_TOTAL_PAGES_LONG, CTLTYPE_LONG },
	{ "vm.stats.vm.v_page_count", AC_TOTAL_PAGES, CTLTYPE_UINT },
	{ "vm.stats.vm.v_free_count", AC_FREE_PAGES, CTLTYPE_U32 },
	{ "vm.stats.vm.v_active_count", AC_USED_PAGES, CTLTYPE_U32 },
	{ "vm.stats.vm.v_inactive_count", AC_EMPTY_PAGES, CTLTYPE_U32 },
	{ "vm.stats.vm.v_laundry_count", AC_EMPTY_PAGES, CTLTYPE_U32 },
	{ "vm.stats.vm.v_wire_count", AC_EMPTY_PAGES, CTLTYPE_U32 },
	{ "vfs.bufspace", AC_ZERO_LONG, CTLTYPE_LONG },
	{ "vm.nswapdev", AC_ZERO_INT, CTLTYPE_INT },
	{ "vm.swap_total", AC_ZERO_U64, CTLTYPE_U64 },
	{ "vm.swap_reserved", AC_ZERO_U64, CTLTYPE_U64 },
	{ "vm.swap_maxpages", AC_ZERO_LONG, CTLTYPE_ULONG },
	{ "vm.swap_info", AC_SWAP_DEVICE, CTLTYPE_NODE },
	{ "vm.stats.vm.v_swappgsin", AC_ZERO_U64, CTLTYPE_U64 },
	{ "vm.stats.vm.v_swappgsout", AC_ZERO_U64, CTLTYPE_U64 },
	{ "vm.stats.vm.v_swapin", AC_ZERO_U64, CTLTYPE_U64 },
	{ "vm.stats.vm.v_swapout", AC_ZERO_U64, CTLTYPE_U64 },
};

static int
angelcloud_metric_index(const char *name)
{
	size_t i;

	for (i = 0; i < nitems(angelcloud_metrics); i++)
		if (strcmp(angelcloud_metrics[i].name, name) == 0)
			return (i);
	return (-1);
}

static int
angelcloud_topology(struct prison *pr, struct sysctl_req *req)
{
	char text[CPUSETBUFSIZ];
	cpuset_t mask;
	struct sbuf sb;
	int count, i, error;

	count = cpuset_jail_cpu_count(pr);
	CPU_ZERO(&mask);
	for (i = 0; i < count; i++)
		CPU_SET(i, &mask);
	sbuf_new_for_sysctl(&sb, NULL, 128, req);
	sbuf_printf(&sb, "<groups>\n <group level=\"1\" cache-level=\"0\">\n"
	    "  <cpu count=\"%d\" mask=\"%s\">", count,
	    cpusetobj_strprint(text, &mask));
	for (i = 0; i < count; i++)
		sbuf_printf(&sb, "%s%d", i == 0 ? "" : ", ", i);
	sbuf_cat(&sb, "</cpu>\n </group>\n</groups>\n");
	sbuf_putc(&sb, '\0');
	error = sbuf_finish(&sb);
	sbuf_delete(&sb);
	return (error);
}

static int
angelcloud_read_resource(SYSCTL_HANDLER_ARGS)
{
	struct prison *pr;
	struct loadavg load;
	uint64_t limit, used, pages;
	uint32_t page_value;
#ifdef SCTL_MASK32
	uint32_t compat[4];
#endif
	u_long long_value;
	char name[256];
	int index, count;

	pr = req->td->td_ucred->cr_prison;
	if (!angelcloud_jail_name(pr->pr_name))
		return (EOPNOTSUPP);
	angelcloud_oid_fullname(oidp, name, sizeof(name));
	index = angelcloud_metric_index(name);
	if (index < 0)
		return (EOPNOTSUPP);

	if (pr->pr_resources == NULL ||
	    (oidp->oid_kind & CTLTYPE) != angelcloud_metrics[index].type ||
	    !rctl_jail_memory(pr->pr_prison_racct, &limit, &used) ||
	    limit == 0 || limit > LONG_MAX || (limit & PAGE_MASK) != 0 ||
	    (limit >> PAGE_SHIFT) > UINT32_MAX)
		return (EPERM);

	pages = limit >> PAGE_SHIFT;
	used = MIN(used, limit) >> PAGE_SHIFT;
	switch (angelcloud_metrics[index].metric) {
	case AC_CPU_COUNT:
	case AC_CPU_SLOTS:
		count = cpuset_jail_cpu_count(pr);
		return (sysctl_handle_int(oidp, &count, 0, req));
	case AC_CPU_MAXID:
		count = cpuset_jail_cpu_count(pr) - 1;
		return (sysctl_handle_int(oidp, &count, 0, req));
	case AC_CPU_SMP:
		count = cpuset_jail_cpu_count(pr) > 1;
		return (sysctl_handle_int(oidp, &count, 0, req));
	case AC_CPU_TIME:
	case AC_CPU_TIMES:
		return (prison_resource_cputime(pr,
		    angelcloud_metrics[index].metric == AC_CPU_TIMES, req));
	case AC_CPU_TOPOLOGY:
		return (angelcloud_topology(pr, req));
	case AC_LOAD:
		prison_resource_load(pr, &load);
#ifdef SCTL_MASK32
		if (req->flags & SCTL_MASK32) {
			for (int i = 0; i < 3; i++)
				compat[i] = load.ldavg[i];
			compat[3] = load.fscale;
			return (SYSCTL_OUT(req, compat, sizeof(compat)));
		}
#endif
		return (SYSCTL_OUT(req, &load, sizeof(load)));
	case AC_MEMORY_BYTES:
		long_value = limit;
		return (sysctl_handle_long(oidp, &long_value, 0, req));
	case AC_TOTAL_PAGES_LONG:
		long_value = pages;
		return (sysctl_handle_long(oidp, &long_value, 0, req));
	case AC_TOTAL_PAGES:
		page_value = pages;
		break;
	case AC_FREE_PAGES:
		page_value = pages - used;
		break;
	case AC_USED_PAGES:
		page_value = used;
		break;
	case AC_EMPTY_PAGES:
		page_value = 0;
		break;
	case AC_ZERO_INT:
		return (sysctl_handle_int(oidp, NULL, 0, req));
	case AC_ZERO_LONG:
		return (sysctl_handle_long(oidp, NULL, 0, req));
	case AC_ZERO_U64:
		pages = 0;
		return (SYSCTL_OUT(req, &pages, sizeof(pages)));
	case AC_SWAP_DEVICE:
		return (arg2 == 1 ? ENOENT : EINVAL);
	default:
		return (EPERM);
	}
	return (SYSCTL_OUT(req, &page_value, sizeof(page_value)));
}

static void
angelcloud_resource_init(struct mac_policy_conf *conf __unused)
{
	sysctl_register_jail_read(angelcloud_read_resource);
	prison_resource_register(angelcloud_jail_name);
}
#endif

static int
angelcloud_system_check_sysctl(struct ucred *cred, struct sysctl_oid *oidp,
    void *arg1 __unused, int arg2 __unused, struct sysctl_req *req __unused)
{
	char name[256];

	if (!jailed(cred) || !angelcloud_jail_name(cred->cr_prison->pr_name))
		return (0);
	angelcloud_oid_fullname(oidp, name, sizeof(name));
#ifdef ANGELCLOUD_RESOURCE_VIEW
	if (angelcloud_metric_index(name) >= 0) {
		if (req->newptr == NULL &&
		    (oidp->oid_kind & CTLFLAG_DYN) == 0)
			return (0);
		return (EPERM);
	}
#endif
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
#ifdef ANGELCLOUD_RESOURCE_VIEW
	if (prison_resource_image_mount(cred->cr_prison, mp))
		return (0);
#endif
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
#ifdef ANGELCLOUD_RESOURCE_VIEW
	.mpo_init = angelcloud_resource_init,
#endif
	.mpo_mount_check_stat = angelcloud_mount_check_stat,
	.mpo_system_check_sysctl = angelcloud_system_check_sysctl,
};

/* Deliberately not UNLOADOK: running workloads must never lose the filter. */
MAC_POLICY_SET(&angelcloud_ops, mac_angelcloud,
    "AngelCloud resource information filter", 0, NULL);

