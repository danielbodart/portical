package pinhole

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielbodart/gokit/clock"
	"github.com/danielbodart/gokit/logx"
	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/source"
	"github.com/danielbodart/portical/internal/upnp"
)

const (
	// refresh is how often every pinhole is asked for again.
	//
	// Far more often than a lease needs, because a pinhole can go without a
	// trace: reloading OpenWrt's firewall flushes them all, miniupnpd does not
	// notice unless it is restarted too, and no action lists what is open. Far less often than a pass,
	// because miniupnpd renews by taking the rule away and putting it back.
	refresh = 30 * time.Minute
	// fresh is how recently a pinhole was renewed for another one's trouble,
	// or arrival, to leave it alone.
	fresh = 15 * time.Minute
	// firstRetry doubles, up to refresh.
	firstRetry = 15 * time.Second
	// restarted is how far the gateway's start has to move to be a new one,
	// rather than its clock and ours disagreeing.
	restarted = 30 * time.Second

	passTimeout    = 30 * time.Second
	cleanupTimeout = 5 * time.Second
	// How long a container that has just started is given to get an address,
	// in seconds.
	containerWait = 5
)

// KeeperDeps is what a Keeper is built from.
type KeeperDeps struct {
	// The device description, over IPv4: whether there are pinholes to be had
	// at all, and which device to look for over IPv6.
	Describe func(ctx context.Context) (upnp.Description, error)
	// How long the gateway has been up.
	Uptime func(ctx context.Context) (time.Duration, error)
	// A number that changes when its UPnP service restarts, or "".
	Boot func(ctx context.Context) string
	// The stable public addresses of this host.
	Addresses func() ([]netip.Addr, error)
	// Does a job from this host.
	Host func(ctx context.Context, job Job) Result
	// Does a job from inside a container's network. Nil without Docker.
	Container func(ctx context.Context, container string, job Job) Result

	// The description's URL, and its IPv6 one when the user named it.
	Root, Override string
	// This host's address on the LAN.
	HostAddress string
	// The lease asked for. 0, and anything longer than a pinhole can have, is
	// the longest there is.
	Lease  time.Duration
	DryRun bool
	Log    logx.Logger
	Clock  clock.Clock
}

// Tally is how the pinholes stand after a pass.
type Tally struct{ Open, Failed int }

// Keeper remembers which pinholes are open, and keeps them to what is wanted.
//
// Only in memory. A Portical that restarts asks for everything again, which
// finds what is already open; what stopped being wanted meanwhile it cannot
// know of, and that ends with its lease.
type Keeper struct {
	deps   KeeperDeps
	places map[string]*place
	// When the gateway started, and the uptime that said so.
	started time.Time
	uptime  time.Duration
	boot    string
	// The host's addresses at the last pass.
	addresses []netip.Addr
	// Declaration problems already logged.
	reported map[string]bool
}

// NewKeeper is a keeper with nothing open.
func NewKeeper(deps KeeperDeps) *Keeper {
	longest := upnp.MaxPinholeLease * time.Second
	if deps.Lease <= 0 || deps.Lease > longest {
		deps.Lease = longest
	}
	return &Keeper{deps: deps, places: map[string]*place{}, reported: map[string]bool{}}
}

// now is the time without its monotonic reading, which stands still while the
// host sleeps. A lease does not.
func (k *Keeper) now() time.Time { return k.deps.Clock.Now().Round(0) }

// lease is what is known of a hole.
type lease struct {
	owner          string
	until, renewed time.Time
	// The gateway said it is open, the last time it was asked.
	confirmed bool
}

// place is one network pinholes are asked for from.
type place struct {
	model.Place
	// What is wanted, and by whom.
	wanted map[Port]string
	held   map[Hole]*lease
	due    time.Time
	delay  time.Duration
	// Trouble already logged.
	reported map[string]bool
}

// hurry makes the place due now.
func (p *place) hurry() { p.due, p.delay = time.Time{}, 0 }

func (p *place) wants(hole Hole) bool {
	for port := range p.wanted {
		if port.covers(hole) {
			return true
		}
	}
	return false
}

