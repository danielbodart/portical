package pinhole

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/danielbodart/gokit/clock"
	"github.com/danielbodart/gokit/logx/logtest"
	"github.com/danielbodart/portical/internal/fakes"
	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/source"
	"github.com/danielbodart/portical/internal/upnp"
)

// kept is a Keeper over the real worker and a fake router, with time stopped.
type kept struct {
	*lan
	keeper *Keeper
	log    *logtest.Logger
	clock  *clock.Stopped
	booted time.Time
	boot   string
	// The jobs each container was given, and the containers that are running.
	jobs    map[string][]Job
	running map[string]Local
}

func keep(edit ...func(*KeeperDeps)) *kept {
	start := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	k := &kept{lan: newLAN(), log: &logtest.Logger{}, clock: clock.NewStopped(start),
		booted: start.Add(-time.Hour), jobs: map[string][]Job{}, running: map[string]Local{}}
	deps := KeeperDeps{
		Describe: func(ctx context.Context) (upnp.Description, error) {
			return upnp.Describe(ctx, k.router.Client(), fakes.RootURL)
		},
		Uptime:    func(context.Context) (time.Duration, error) { return k.clock.Now().Sub(k.booted), nil },
		Boot:      func(context.Context) string { return k.boot },
		Addresses: func() ([]netip.Addr, error) { return k.local.Addresses("192.168.1.5") },
		Host:      func(ctx context.Context, job Job) Result { return k.local.Run(ctx, job) },
		Container: func(ctx context.Context, name string, job Job) Result {
			k.jobs[name] = append(k.jobs[name], job)
			inside, ok := k.running[name]
			if !ok {
				return Result{Error: "no such container"}
			}
			job.Wait = 0
			return inside.Run(ctx, job)
		},
		Root: fakes.RootURL, HostAddress: "192.168.1.5", Log: k.log, Clock: k.clock,
	}
	for _, e := range edit {
		e(&deps)
	}
	k.keeper = NewKeeper(deps)
	return k
}

// start runs a macvlan container at an address of its own.
func (k *kept) start(name, line string) {
	inside := k.local
	inside.Files = proc(line, defaultRoute)
	k.running[name] = inside
}

func want(pinholes ...model.DesiredPinhole) source.Desired { return source.Desired{Pinholes: pinholes} }

func on(owner string, port int) model.DesiredPinhole {
	return model.DesiredPinhole{Owner: owner, Port: port, Protocol: model.TCP}
}

func inside(name, endpoint string, port int) model.DesiredPinhole {
	wanted := on(name, port)
	wanted.Place = model.Place{Container: name, Endpoint: endpoint, Address: "192.168.1.50"}
	return wanted
}

func (k *kept) pass(t *testing.T, desired source.Desired, wanted Tally) {
	t.Helper()
	if got := k.keeper.Pass(ctx, desired); got != wanted {
		t.Errorf("got %+v, want %+v\n%s", got, wanted, strings.Join(k.log.Lines(), "\n"))
	}
}

func (k *kept) open(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, pinhole := range k.router.Pinholes() {
		got = append(got, netip.AddrPortFrom(netip.MustParseAddr(pinhole.Address), uint16(pinhole.Port)).String())
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("open: got %v, want %v", got, want)
	}
}

func (k *kept) said(t *testing.T, want ...string) {
	t.Helper()
	if got := k.log.Lines(); !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	k.log.Clear()
}

func TestWantingNothingAsksNothing(t *testing.T) {
	asked := errors.New("asked")
	k := keep(func(d *KeeperDeps) {
		d.Describe = func(context.Context) (upnp.Description, error) { t.Error(asked); return upnp.Description{}, asked }
		d.Uptime = func(context.Context) (time.Duration, error) { t.Error(asked); return 0, asked }
		d.Boot = func(context.Context) string { t.Error(asked); return "" }
	})
	k.pass(t, want(), Tally{})
	k.said(t)
}

