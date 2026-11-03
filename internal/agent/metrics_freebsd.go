//go:build freebsd

package agent

import (
	"bytes"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// jailUsage is `rctl -u jail:<jail>` without the command: the rctl_get_racct system call.
// pcpu is in percent of one core, memoryuse in bytes, readbps and writebps in bytes per second.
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

// interfaceBytes is `netstat -ib` without the command: the kernel's interface list
// (NET_RT_IFLIST), keyed by interface name. Only this host's interfaces are listed, so a
// cell's epair shows up by its host side.
func interfaceBytes() (map[string]ifaceBytes, error) {
	rib, err := syscall.RouteRIB(syscall.NET_RT_IFLIST, 0)
	if err != nil {
		return nil, err
	}
	msgs, err := syscall.ParseRoutingMessage(rib)
	if err != nil {
		return nil, err
	}
	counters := map[string]ifaceBytes{}
	for _, m := range msgs {
		im, ok := m.(*syscall.InterfaceMessage)
		if !ok {
			continue
		}
		sas, err := syscall.ParseRoutingSockaddr(im)
		if err != nil || len(sas) <= syscall.RTAX_IFP {
			continue
		}
		dl, ok := sas[syscall.RTAX_IFP].(*syscall.SockaddrDatalink)
		if !ok || int(dl.Nlen) > len(dl.Data) {
			continue
		}
		name := make([]byte, dl.Nlen)
		for i := range name {
			name[i] = byte(dl.Data[i])
		}
		counters[string(name)] = ifaceBytes{in: uint64(im.Header.Data.Ibytes), out: uint64(im.Header.Data.Obytes)}
	}
	return counters, nil
}