// open is whether a wanted port is open on any address. One is enough: a host
// can hold an address from a prefix that no longer leads anywhere.
func (p *place) open(port Port) bool {
	for hole, held := range p.held {
		if held.confirmed && port.covers(hole) {
			return true
		}
	}
	return false
}

func (p Port) covers(hole Hole) bool {
	return p.Port == hole.Port && p.Protocol == hole.Protocol && (!p.Address.IsValid() || p.Address == hole.Address)
}

func (p Port) hole() Hole { return Hole{Address: p.Address, Port: p.Port, Protocol: p.Protocol} }

// Pass opens and closes whatever is due. It never fails: trouble is logged,
// counted, and tried again later.
func (k *Keeper) Pass(ctx context.Context, desired source.Desired) Tally {
	k.report(desired.Errors, desired.PinholesUnknown)
	failed := len(desired.Errors)
	if desired.PinholesUnknown != nil {
		tally := k.tally()
		tally.Failed += failed + 1
		return tally
	}
	if len(desired.Pinholes) == 0 && len(k.places) == 0 {
		return Tally{Failed: failed}
	}

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	now := k.now()
	k.expire(now)
	k.want(desired.Pinholes)
	k.notice(ctx, now)

	var due []*place
	// The host is "", and so first.
	for _, name := range slices.Sorted(maps.Keys(k.places)) {
		one := k.places[name]
		if len(one.wanted)+len(one.held) == 0 {
			delete(k.places, name)
		} else if !now.Before(one.due) {
			due = append(due, one)
		}
	}
	if len(due) > 0 {
		udn, trouble := k.gateway(ctx)
		for _, one := range due {
			// Stopping, or out of time: still due, so tried next pass.
			if ctx.Err() != nil {
				break
			}
			job := k.job(one, udn, now)
			result := Result{Error: trouble}
			if trouble == "" {
				result = k.run(ctx, one, job)
			}
			k.record(one, job, result, k.now())
		}
	}
	tally := k.tally()
	tally.Failed += failed
	return tally
}

func (k *Keeper) tally() Tally {
	var tally Tally
	for _, one := range k.places {
		for port := range one.wanted {
			if one.open(port) {
				tally.Open++
			} else if !k.deps.DryRun {
				tally.Failed++
			}
		}
	}
	return tally
}

// report logs what is wrong with the declarations, once for as long as it
// stays wrong.
func (k *Keeper) report(problems []string, unknown error) {
	if unknown != nil {
		problems = append(slices.Clone(problems), "leaving pinholes as they are: "+unknown.Error())
	}
	current := map[string]bool{}
	for _, problem := range problems {
		if !k.reported[problem] && !current[problem] {
			k.deps.Log.Error("Error: " + problem)
		}
		current[problem] = true
	}
	k.reported = current
}

// expire forgets the holes whose leases have ended.
func (k *Keeper) expire(now time.Time) {
	for _, one := range k.places {
		maps.DeleteFunc(one.held, func(_ Hole, held *lease) bool { return !now.Before(held.until) })
	}
}

// want replaces what every place wants, and makes the ones that changed due.
func (k *Keeper) want(pinholes []model.DesiredPinhole) {
	wanted := map[string]map[Port]string{}
	for _, pinhole := range pinholes {
		name := pinhole.Place.Container
		if wanted[name] == nil {
			wanted[name] = map[Port]string{}
		}
		port := Port{Port: pinhole.Port, Protocol: pinhole.Protocol, Address: pinhole.Address}
		if owner := wanted[name][port]; owner == "" {
			wanted[name][port] = pinhole.Owner
		} else if owner != pinhole.Owner {
			wanted[name][port] = owner + " and " + pinhole.Owner
		}

		one, ok := k.places[name]
		if !ok {
			one = &place{Place: pinhole.Place, held: map[Hole]*lease{}, reported: map[string]bool{}}
			k.places[name] = one
		}
		if one.Place != pinhole.Place {
			one.Place = pinhole.Place
			one.hurry()
		}
	}
	for name, one := range k.places {
		same := len(one.wanted) == len(wanted[name])
		for port := range wanted[name] {
			_, had := one.wanted[port]
			same = same && had
		}
		if !same {
			one.hurry()
		}
		one.wanted = wanted[name]
	}
}

