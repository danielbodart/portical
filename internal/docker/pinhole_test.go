package docker

import (
	"bytes"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/danielbodart/gokit/httpx"
	"github.com/danielbodart/portical/internal/fakes"
	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/pinhole"
)

func hole(label string) map[string]string { return map[string]string{PinholeLabel: label} }

func wanted(owner string, port int, protocol model.Protocol) model.DesiredPinhole {
	return model.DesiredPinhole{Port: port, Protocol: protocol, Owner: owner}
}

func assertResolves(t *testing.T, c Container, errors []string, want ...model.DesiredPinhole) {
	t.Helper()
	got := Resolve([]Container{c}, Options{HostAddress: "192.168.1.5"})
	if !slices.Equal(got.Pinholes, want) || !slices.Equal(got.Errors, errors) {
		t.Errorf("got %+v, %q", got.Pinholes, got.Errors)
	}
}

func TestAPinholeLabelOpensThePortOnTheHostAndForwardsNothing(t *testing.T) {
	c := container("web", hole("8080/tcp"))
	assertResolves(t, c, nil, wanted("web", 8080, model.TCP))
	if got := Resolve([]Container{c}, Options{}).Forwards; len(got) != 0 {
		t.Errorf("got %+v", got)
	}
}

func TestAForwardLabelOpensNoPinhole(t *testing.T) {
	assertResolves(t, publishing(container("web", forward("published,8080/tcp")), port(8888, 80, model.TCP)), nil)
}

func TestAPinholeThatChangesThePortIsAnErrorAndTheRestStillOpen(t *testing.T) {
	assertResolves(t, container("web", hole("9999:8888,8080/tcp")), []string{
		"web: pinhole '9999:8888' changes the port, which a pinhole cannot do - opening nothing for it. " +
			"Write the port the service listens on, such as 8888"}, wanted("web", 8080, model.TCP))
}

func TestAMacvlanContainersPinholeIsItsOwn(t *testing.T) {
	lan := network("lan", "macvlan", "192.168.1.40")
	lan.EndpointID = "e1"
	want := wanted("web", 8080, model.TCP)
	want.Place = model.Place{Container: "web", Endpoint: "e1", Address: "192.168.1.40"}
	assertResolves(t, container("web", hole("8080/tcp"), lan), nil, want)

	// An IPv6-only network still names the interface.
	lan.Driver, lan.IPAddress, lan.IPv6Address = "ipvlan", "", "2001:db8::40"
	want.Place.Address = "2001:db8::40"
	assertResolves(t, container("web", hole("8080/tcp"), lan), nil, want)
}

// The host's port 9000 may be something private on the container's 9000.
func TestPublishedIsRefusedForAMacvlanContainer(t *testing.T) {
	assertResolves(t, container("web", hole("published"), network("lan", "macvlan", "192.168.1.40")), []string{
		"web: 'published' means ports on the Docker host, and a pinhole for this container is on its own address - name the ports"})
}

func TestPublishedPinholesAreThePortsIPv6CanReach(t *testing.T) {
	raw := func(ip string) Container {
		return fromAPI(t, `{"Id":"a","Names":["/web"],"Labels":{"`+PinholeLabel+`":"published"},
			"Ports":[{"IP":"`+ip+`","PrivatePort":80,"PublicPort":8888,"Type":"tcp"}],
			"NetworkSettings":{"Networks":{"lan":{}}}}`)
	}
	bound := wanted("web", 8888, model.TCP)
	bound.Address = netip.MustParseAddr("2001:db8::5")
	nothing := []string{"web: 'published' finds no port published over IPv6 - opening nothing for it"}
	for _, c := range []struct {
		ip     string
		errors []string
		want   []model.DesiredPinhole
	}{
		{"::", nil, []model.DesiredPinhole{wanted("web", 8888, model.TCP)}},
		{"", nil, []model.DesiredPinhole{wanted("web", 8888, model.TCP)}},
		{"2001:db8::5", nil, []model.DesiredPinhole{bound}},
		{"0.0.0.0", nothing, nil},
		{"127.0.0.1", nothing, nil},
		{"::1", nothing, nil},
		{"fd00::5", nothing, nil},
	} {
		t.Run(c.ip, func(t *testing.T) {
			found := raw(c.ip)
			found.Networks = []Network{network("bridge", "bridge", "172.17.0.2")}
			assertResolves(t, found, c.errors, c.want...)
		})
	}
}

