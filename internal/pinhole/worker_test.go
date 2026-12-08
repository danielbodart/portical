package pinhole

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/danielbodart/gokit/httpx"
	"github.com/danielbodart/portical/internal/fakes"
	"github.com/danielbodart/portical/internal/model"
)

var ctx = context.Background()

// lan is a host with two stable addresses and a fake router, reached from
// whichever address asks.
type lan struct {
	router *fakes.Gateway
	local  Local

	mu sync.Mutex
	// Every host asked, in order.
	asked []string
	// Addresses with no path to the router.
	dead map[string]bool
	// Fails a request, by SOAP action, once the router has acted on it.
	lose string
}

func newLAN() *lan {
	l := &lan{router: fakes.NewGateway(fakes.Quirks{Pinholes: true}), dead: map[string]bool{}}
	l.local = local(proc(slaac+dhcp, defaultRoute))
	l.local.Transport = func(source netip.Addr) http.RoundTripper {
		through := httpx.HandlerTransport(l.router.From(source.String()))
		return httpx.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
			l.mu.Lock()
			l.asked = append(l.asked, r.URL.Host)
			dead, lose := l.dead[source.String()], l.lose
			l.mu.Unlock()
			if dead {
				return nil, errors.New("no route to host")
			}
			response, err := through.RoundTrip(r)
			if lose != "" && strings.Contains(r.Header.Get("SOAPAction"), lose) {
				return nil, errors.New("connection reset")
			}
			return response, err
		})
	}
	return l
}

func job(ports ...Port) Job {
	return Job{Root: fakes.RootURL, UDN: fakes.UDN, Facing: "192.168.1.5", Lease: 86400, Open: ports}
}

func tcp(port int) Port { return Port{Port: port, Protocol: model.TCP} }

func hole(address string, port int) Hole {
	return Hole{Address: netip.MustParseAddr(address), Port: port, Protocol: model.TCP}
}

func assertHoles(t *testing.T, what string, got []Hole, want ...Hole) {
	t.Helper()
	if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func TestOpensOnEveryStableAddressAskingFromEach(t *testing.T) {
	l := newLAN()
	result := l.local.Run(ctx, job(tcp(8080)))
	// The fake refuses a pinhole for any address but the one asking.
	assertHoles(t, "opened", result.Opened, hole("2001:db8::5", 8080), hole("2001:db8::d7a", 8080))
	if len(result.Failed) != 0 || result.Error != "" || len(l.router.Pinholes()) != 2 {
		t.Errorf("got %+v", result)
	}
	for _, host := range l.asked {
		if host != "[fe80::1%eth0]:5000" {
			t.Errorf("asked %s", host)
		}
	}
}

func TestAServiceBoundToOneAddressOpensOnlyThere(t *testing.T) {
	l := newLAN()
	bound := tcp(8080)
	bound.Address = netip.MustParseAddr("2001:db8::d7a")
	assertHoles(t, "opened", l.local.Run(ctx, job(bound)).Opened, hole("2001:db8::d7a", 8080))

	bound.Address = netip.MustParseAddr("2001:db8::99")
	result := l.local.Run(ctx, job(bound))
	if len(result.Failed) != 1 || result.Failed[0].Error != "2001:db8::99 is not an address of eth0" {
		t.Errorf("got %+v", result)
	}
}

func TestAnAddressWithNoPathDoesNotStopTheOthers(t *testing.T) {
	l := newLAN()
	l.dead["2001:db8::5"] = true
	result := l.local.Run(ctx, job(tcp(8080), tcp(9090)))
	assertHoles(t, "opened", result.Opened, hole("2001:db8::d7a", 8080), hole("2001:db8::d7a", 9090))
	if len(result.Failed) != 2 || result.Failed[0].Uncertain || len(l.asked) != 1+3 {
		t.Errorf("got %+v after %v", result, l.asked)
	}
}

func TestARefusalConcernsOnlyThePortItWasAbout(t *testing.T) {
	result := newLAN().local.Run(ctx, job(tcp(443), tcp(8443)))
	assertHoles(t, "opened", result.Opened, hole("2001:db8::5", 8443), hole("2001:db8::d7a", 8443))
	if len(result.Failed) != 2 || result.Failed[0].Code != 606 || result.Failed[0].Uncertain {
		t.Errorf("got %+v", result.Failed)
	}
}

func TestAnUnansweredRequestMayHaveOpenedThePinhole(t *testing.T) {
	l := newLAN()
	l.dead["2001:db8::d7a"] = true
	l.lose = "AddPinhole"
	result := l.local.Run(ctx, job(tcp(8080), tcp(9090)))
	var uncertain []Hole
	for _, failure := range result.Failed {
		if failure.Uncertain {
			uncertain = append(uncertain, failure.Hole)
		}
	}
	// Not 9090, which was never asked for.
	assertHoles(t, "uncertain", uncertain, hole("2001:db8::5", 8080))
}

func TestFreshHolesAreLeftAlone(t *testing.T) {
	l := newLAN()
	again := job(tcp(8080))
	again.Fresh = []Hole{hole("2001:db8::5", 8080), hole("2001:db8::d7a", 8080)}
	if result := l.local.Run(ctx, again); len(result.Opened) != 0 || len(l.asked) != 0 {
		t.Errorf("got %+v after %v", result, l.asked)
	}
}

func TestClosesWhatItCanAndSaysWhatItCannot(t *testing.T) {
	l := newLAN()
	l.local.Run(ctx, job(tcp(8080)))
	closing := job()
	closing.Close = []Hole{hole("2001:db8::5", 8080), hole("2001:db8::99", 8080)}
	result := l.local.Run(ctx, closing)
	assertHoles(t, "closed", result.Closed, hole("2001:db8::5", 8080))
	if len(result.Failed) != 1 || result.Failed[0].Error != "2001:db8::99 has gone, and only it can close its pinholes" {
		t.Errorf("got %+v", result.Failed)
	}
	if open := l.router.Pinholes(); len(open) != 1 || open[0].Address != "2001:db8::d7a" {
		t.Errorf("got %+v", open)
	}
}

func TestADryRunFindsTheGatewayAndChangesNothing(t *testing.T) {
	l := newLAN()
	dry := job(tcp(8080))
	dry.DryRun = true
	result := l.local.Run(ctx, dry)
	if len(result.Opened) != 2 || len(l.router.Actions()) != 0 || len(l.asked) != 2 {
		t.Errorf("got %+v after %v", result, l.asked)
	}
}

func TestRefusesADifferentRouter(t *testing.T) {
	l := newLAN()
	wrong := job(tcp(8080))
	wrong.UDN = "uuid:another"
	result := l.local.Run(ctx, wrong)
	if len(result.Failed) != 2 || !strings.Contains(result.Failed[0].Error, "is a different device from "+fakes.RootURL) {
		t.Errorf("got %+v", result)
	}
	if len(l.router.Actions()) != 0 {
		t.Errorf("asked for %v", l.router.Actions())
	}
}

func TestDoesNotFollowTheRouterToAnotherHost(t *testing.T) {
	l := newLAN()
	var asked []string
	l.local.Transport = func(netip.Addr) http.RoundTripper {
		return httpx.HandlerTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.mu.Lock()
			defer l.mu.Unlock()
			asked = append(asked, r.Host)
			http.Redirect(w, r, "http://[2001:db8::bad]:5000/rootDesc.xml", http.StatusTemporaryRedirect)
		}))
	}
	result := l.local.Run(ctx, job(tcp(8080)))
	if len(result.Opened) != 0 || len(result.Failed) == 0 {
		t.Errorf("got %+v", result)
	}
	for _, host := range asked {
		if strings.Contains(host, "bad") {
			t.Errorf("followed to %s", host)
		}
	}
}