// notice makes everything due when the gateway, or only its UPnP service, has
// restarted, and so forgotten every pinhole, or this host's addresses have changed.
func (k *Keeper) notice(ctx context.Context, now time.Time) {
	again := false
	// Some gateways do not say, and some say the same thing for ever.
	if uptime, err := k.deps.Uptime(ctx); err == nil && uptime > 0 && uptime != k.uptime {
		started := now.Add(-uptime)
		again = !k.started.IsZero() && started.Sub(k.started) > restarted
		k.started, k.uptime = started, uptime
	}
	if boot := k.deps.Boot(ctx); boot != "" {
		again = again || k.boot != "" && boot != k.boot
		k.boot = boot
	}
	if again {
		k.deps.Log.Log("The gateway has restarted, opening every pinhole again")
		for _, one := range k.places {
			one.hurry()
			for _, held := range one.held {
				held.renewed = time.Time{}
			}
		}
	}

	if addresses, err := k.deps.Addresses(); err == nil && !slices.Equal(addresses, k.addresses) {
		k.addresses = addresses
		for _, one := range k.places {
			one.hurry()
		}
	}
}

// gateway is the device to look for, or why there is no point in looking.
func (k *Keeper) gateway(ctx context.Context) (udn, trouble string) {
	if k.deps.Override != "" {
		return "", ""
	}
	found, err := k.deps.Describe(ctx)
	switch {
	case err != nil:
		return "", err.Error()
	case found.Firewall == "":
		return "", NoService
	}
	return found.UDN, ""
}

func (k *Keeper) job(one *place, udn string, now time.Time) Job {
	job := Job{
		Root: k.deps.Root, UDN: udn, Override: k.deps.Override,
		Facing: k.deps.HostAddress, Lease: int(k.deps.Lease / time.Second), DryRun: k.deps.DryRun,
	}
	if one.Container != "" {
		job.Facing, job.Wait = one.Address, containerWait
	}
	job.Open = slices.SortedFunc(maps.Keys(one.wanted), func(a, b Port) int { return compare(a.hole(), b.hole()) })
	for _, hole := range slices.SortedFunc(maps.Keys(one.held), compare) {
		switch held := one.held[hole]; {
		case !one.wants(hole):
			job.Close = append(job.Close, hole)
		// A short lease is due again at half, and must not look fresh then.
		case held.confirmed && now.Sub(held.renewed) < min(fresh, k.deps.Lease/4):
			job.Fresh = append(job.Fresh, hole)
		}
	}
	return job
}

func compare(a, b Hole) int {
	return cmp.Or(a.Address.Compare(b.Address), cmp.Compare(a.Port, b.Port), strings.Compare(string(a.Protocol), string(b.Protocol)))
}

func (k *Keeper) run(ctx context.Context, one *place, job Job) Result {
	switch {
	case one.Container == "":
		return k.deps.Host(ctx, job)
	case k.deps.Container == nil:
		return Result{Error: "there is no Docker to reach the container's network through"}
	case k.deps.DryRun:
		// Finding its addresses would start a container.
		for _, port := range job.Open {
			k.deps.Log.Log(fmt.Sprintf("Opening pinhole %s for %s on its own addresses", port.hole(), one.wanted[port]))
		}
		return Result{}
	}
	return k.deps.Container(ctx, one.Container, job)
}

