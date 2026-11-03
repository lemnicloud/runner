//go:build !freebsd

package agent

import "errors"

var errNotFreeBSD = errors.New("only available on FreeBSD")

func jailUsage(string) (map[string]int64, error) { return nil, errNotFreeBSD }

func interfaceBytes() (map[string]ifaceBytes, error) { return nil, errNotFreeBSD }

func sysctlUint64(string) (uint64, error) { return 0, errNotFreeBSD }
