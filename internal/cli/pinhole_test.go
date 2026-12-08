package cli

import (
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/danielbodart/gokit/await"
	"github.com/danielbodart/gokit/environ"
	"github.com/danielbodart/portical/internal/fakes"
)

const route = "00000000000000000000000000000000 00 00000000000000000000000000000000 00 " +
	"fe800000000000000000000000000001 00000064 00000001 00000000 00000003     eth0\n"

func at(address string) string { return address + " 02 40 00 00     eth0\n" }

// withIPv6 is a world whose router opens pinholes, this host being
// 2001:db8::5 and every container 2001:db8::40.
func withIPv6(t *testing.T) *world {
	w := newWorld(t)
	w.router = fakes.NewGateway(fakes.Quirks{Pinholes: true})
	w.docker.router = w.router
	w.systemd.files = map[string]string{
		"proc/net/if_inet6":   at("20010db8000000000000000000000005"),
		"proc/net/ipv6_route": route,
	}
	w.docker.inside = fstest.MapFS{
		"proc/net/if_inet6":   {Data: []byte(at("20010db8000000000000000000000040"))},
		"proc/net/ipv6_route": {Data: []byte(route)},
	}
	return w
}

func (w *world) expectOpen(want ...string) {
	w.t.Helper()
	var got []string
	for _, p := range w.router.Pinholes() {
		got = append(got, p.Address)
	}
	if !slices.Equal(got, want) {
		w.t.Fatalf("open on %q, want %q\n%s", got, want, w.stderr)
	}
}

func pinholed() map[string]string { return map[string]string{"portical.upnp.pinhole": "8080/tcp"} }

func TestMainOpensAPinholeForAContainerOnThisHost(t *testing.T) {
	w := withIPv6(t)
	w.docker.container("web", pinholed(), "bridge", "bridge", "172.17.0.2")
	w.expectExit(w.main("-r", fakes.RootURL, "update"), 0)
	w.expectOpen("2001:db8::5")
	w.expectMapped()
	w.says("Opened pinhole 8080/tcp for web on 2001:db8::5")
	w.says("1 pinhole open")
	if len(w.docker.helperImages()) != 0 {
		t.Error("started a helper")
	}
}

func TestMainOpensAPinholeForAMacvlanContainerThroughOneHelper(t *testing.T) {
	w := withIPv6(t)
	w.docker.container("web", pinholed(), "lan", "macvlan", "192.168.1.40")
	w.expectExit(w.main("-r", fakes.RootURL, "--helper-image", "portical:test", "update"), 0)
	w.expectOpen("2001:db8::40")
	if got := w.docker.helperImages(); !slices.Equal(got, []string{"portical:test"}) {
		t.Errorf("got %q", got)
	}
}

func TestMainOpensAUnitsPinhole(t *testing.T) {
	w := withIPv6(t)
	w.systemd.unit("mc.service", "[Unit]\nX-Portical-Pinhole=25565/tcp\n")
	w.expectExit(w.main("-r", fakes.RootURL, "-s", "systemd", "update"), 0)
	w.expectOpen("2001:db8::5")
}

func TestMainReadsTheLabelAndKeyItIsGivenForPinholes(t *testing.T) {
	w := withIPv6(t)
	w.docker.container("web", pinholed(), "bridge", "bridge", "172.17.0.2")
	w.systemd.unit("mc.service", "[Unit]\nX-Portical-Pinhole=25565/tcp\n")
	w.expectExit(w.main("-r", fakes.RootURL, "-s", "systemd,docker", "--pinhole-label", "other", "--systemd-pinhole-key", "X-Other", "update"), 0)
	w.expectOpen()
}

func TestMainClosesItsPinholesOnExitWhenAsked(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		w := withIPv6(t)
		w.docker.container("web", pinholed(), "bridge", "bridge", "172.17.0.2")
		args := []string{"-r", fakes.RootURL}
		if cleanup {
			args = append(args, "--cleanup-on-exit")
		}
		code := w.start(args...)
		await.Until(t, "the daemon to watch", func() bool { return w.docker.open() == 1 })
		w.expectOpen("2001:db8::5")
		w.signals <- syscall.SIGTERM
		w.expectExit(w.exited(code), 0)
		if cleanup {
			w.expectOpen()
		} else {
			w.expectOpen("2001:db8::5")
		}
	}
}

// An upgrade must change nothing for anyone who has not asked for a pinhole.
func TestMainAsksNothingNewOfAGatewayWithoutAPinholeLabel(t *testing.T) {
	w := withIPv6(t)
	w.docker.container("nginx", nginx(), "bridge", "bridge", "172.17.0.2")
	w.expectExit(w.main("-r", fakes.RootURL, "update"), 0)
	want := []string{"GetExternalIPAddress", "GetGenericPortMappingEntry", "AddPortMapping"}
	if got := w.router.Actions(); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	w.never("inhole")
}

func TestMainStillForwardsWhenTheGatewayHasNoPinholes(t *testing.T) {
	w := newWorld(t)
	labels := nginx()
	labels["portical.upnp.pinhole"] = "8080/tcp"
	w.docker.container("nginx", labels, "bridge", "bridge", "172.17.0.2")
	w.expectExit(w.main("-r", fakes.RootURL, "update"), 0)
	if len(w.mapped()) != 1 {
		t.Errorf("got %q", w.mapped())
	}
	w.says("this gateway offers no IPv6 pinhole service")
}

func TestMainListSaysWhetherPinholesCanBeHadAndKeepsStdoutAsItWas(t *testing.T) {
	w := withIPv6(t)
	w.expectExit(w.main("-r", fakes.RootURL, "list"), 0)
	w.says("Pinholes: the gateway allows them, for 2001:db8::5. UPnP cannot list them")
	if w.stdout.String() != "" {
		t.Errorf("got %q", w.stdout)
	}
	w = newWorld(t)
	w.expectExit(w.main("-r", fakes.RootURL, "list"), 0)
	w.says("Pinholes: not available - this gateway offers no IPv6 pinhole service")
}

func TestMainRefusesAPinholeCommandWithNoJob(t *testing.T) {
	w := newWorld(t)
	w.expectExit(w.main("pinhole"), 2)
	w.says("pinhole needs a job")
}

func TestParseReadsThePinholeRoot(t *testing.T) {
	const root = "http://[2001:db8::1]:5000/rootDesc.xml"
	for _, c := range []struct {
		args []string
		env  environ.Env
	}{{[]string{"--pinhole-root", root}, nil}, {nil, environ.Env{"PORTICAL_PINHOLE_ROOT_URL": root}}} {
		if config, err := Parse(c.args, c.env); err != nil || config.PinholeRoot != root {
			t.Errorf("got %+v, %v", config, err)
		}
	}
	for _, wrong := range []string{"nonsense", "http://10.0.0.1:5000/x", "http://[::ffff:10.0.0.1]/x", "http://[fe80::1%25eth0]/x", "http://router/x"} {
		if _, err := Parse([]string{"--pinhole-root", wrong}, nil); err == nil || !strings.Contains(err.Error(), "--pinhole-root must be") {
			t.Errorf("%s: got %v", wrong, err)
		}
	}
}