func TestContainersAreListedForEitherLabel(t *testing.T) {
	docker := newFakeDocker()
	docker.given(container("a", forward("80")), container("b", hole("80")), container("c", nil))
	got, err := docker.client().Containers(ctx, ForwardLabel, PinholeLabel)
	if err != nil || len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Errorf("got %+v, %v", got, err)
	}
}

// insideOf is /proc/net in a container with this address and a router.
func insideOf(address string) fstest.MapFS {
	return fstest.MapFS{
		"proc/net/if_inet6": {Data: []byte(address + " 02 40 00 00     eth0\n")},
		"proc/net/ipv6_route": {Data: []byte(strings.Repeat("0", 32) + " 00 " + strings.Repeat("0", 32) + " 00 " +
			"fe800000000000000000000000000001 00000064 00000001 00000000 00000003     eth0\n")},
	}
}

func TestOneHelperOpensAllOfAContainersPinholesFromItsOwnAddress(t *testing.T) {
	docker, router := newFakeDocker(), fakes.NewGateway(fakes.Quirks{Pinholes: true})
	docker.relay = func(call relayCall) (string, int) {
		var output bytes.Buffer
		output.WriteString("some runtime warning\n")
		status := RunPinhole(ctx, call.Command[1], &output, pinhole.Local{
			Files:     insideOf("20010db8000000000000000000000040"),
			Interface: func(netip.Addr) string { return "eth0" },
			Transport: func(source netip.Addr) http.RoundTripper {
				return httpx.HandlerTransport(router.From(source.String()))
			},
		})
		return output.String(), status
	}
	result := PinholesIn(docker.client(), "portical:test")(ctx, "web", pinhole.Job{
		Root: fakes.RootURL, UDN: fakes.UDN, Facing: "192.168.1.40", Lease: 86400,
		Open: []pinhole.Port{{Port: 8080, Protocol: model.TCP}, {Port: 9090, Protocol: model.UDP}},
	})
	if len(result.Opened) != 2 || result.Error != "" || len(result.Failed) != 0 {
		t.Errorf("got %+v", result)
	}
	if open := router.Pinholes(); len(open) != 2 || open[0].Address != "2001:db8::40" {
		t.Errorf("got %+v", open)
	}
	calls := docker.relayedCalls()
	if len(calls) != 1 || calls[0].Container != "web" || calls[0].Image != "portical:test" || calls[0].Command[0] != "pinhole" {
		t.Errorf("got %+v", calls)
	}
	if docker.leftBehind() != 0 {
		t.Error("left a helper behind")
	}
}

func TestAHelperImageFromBeforePinholesIsExplained(t *testing.T) {
	docker := newFakeDocker()
	docker.relay = func(relayCall) (string, int) { return "Error: 'pinhole' is not a command\n\nportical - UPnP", 2 }
	got := PinholesIn(docker.client(), "portical:old")(ctx, "web", pinhole.Job{})
	want := pinhole.Result{Error: "portical:old is too old to open pinholes - pull it again, or name this version's image with --helper-image"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestWhyAHelperFailedIsSaidTheSameWayEachTime(t *testing.T) {
	id := strings.Repeat("6171d277", 8)
	for reason, want := range map[string]string{
		`Docker API /v1.56/containers/` + id + `/start failed: 500 Internal Server Error: {"message":"joining network namespace of container: No such container: ` + id + `"}`: "web is not running",
		`cannot join network namespace of a non running container: ` + id: "web is not running",
		`Docker API /v1.56/containers/` + id + `/start failed: EOF`:       "Docker API /v1.56/containers/<helper>/start failed: EOF",
	} {
		if got := explain(reason, "web", "portical:test"); got != want {
			t.Errorf("got %q", got)
		}
	}
}

func TestAnUnreadableJobIsReportedInTheResult(t *testing.T) {
	var output bytes.Buffer
	RunPinhole(ctx, "!", &output, pinhole.Local{})
	var got pinhole.Result
	if err := unframe(output.String(), &got); err != nil || !strings.HasPrefix(got.Error, "unreadable pinhole job") {
		t.Errorf("got %+v, %v", got, err)
	}
}