func TestOpensForADayAndClosesWhenNothingWantsIt(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
	if lease := k.router.Pinholes()[0].Lease; lease != 86400 {
		t.Errorf("got a lease of %d", lease)
	}
	k.said(t, "Opened pinhole 8080/tcp for web on 2001:db8::5", "Opened pinhole 8080/tcp for web on 2001:db8::d7a")

	k.pass(t, want(), Tally{})
	k.open(t)
	k.said(t, "Closed pinhole 8080/tcp for web on 2001:db8::5", "Closed pinhole 8080/tcp for web on 2001:db8::d7a")
}

func TestAsksAgainEveryHalfHourAndNotEveryPass(t *testing.T) {
	k := keep()
	for range 119 {
		k.pass(t, want(on("web", 8080)), Tally{Open: 1})
		k.clock.Advance(15 * time.Second)
	}
	if asked := k.router.Received("AddPinhole"); asked != 2 {
		t.Errorf("asked %d times in the first half hour", asked)
	}
	k.clock.Advance(15 * time.Second)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	if asked := k.router.Received("AddPinhole"); asked != 4 {
		t.Errorf("asked %d times", asked)
	}
}

func TestAShortLeaseIsRenewedWellBeforeItEnds(t *testing.T) {
	k := keep(func(d *KeeperDeps) { d.Lease = time.Minute })
	for range 20 {
		k.pass(t, want(on("web", 8080)), Tally{Open: 1})
		k.clock.Advance(15 * time.Second)
	}
	if asked := k.router.Received("AddPinhole"); asked != 20 {
		t.Errorf("asked %d times", asked)
	}
}

func TestANewServiceDoesNotDisturbTheOthers(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.router.ClearActions()
	k.pass(t, want(on("web", 8080), on("game", 9090)), Tally{Open: 2})
	if asked := k.router.Received("AddPinhole"); asked != 2 {
		t.Errorf("asked %d times", asked)
	}
}

