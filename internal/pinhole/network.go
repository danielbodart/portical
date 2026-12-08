package pinhole

import (
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// The flags /proc/net/if_inet6 gives an address, from linux/if_addr.h.
const (
	temporary  = 0x01
	dadFailed  = 0x08
	deprecated = 0x20
	tentative  = 0x40
)

// RTF_GATEWAY, from linux/route.h: the route has a next hop.
const viaGateway = 0x0002

// public is the global unicast addresses: what the internet can reach. Not
// netip's IsGlobalUnicast, which counts private fc00::/7 addresses too.
var public = netip.MustParsePrefix("2000::/3")

// Public is whether the internet could reach an address over IPv6.
func Public(address netip.Addr) bool { return public.Contains(address) }

type address struct {
	netip.Addr
	device string
	flags  uint64
}

// stable is whether an address is one to open a pinhole on: public, usable,
// and not a privacy address, which the kernel replaces every day and nothing
// in DNS names.
func (a address) stable() bool {
	return Public(a.Addr) && a.flags&(temporary|dadFailed|deprecated|tentative) == 0
}

// addresses is every IPv6 address in this network, from /proc/net/if_inet6,
// in address order. A kernel without IPv6 has no such file, and no addresses.
func addresses(files fs.FS) ([]address, error) {
	lines, err := fields(files, "proc/net/if_inet6", 6)
	if err != nil {
		return nil, err
	}
	var found []address
	for _, line := range lines {
		parsed, err := hexAddress(line[0])
		if err != nil {
			return nil, err
		}
		flags, err := strconv.ParseUint(line[4], 16, 32)
		if err != nil {
			return nil, err
		}
		found = append(found, address{Addr: parsed, device: line[5], flags: flags})
	}
	slices.SortFunc(found, func(a, b address) int { return a.Compare(b.Addr) })
	return found, nil
}

type router struct {
	netip.Addr
	device string
	metric uint64
}

// routers is the next hop of every IPv6 default route, best first, from
// /proc/net/ipv6_route. A link-local one carries its device as its zone.
func routers(files fs.FS) ([]router, error) {
	lines, err := fields(files, "proc/net/ipv6_route", 10)
	if err != nil {
		return nil, err
	}
	var found []router
	for _, line := range lines {
		flags, err := strconv.ParseUint(line[8], 16, 32)
		if err != nil {
			return nil, err
		}
		if strings.Trim(line[0], "0") != "" || line[1] != "00" || flags&viaGateway == 0 {
			continue
		}
		hop, err := hexAddress(line[4])
		if err != nil {
			return nil, err
		}
		metric, err := strconv.ParseUint(line[5], 16, 32)
		if err != nil {
			return nil, err
		}
		if hop.IsLinkLocalUnicast() {
			hop = hop.WithZone(line[9])
		}
		found = append(found, router{Addr: hop, device: line[9], metric: metric})
	}
	slices.SortStableFunc(found, func(a, b router) int { return cmp.Compare(a.metric, b.metric) })
	return found, nil
}

// fields is a /proc file's lines, split, each with at least want of them.
func fields(files fs.FS, name string, want int) ([][]string, error) {
	data, err := fs.ReadFile(files, name)
	// No IPv6 in this kernel, or it is turned off.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lines [][]string
	for line := range strings.Lines(string(data)) {
		split := strings.Fields(line)
		if len(split) == 0 {
			continue
		}
		if len(split) < want {
			return nil, fmt.Errorf("cannot read /%s line '%s'", name, strings.TrimSpace(line))
		}
		lines = append(lines, split)
	}
	return lines, nil
}

func hexAddress(text string) (netip.Addr, error) {
	data, err := hex.DecodeString(text)
	if err != nil {
		return netip.Addr{}, err
	}
	parsed, ok := netip.AddrFromSlice(data)
	if !ok || !parsed.Is6() {
		return netip.Addr{}, fmt.Errorf("'%s' is not an IPv6 address", text)
	}
	return parsed, nil
}

// InterfaceOf is the name of the interface that has this address, or "".
func InterfaceOf(wanted netip.Addr) string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, device := range interfaces {
		held, err := device.Addrs()
		if err != nil {
			continue
		}
		for _, one := range held {
			if prefix, err := netip.ParsePrefix(one.String()); err == nil && prefix.Addr().Unmap() == wanted.Unmap() {
				return device.Name
			}
		}
	}
	return ""
}
