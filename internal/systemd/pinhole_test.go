package systemd

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/danielbodart/gokit/sockdiag"
	"github.com/danielbodart/portical/internal/model"
)

func (f *fixture) declares(text string) {
	f.files.Put("/etc/systemd/system/mc.service", "[Unit]\n"+text+"\n")
	f.systemd.Run(unit("mc.service"))
	f.systemd.Group("mc.service", "/system.slice/mc.service")
}

func (f *fixture) listens(address string, port int) {
	f.sockets.Set(append(f.sockets.listeners, sockdiag.Listener{
		Protocol: sockdiag.TCP, Address: netip.MustParseAddr(address), Port: port,
		Cgroup: "/system.slice/mc.service", CgroupID: 1,
	}))
}

func pinholeTo(port int, address string) model.DesiredPinhole {
	wanted := model.DesiredPinhole{Port: port, Protocol: model.TCP, Owner: "mc.service"}
	if address != "" {
		wanted.Address = netip.MustParseAddr(address)
	}
	return wanted
}

func TestOpensThePinholesAUnitDeclaresAndForwardsNothing(t *testing.T) {
	f := newFixture()
	f.declares("X-Portical-Pinhole=25565/tcp")
	got := f.desired(t)
	assertEqual(t, got.Pinholes, []model.DesiredPinhole{pinholeTo(25565, "")})
	assertEqual(t, got.Forwards, nil)
	if f.sockets.Asked() != 0 {
		t.Error("listed the sockets for nothing")
	}
}

func TestAPinholeWrittenWronglyIsAnError(t *testing.T) {
	f := newFixture()
	f.declares("X-Portical-Pinhole=9999:8888\n[Install]\nX-Portical-Pinhole=80")
	got := f.desired(t)
	assertEqual(t, got.Pinholes, nil)
	assertEqual(t, got.Errors, []string{
		"mc.service: ignoring X-Portical-Pinhole in [Install] at /etc/systemd/system/mc.service:4 - put it in [Unit] or [Service]",
		"mc.service: pinhole '9999:8888' changes the port, which a pinhole cannot do - opening nothing for it. " +
			"Write the port the service listens on, such as 8888"})
}

func TestPublishedPinholesAreTheSocketsIPv6CanReach(t *testing.T) {
	f := newFixture()
	f.declares("X-Portical-Pinhole=published,7777/tcp")
	for _, address := range []string{"::", "0.0.0.0", "::1", "fd00::5", "fe80::5"} {
		f.listens(address, 25565)
	}
	f.listens("2001:db8::5", 8080)
	f.listens("2001:db8::5", 7777)
	got := f.desired(t)
	assertEqual(t, got.Pinholes, []model.DesiredPinhole{pinholeTo(7777, ""), pinholeTo(25565, ""), pinholeTo(8080, "2001:db8::5")})
	assertEqual(t, got.Errors, nil)
}

func TestPublishedSaysWhenAUnitOnlyTakesIPv4ButNotWhenItHasYetToListen(t *testing.T) {
	f := newFixture()
	f.declares("X-Portical-Pinhole=published")
	assertEqual(t, f.desired(t).Errors, nil)
	f.listens("0.0.0.0", 25565)
	assertEqual(t, f.desired(t).Errors, []string{"mc.service: 'published' finds it listening over IPv4 only - opening nothing for it"})
}

// Before pinholes, a host with no forward `published` never listed sockets,
// so failing to must not cost it its forwards.
func TestFailingToListSocketsForPinholesLeavesForwardsAlone(t *testing.T) {
	for _, err := range []error{errors.New("netlink refused"), sockdiag.ErrUnknownCgroups} {
		f := newFixture()
		f.declares("X-Portical-Pinhole=published\nX-Portical-Forward=25565/tcp")
		f.sockets.err = err
		got := f.desired(t)
		if len(got.Forwards) != 1 || got.PinholesUnknown == nil || len(got.Warnings) != 0 {
			t.Errorf("got %+v", got)
		}
	}
}