func TestTwoOwnersShareAPinhole(t *testing.T) {
	k := keep()
	k.pass(t, want(on("a", 8080), on("b", 8080)), Tally{Open: 1})
	k.pass(t, want(on("b", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
}

func TestARefusedPortIsExplainedOnceAndLeavesTheRestAlone(t *testing.T) {
	k := keep()
	for range 20 {
		k.pass(t, want(on("web", 443), on("web", 8443)), Tally{Open: 1, Failed: 1})
		k.clock.Advance(15 * time.Second)
	}
	if asked := k.router.Received("AddPinhole"); asked != 4 {
		t.Errorf("asked %d times", asked)
	}
	k.said(t, "Opened pinhole 8443/tcp for web on 2001:db8::5", "Opened pinhole 8443/tcp for web on 2001:db8::d7a",
		"  FAILED: Could not open pinhole 443/tcp for web: AddPinhole failed: 606 Action not authorized - "+
			"UPnP is enabled but not authorised for this client. "+
			"miniupnpd, which OpenWrt uses, never opens a pinhole below port 1024")
}

func TestOpensEverythingAgainWhenTheGatewayRestarts(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.clock.Advance(15 * time.Second)
	k.router.Restart()
	k.booted = k.clock.Now().Add(-5 * time.Second)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
}

// As OpenWrt has it: the uptime is the router's, and goes on as it was.
func TestOpensEverythingAgainWhenOnlyTheUPnPServiceRestarts(t *testing.T) {
	k := keep()
	k.boot = "1796750214"
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.log.Clear()

	// An answer that was lost is not a restart, and does not hide one.
	k.boot = ""
	k.clock.Advance(15 * time.Second)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.said(t)

	k.router.Restart()
	k.boot = "1796750900"
	k.clock.Advance(15 * time.Second)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
	k.said(t, "The gateway has restarted, opening every pinhole again")
}

func TestAnUptimeThatNeverChangesIsNotARestart(t *testing.T) {
	k := keep(func(d *KeeperDeps) {
		d.Uptime = func(context.Context) (time.Duration, error) { return time.Hour, nil }
	})
	for range 20 {
		k.pass(t, want(on("web", 8080)), Tally{Open: 1})
		k.clock.Advance(15 * time.Second)
	}
	if asked := k.router.Received("AddPinhole"); asked != 2 {
		t.Errorf("asked %d times", asked)
	}
}

func TestRecoversFromAFirewallReloadWithinHalfAnHour(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.router.Flush()
	k.clock.Advance(refresh)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
}

func TestANewPrefixIsOpenedAtOnceAndTheOldOneLeftToExpire(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.local.Files = proc(strings.ReplaceAll(slaac, "20010db80000", "20010db80001"), defaultRoute)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8:1::5]:8080", "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
	k.router.ClearActions()
	k.clock.Advance(refresh)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	if asked := k.router.Received("AddPinhole"); asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}

func TestAPinholeOnAnAddressThatHasGoneDoesNotHideTheNewOneFailing(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.log.Clear()
	k.dead["2001:db8:1::5"] = true
	k.local.Files = proc(strings.ReplaceAll(slaac, "20010db80000", "20010db80001"), defaultRoute)
	k.pass(t, want(on("web", 8080)), Tally{Failed: 1})
	if said := strings.Join(k.log.Lines(), "\n"); !strings.Contains(said, "Could not open pinhole 8080/tcp for web") {
		t.Errorf("said %q", said)
	}
}

func TestANewPrivacyAddressChangesNothing(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.router.ClearActions()
	k.local.Files = proc(slaac+dhcp+"20010db8000000000000000000001234 02 40 00 01     eth0\n", defaultRoute)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	if len(k.router.Actions()) != 0 {
		t.Errorf("got %v", k.router.Actions())
	}
}

func TestRetriesLessAndLessOftenAndSaysSoOnce(t *testing.T) {
	k := keep()
	k.dead["2001:db8::5"], k.dead["2001:db8::d7a"] = true, true
	for range 240 {
		k.pass(t, want(on("web", 8080)), Tally{Failed: 1})
		k.clock.Advance(15 * time.Second)
	}
	// An hour: at 0s, 15s, 45s, 105s, 225s, 465s, 945s, 1905s and 3705s - the
	// last of them beyond it. Two addresses each time.
	if len(k.asked) != 16 {
		t.Errorf("asked %d times", len(k.asked))
	}
	if errors := k.log.Errors(); len(errors) != 1 || !strings.Contains(errors[0], "the gateway did not answer over IPv6") {
		t.Errorf("got %q", errors)
	}
}

func TestAPinholeThatCannotBeRenewedNoLongerCountsAsOpen(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.router = fakes.NewGateway(fakes.Quirks{})
	k.clock.Advance(refresh)
	k.pass(t, want(on("web", 8080)), Tally{Failed: 1})
	if errors := k.log.Errors(); len(errors) != 1 || !strings.HasSuffix(errors[0], NoService) {
		t.Errorf("got %q", errors)
	}
}

func TestAPinholeThatMayBeOpenIsClosedToo(t *testing.T) {
	k := keep()
	k.lose = "AddPinhole"
	k.pass(t, want(on("web", 8080)), Tally{Failed: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
	k.lose = ""
	k.pass(t, want(), Tally{})
	k.open(t)
}

func TestNothingMovesWhileWhatIsWantedIsUnknown(t *testing.T) {
	k := keep()
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
	k.log.Clear()
	unknown := source.Desired{PinholesUnknown: errors.New("no sockets")}
	k.pass(t, unknown, Tally{Open: 1, Failed: 1})
	k.pass(t, unknown, Tally{Open: 1, Failed: 1})
	k.open(t, "[2001:db8::5]:8080", "[2001:db8::d7a]:8080")
	k.said(t, "Error: leaving pinholes as they are: no sockets")
}

func TestADeclarationErrorIsCountedEveryPassAndLoggedOnce(t *testing.T) {
	k := keep()
	wrong := source.Desired{Errors: []string{"nginx: wrong"}}
	k.pass(t, wrong, Tally{Failed: 1})
	k.pass(t, wrong, Tally{Failed: 1})
	k.said(t, "Error: nginx: wrong")
	k.pass(t, want(), Tally{})
	k.pass(t, wrong, Tally{Failed: 1})
	k.said(t, "Error: nginx: wrong")
}

func TestAContainerGetsOneJobForAllItsPortsAndNoneOnAnOrdinaryPass(t *testing.T) {
	k := keep()
	k.start("game", strings.Replace(slaac, "0005 ", "0050 ", 1))
	wanted := want(inside("game", "e1", 8080), inside("game", "e1", 9090))
	for range 100 {
		k.pass(t, wanted, Tally{Open: 2})
		k.clock.Advance(15 * time.Second)
	}
	k.open(t, "[2001:db8::50]:8080", "[2001:db8::50]:9090")
	if jobs := k.jobs["game"]; len(jobs) != 1 || jobs[0].Facing != "192.168.1.50" || jobs[0].Wait != containerWait {
		t.Errorf("got %+v", jobs)
	}
}

// Docker keeps the address for a container made again at once, so the new one
// can close what the old one no longer could.
func TestAContainerMadeAgainClosesWhatItNoLongerWants(t *testing.T) {
	k := keep()
	line := strings.Replace(slaac, "0005 ", "0050 ", 1)
	k.start("game", line)
	k.pass(t, want(inside("game", "e1", 8080), inside("game", "e1", 9090)), Tally{Open: 2})
	delete(k.running, "game")
	k.log.Clear()
	k.pass(t, want(), Tally{})
	k.said(t, "  FAILED: Could not close pinhole 8080/tcp for game on 2001:db8::50: no such container. "+
		"Portical tries again until its lease ends at 12:00 on 9 December",
		"  FAILED: Could not close pinhole 9090/tcp for game on 2001:db8::50: no such container. "+
			"Portical tries again until its lease ends at 12:00 on 9 December")

	k.start("game", line)
	k.pass(t, want(inside("game", "e2", 8080)), Tally{Open: 1})
	k.open(t, "[2001:db8::50]:8080")
}

func TestAContainerThatNeverReturnsIsForgottenWithItsLease(t *testing.T) {
	k := keep()
	k.start("game", slaac)
	k.pass(t, want(inside("game", "e1", 8080)), Tally{Open: 1})
	delete(k.running, "game")
	k.pass(t, want(), Tally{})
	k.clock.Advance(24 * time.Hour)
	k.pass(t, want(), Tally{})
	if len(k.keeper.places) != 0 {
		t.Errorf("still remembers %v", k.keeper.places)
	}
}

func TestADryRunStartsNoHelperAndOpensNothing(t *testing.T) {
	k := keep(func(d *KeeperDeps) { d.DryRun = true })
	k.pass(t, want(on("web", 8080), inside("game", "e1", 9090)), Tally{})
	k.open(t)
	if len(k.jobs) != 0 || len(k.router.Actions()) != 0 {
		t.Errorf("got %v, %v", k.jobs, k.router.Actions())
	}
	k.said(t, "Opening pinhole 8080/tcp for web on 2001:db8::5", "Opening pinhole 8080/tcp for web on 2001:db8::d7a",
		"Opening pinhole 9090/tcp for game on its own addresses")
}

func TestCleanupClosesEverythingItCan(t *testing.T) {
	k := keep()
	k.start("game", strings.Replace(slaac, "0005 ", "0050 ", 1))
	k.pass(t, want(on("web", 8080), inside("game", "e1", 9090)), Tally{Open: 2})
	k.keeper.Cleanup(ctx)
	k.open(t)
}

func TestNoIPv6IsOneErrorAndNotAFailureToPass(t *testing.T) {
	k := keep()
	k.local.Files = fstest.MapFS{}
	k.pass(t, want(on("web", 8080)), Tally{Failed: 1})
	k.said(t, "  FAILED: Could not open pinhole 8080/tcp for web: there is no stable public IPv6 address on eth0")
}

func TestACancelledPassStopsAndCarriesOnLater(t *testing.T) {
	k := keep()
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	k.keeper.Pass(stopped, want(on("web", 8080)))
	k.open(t)
	k.pass(t, want(on("web", 8080)), Tally{Open: 1})
}