func TestANamedGatewayIsUsedAsGiven(t *testing.T) {
	l := newLAN()
	named := job(tcp(8080))
	named.UDN, named.Override = "uuid:another", "http://[2001:db8::1]:5000/rootDesc.xml"
	if result := l.local.Run(ctx, named); len(result.Opened) != 2 || l.asked[0] != "[2001:db8::1]:5000" {
		t.Errorf("got %+v after %v", result, l.asked)
	}
}

func TestSaysWhyThereIsNothingToOpenOn(t *testing.T) {
	for want, files := range map[string]string{
		"there is no stable public IPv6 address on eth0": defaultRoute,
	} {
		l := newLAN()
		l.local.Files = proc("", files)
		result := l.local.Run(ctx, job(tcp(8080)))
		if len(result.Failed) != 1 || result.Failed[0].Error != want {
			t.Errorf("got %+v", result)
		}
	}
	nowhere := newLAN()
	nowhere.local.Files = proc(slaac, noRoute)
	result := nowhere.local.Run(ctx, job(tcp(8080)))
	if len(result.Failed) != 1 || result.Failed[0].Error != "there is no IPv6 default route to find the gateway by" {
		t.Errorf("got %+v", result)
	}
}

func TestAGatewayWithoutTheServiceIsReportedAsThat(t *testing.T) {
	l := newLAN()
	l.router = fakes.NewGateway(fakes.Quirks{})
	result := l.local.Run(ctx, job(tcp(8080)))
	if len(result.Failed) != 2 || result.Failed[0].Error != NoService {
		t.Errorf("got %+v", result)
	}
}

// A job for a container crosses into its network as JSON, and back.
func TestJobsAndResultsSurviveJSON(t *testing.T) {
	sent := job(tcp(8080), Port{Port: 9090, Protocol: model.UDP, Address: netip.MustParseAddr("2001:db8::5")})
	sent.Fresh = []Hole{hole("2001:db8::5", 8080)}
	var received Job
	data, err := json.Marshal(sent)
	if err == nil {
		err = json.Unmarshal(data, &received)
	}
	if err != nil || !reflect.DeepEqual(sent, received) {
		t.Errorf("got %+v, %v", received, err)
	}
}
