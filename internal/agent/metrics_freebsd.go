//go:build freebsd

package agent

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// jailUsage is `rctl -u jail:<jail>` without the command: the rctl_get_racct system call.
// pcpu is in percent of one core, memoryuse in bytes.
func jailUsage(jail string) (map[string]int64, error) {
	filter := []byte("jail:" + jail + "\x00")
	buf := make([]byte, 4096)
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_RCTL_GET_RACCT,
			uintptr(unsafe.Pointer(&filter[0])), uintptr(len(filter)),
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
		if errno == syscall.ERANGE {
			buf = make([]byte, 4*len(buf))
			continue
		}
		if errno != 0 {
			return nil, errno
		}
		break
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		buf = buf[:i]
	}
	usage := map[string]int64{}
	for _, kv := range strings.Split(string(buf), ",") {
		k, v, _ := strings.Cut(kv, "=")
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			usage[k] = n
		}
	}
	return usage, nil
}

// sysSysctlbyname is __sysctlbyname(2), FreeBSD 12.2 and later. Go's syscall package doesn't
// list it, and its Sysctl drops a trailing zero byte, which breaks 64-bit numbers.
const sysSysctlbyname = 570

// sysctlUint64 reads a 64-bit sysctl, such as a ZFS kstat counter, in one system call.
func sysctlUint64(name string) (uint64, error) {
	b := []byte(name)
	var v uint64
	n := uintptr(8)
	_, _, errno := syscall.Syscall6(sysSysctlbyname, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)),
		uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&n)), 0, 0)
	if errno != 0 {
		return 0, errno
	}
	if n != 8 {
		return 0, fmt.Errorf("sysctl %s: %d bytes, want 8", name, n)
	}
	return v, nil
}

// Offsets in an RTM_IFINFO message (if_msghdr, then struct if_data, then the interface's
// sockaddr_dl). Read by hand: Go's syscall types still have the if_data layout from before
// FreeBSD 11 (8-bit datalen, 64-bit mtu), so their byte counters read the wrong fields.
const (
	ifmAddrs   = 4  // int ifm_addrs
	ifmData    = 16 // struct if_data ifm_data
	ifiDatalen = 6  // uint16_t ifi_datalen: sizeof(struct if_data)
	ifiIbytes  = 64 // uint64_t ifi_ibytes
	ifiObytes  = 72 // uint64_t ifi_obytes
	sdlNlen    = 5  // u_char sdl_nlen
	sdlData    = 8  // char sdl_data[]: the name comes first
	minIfinfo  = ifmData + ifiObytes + 8
)

// interfaceBytes is `netstat -ib` without the command: the kernel's interface list
// (NET_RT_IFLIST), keyed by interface name. Only this host's interfaces are listed, so a
// cell's epair shows up by its host side.
func interfaceBytes() (map[string]ifaceBytes, error) {
	rib, err := syscall.RouteRIB(syscall.NET_RT_IFLIST, 0)
	if err != nil {
		return nil, err
	}
	ne := binary.NativeEndian
	counters := map[string]ifaceBytes{}
	for len(rib) >= 4 {
		n := int(ne.Uint16(rib))
		if n < 4 || n > len(rib) {
			return nil, fmt.Errorf("interface list: bad message length %d", n)
		}
		m := rib[:n]
		rib = rib[n:]
		if m[2] != syscall.RTM_VERSION || m[3] != syscall.RTM_IFINFO || n < minIfinfo || ne.Uint32(m[ifmAddrs:])&syscall.RTA_IFP == 0 {
			continue
		}
		datalen := int(ne.Uint16(m[ifmData+ifiDatalen:]))
		if datalen < ifiObytes+8 || ifmData+datalen+sdlData > n {
			continue
		}
		dl := m[ifmData+datalen:]
		if nlen := int(dl[sdlNlen]); sdlData+nlen <= len(dl) {
			counters[string(dl[sdlData:sdlData+nlen])] = ifaceBytes{
				in:  ne.Uint64(m[ifmData+ifiIbytes:]),
				out: ne.Uint64(m[ifmData+ifiObytes:]),
			}
		}
	}
	return counters, nil
}