// record takes in what a job did, says what is new, and decides when this
// place is next due.
func (k *Keeper) record(one *place, job Job, result Result, now time.Time) {
	owner := func(hole Hole) string {
		for _, port := range job.Open {
			if port.covers(hole) {
				return one.wanted[port]
			}
		}
		if held := one.held[hole]; held != nil {
			return held.owner
		}
		return cmp.Or(one.Container, "this host")
	}

	// What is open on an address that has gone is no use to anyone, though it
	// is kept, to be closed if the address returns. Not one a service is bound
	// to, which need not be among the stable ones: that answers for itself.
	if result.Error == "" {
		for hole, held := range one.held {
			_, bound := one.wanted[Port{Port: hole.Port, Protocol: hole.Protocol, Address: hole.Address}]
			if !bound && !slices.Contains(result.Addresses, hole.Address) {
				held.confirmed = false
			}
		}
	}

	for _, hole := range result.Opened {
		if held := one.held[hole]; held == nil || !held.confirmed {
			done := "Opened"
			if k.deps.DryRun {
				done = "Opening"
			}
			k.deps.Log.Log(fmt.Sprintf("%s pinhole %s for %s on %s", done, hole, owner(hole), hole.Address))
		}
		if !k.deps.DryRun {
			one.held[hole] = &lease{owner: owner(hole), until: now.Add(k.deps.Lease), renewed: now, confirmed: true}
		}
	}
	for _, hole := range result.Closed {
		k.deps.Log.Log(fmt.Sprintf("Closed pinhole %s for %s on %s", hole, owner(hole), hole.Address))
		delete(one.held, hole)
	}

	failures := result.Failed
	if result.Error != "" {
		for _, port := range job.Open {
			failures = append(failures, Failure{Hole: port.hole(), Error: result.Error})
		}
		for _, hole := range job.Close {
			failures = append(failures, Failure{Hole: hole, Error: result.Error})
		}
	}
	// One that could not be renewed is not known to be open any more.
	for _, failure := range failures {
		about := Port{Port: failure.Hole.Port, Protocol: failure.Hole.Protocol, Address: failure.Hole.Address}
		for hole, held := range one.held {
			if about.covers(hole) && !slices.Contains(job.Fresh, hole) {
				held.confirmed = false
			}
		}
	}

	trouble := map[string]bool{}
	refused := len(failures) > 0
	for _, failure := range failures {
		hole := failure.Hole
		refused = refused && failure.Code == upnp.NotAuthorised
		closing := slices.Contains(job.Close, hole)
		// It may be open all the same, and then has to be closed one day.
		if failure.Uncertain && !closing && one.held[hole] == nil {
			one.held[hole] = &lease{owner: owner(hole), until: now.Add(k.deps.Lease)}
		}

		var message string
		switch {
		case closing:
			message = fmt.Sprintf("Could not close pinhole %s for %s on %s: %s. Portical tries again until its lease ends at %s",
				hole, owner(hole), hole.Address, failure.Error, one.held[hole].until.Format("15:04 on 2 January"))
		case one.reaches(job, hole):
			// Open on another address, which is all that was promised.
			continue
		default:
			message = fmt.Sprintf("Could not open pinhole %s for %s: %s", hole, owner(hole), failure.Error)
			if failure.Code == upnp.NotAuthorised && hole.Port < 1024 {
				message += ". miniupnpd, which OpenWrt uses, never opens a pinhole below port 1024"
			}
		}
		if !one.reported[message] && !trouble[message] {
			k.deps.Log.Error("  FAILED: " + message)
		}
		trouble[message] = true
	}
	one.reported = trouble

	// Sooner than refresh for a short lease, which has to last until then.
	longest := min(refresh, k.deps.Lease/2)
	switch {
	case len(failures) == 0:
		one.delay = 0
		one.due = now.Add(longest)
	case refused:
		// The gateway's mind is made up.
		one.due = now.Add(longest)
	default:
		one.delay = min(max(firstRetry, 2*one.delay), longest)
		one.due = now.Add(one.delay)
	}
}

// reaches is whether the port a failed hole was for is open all the same.
func (p *place) reaches(job Job, hole Hole) bool {
	for _, port := range job.Open {
		if port.covers(hole) && p.open(port) {
			return true
		}
	}
	return false
}

// Cleanup closes every pinhole it can in a few seconds. The rest end with
// their leases.
func (k *Keeper) Cleanup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	now := k.now()
	k.expire(now)
	k.want(nil)

	var holding []*place
	for _, name := range slices.Sorted(maps.Keys(k.places)) {
		if one := k.places[name]; len(one.held) > 0 {
			holding = append(holding, one)
		}
	}
	if len(holding) == 0 {
		return
	}
	udn, trouble := k.gateway(ctx)
	jobs, results := make([]Job, len(holding)), make([]Result, len(holding))
	var wg sync.WaitGroup
	for i, one := range holding {
		jobs[i], results[i] = k.job(one, udn, now), Result{Error: trouble}
		if trouble == "" {
			wg.Go(func() { results[i] = k.run(ctx, one, jobs[i]) })
		}
	}
	wg.Wait()
	for i, one := range holding {
		k.record(one, jobs[i], results[i], now)
	}
}
