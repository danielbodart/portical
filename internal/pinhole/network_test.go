package pinhole

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// proc is /proc/net as a host with these lines would have it.
func proc(addresses, routes string) fstest.MapFS {
	return fstest.MapFS{
		"proc/net/if_inet6":   {Data: []byte(addresses)},
		"proc/net/ipv6_route": {Data: []byte(routes)},
	}
}

const (
	// 2001:db8::5 and 2001:db8::d7a, as SLAAC and DHCPv6 give them.
	slaac = "20010db8000000000000000000000005 02 40 00 00     eth0\n"
	dhcp  = "20010db8000000000000000000000d7a 02 80 00 00     eth0\n"

	defaultRoute = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 " +
		"fe800000000000000000000000000001 00000064 00000019 00000000 08000003     eth0\n"
	vpnRoute = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 " +
		"fe800000000000000000000000000099 00000001 00000019 00000000 08000003     tun0\n"
	// What the kernel itself adds, which goes nowhere.
	noRoute = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 " +
		"00000000000000000000000000000000 ffffffff 00000001 00000000 00200200       lo\n"
)

func addrs(texts ...string) []netip.Addr {
	var found []netip.Addr
	for _, text := range texts {
		found = append(found, netip.MustParseAddr(text))
	}
	return found
}

func local(files fstest.MapFS) Local {
	return Local{Files: files, Interface: func(netip.Addr) string { return "eth0" }}
}

func TestStableAddressesAreThePublicOnesThatWillStay(t *testing.T) {
	for _, c := range []struct {
		name, line string
		want       []netip.Addr
	}{
		{"slaac", slaac, addrs("2001:db8::5")},
		{"dhcp, a /128", dhcp, addrs("2001:db8::d7a")},
		{"permanent", "20010db8000000000000000000000005 02 40 00 80     eth0\n", addrs("2001:db8::5")},
		{"temporary", "20010db8000000000000000000000005 02 40 00 01     eth0\n", nil},
		{"failed duplicate detection", "20010db8000000000000000000000005 02 40 00 88     eth0\n", nil},
		{"deprecated", "20010db8000000000000000000000005 02 40 00 20     eth0\n", nil},
		{"tentative", "20010db8000000000000000000000005 02 40 00 40     eth0\n", nil},
		{"private", "fde1e7fdc99d00000000000000000d7a 02 80 00 00     eth0\n", nil},
		{"link-local", "fe800000000000009cc1c2fffe9707b4 02 40 20 80     eth0\n", nil},
		{"another interface's", "20010db8000000000000000000000005 03 40 00 00     tun0\n", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := local(proc(c.line, defaultRoute)).Addresses("192.168.1.5")
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, %v", got, err)
			}
		})
	}
}

func TestNoIPv6AtAllIsNoAddressesRatherThanAFailure(t *testing.T) {
	if got, err := local(fstest.MapFS{}).Addresses("192.168.1.5"); got != nil || err != nil {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestAnUnreadableLineIsAFailure(t *testing.T) {
	_, err := local(proc("nonsense\n", "")).Addresses("192.168.1.5")
	if err == nil || !strings.Contains(err.Error(), "cannot read /proc/net/if_inet6 line 'nonsense'") {
		t.Errorf("got %v", err)
	}
}

func TestRoutersAreTheDefaultRoutesNextHopsBestFirst(t *testing.T) {
	worse := strings.Replace(strings.Replace(defaultRoute, "00000064", "00000400", 1), "0001 ", "0002 ", 1)
	got, err := routers(proc("", noRoute+worse+defaultRoute))
	if err != nil || len(got) != 2 || got[0].String() != "fe80::1%eth0" || got[1].String() != "fe80::2%eth0" {
		t.Errorf("got %v, %v", got, err)
	}
}

// A VPN's default route is often the best one, and its far end is no gateway
// of ours.
func TestOnlyTheInterfaceFacingTheGatewayCounts(t *testing.T) {
	files := proc(slaac, vpnRoute+defaultRoute)
	found, err := local(files).look("192.168.1.5")
	if err != nil || len(found.routers) != 1 || found.routers[0].String() != "fe80::1%eth0" {
		t.Errorf("got %+v, %v", found, err)
	}

	unknown := Local{Files: files, Interface: func(netip.Addr) string { return "" }}
	found, err = unknown.look("192.168.1.5")
	if err != nil || !reflect.DeepEqual(found.devices, []string{"tun0", "eth0"}) {
		t.Errorf("got %+v, %v", found, err)
	}
}
