// Package pinhole opens ports through the gateway's IPv6 firewall, and keeps
// them open for as long as something wants them.
//
// Nothing here is like a port forward. There is no table to read back, so
// what is open has to be remembered; and a gateway opens a pinhole only for
// the address that asks, so the asking has to be done from the network the
// service is in. Local is that: the same work, whether this process does it
// for the host or a helper does it inside a container's network.
package pinhole

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/upnp"
)

// JobTimeout bounds one Job.
const JobTimeout = 20 * time.Second

// connectTimeout bounds each connection to the gateway, so that an address
// with no path to it - left from a prefix the ISP took back - fails quickly.
const connectTimeout = 3 * time.Second

// NoService is what a gateway without pinholes is reported as.
const NoService = "this gateway offers no IPv6 pinhole service (WANIPv6FirewallControl:1). " +
	"On OpenWrt, set igdv1 to 0 and ipv6_disable to 0 in /etc/config/upnpd"

// Port is a port to open: on one address, or with a zero Address on every
// stable public one.
type Port struct {
	Port     int
	Protocol model.Protocol
	Address  netip.Addr
}

// Hole is one pinhole, as the gateway knows it.
type Hole struct {
	Address  netip.Addr
	Port     int
	Protocol model.Protocol
}

func (h Hole) String() string { return fmt.Sprintf("%d/%s", h.Port, h.Protocol) }

// Job is what to open and close from one network. It crosses into a helper
// container as JSON.
type Job struct {
	// The gateway's device description, as found over IPv4, and its identity.
	Root, UDN string
	// The description's URL over IPv6, when the user named one.
	Override string
	// An address on the interface that faces the gateway.
	Facing string
	// Seconds.
	Lease int
	// Seconds to wait for a stable address: a container that has just started
	// may not have been given one yet.
	Wait int
	// Find the gateway, and change nothing.
	DryRun bool
	Open   []Port
	// Holes renewed recently enough to leave alone.
	Fresh []Hole
	Close []Hole
}

// Failure is a hole that could not be opened or closed.
type Failure struct {
	Hole Hole
	// The gateway's own code, or 0 when it gave none.
	Code  int
	Error string
	// It was asked for and nothing came back, so it may be open.
	Uncertain bool
}

// Result is what a Job did - or in a dry run, would have done.
type Result struct {
	// The stable public addresses of this network.
	Addresses []netip.Addr
	Opened    []Hole
	Closed    []Hole
	Failed    []Failure
	// Why nothing could be tried at all.
	Error string
}

// Local does jobs from the network this process is in.
type Local struct {
	// Rooted at /, for /proc/net.
	Files fs.FS
	// The interface that has an address, or "".
	Interface func(address netip.Addr) string
	// How the gateway is reached from one of this network's addresses.
	Transport func(source netip.Addr) http.RoundTripper
}

// From is a transport whose every connection comes from source.
//
// The kernel would choose a privacy address, and a pinhole for any address
// but the one asking is refused. Never through a proxy, for the same reason.
func From(source netip.Addr) http.RoundTripper {
	dialer := &net.Dialer{Timeout: connectTimeout, LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, 0))}
	return &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp6", address)
		},
	}
}

// network is what a job has to work with.
type network struct {
	present []netip.Addr
	stable  []netip.Addr
	routers []router
	devices []string
}

// look reads the interface that has the facing address. When none does, every
// interface with an IPv6 default route stands in for it.
func (l Local) look(facing string) (network, error) {
	var found network
	hops, err := routers(l.Files)
	if err != nil {
		return found, err
	}
	held, err := addresses(l.Files)
	if err != nil {
		return found, err
	}
	if parsed, err := netip.ParseAddr(facing); err == nil {
		if device := l.Interface(parsed); device != "" {
			found.devices = []string{device}
		}
	}
	if found.devices == nil {
		for _, hop := range hops {
			if !slices.Contains(found.devices, hop.device) {
				found.devices = append(found.devices, hop.device)
			}
		}
	}
	for _, hop := range hops {
		if slices.Contains(found.devices, hop.device) {
			found.routers = append(found.routers, hop)
		}
	}
	for _, one := range held {
		if !slices.Contains(found.devices, one.device) {
			continue
		}
		found.present = append(found.present, one.Addr)
		if one.stable() {
			found.stable = append(found.stable, one.Addr)
		}
	}
	return found, nil
}

// Addresses is the stable public addresses of the interface that has the
// facing address.
func (l Local) Addresses(facing string) ([]netip.Addr, error) {
	found, err := l.look(facing)
	return found.stable, err
}

// Run does a job. Every address works alone: one with no path to the gateway
// neither stops nor delays the rest.
func (l Local) Run(ctx context.Context, job Job) Result {
	ctx, cancel := context.WithTimeout(ctx, JobTimeout)
	defer cancel()

	here, err := l.await(ctx, job)
	if err != nil {
		return Result{Error: err.Error()}
	}
	result := Result{Addresses: here.stable}

	work := map[netip.Addr]*share{}
	for _, address := range here.present {
		work[address] = &share{}
	}
	fail := func(hole Hole, reason string) {
		result.Failed = append(result.Failed, Failure{Hole: hole, Error: reason})
	}
	for _, port := range job.Open {
		targets := here.stable
		if port.Address.IsValid() {
			targets = []netip.Addr{port.Address}
		} else if len(targets) == 0 {
			fail(Hole{Port: port.Port, Protocol: port.Protocol}, noAddress(here.devices))
		}
		for _, address := range targets {
			hole := Hole{Address: address, Port: port.Port, Protocol: port.Protocol}
			mine, ok := work[address]
			switch {
			case !ok:
				fail(hole, fmt.Sprintf("%s is not an address of %s", address, strings.Join(here.devices, " or ")))
			case !slices.Contains(job.Fresh, hole) && !slices.Contains(mine.open, hole):
				mine.open = append(mine.open, hole)
			}
		}
	}
	for _, hole := range job.Close {
		if mine, ok := work[hole.Address]; ok {
			mine.close = append(mine.close, hole)
		} else {
			fail(hole, fmt.Sprintf("%s has gone, and only it can close its pinholes", hole.Address))
		}
	}

	var wg sync.WaitGroup
	for address, mine := range work {
		if len(mine.open)+len(mine.close) > 0 {
			wg.Go(func() { l.from(ctx, address, job, here.routers, mine) })
		}
	}
	wg.Wait()
	// In address order, so that what is said does not change between passes.
	for _, address := range here.present {
		mine := work[address]
		result.Opened = append(result.Opened, mine.result.Opened...)
		result.Closed = append(result.Closed, mine.result.Closed...)
		result.Failed = append(result.Failed, mine.result.Failed...)
	}
	return result
}

func noAddress(devices []string) string {
	if len(devices) == 0 {
		return "there is no IPv6 default route here"
	}
	return "there is no stable public IPv6 address on " + strings.Join(devices, " or ")
}

// await looks until there is a stable address, or the job will wait no more.
func (l Local) await(ctx context.Context, job Job) (network, error) {
	deadline := time.Now().Add(time.Duration(job.Wait) * time.Second)
	for {
		found, err := l.look(job.Facing)
		if err != nil || len(found.stable) > 0 || len(job.Open) == 0 || !time.Now().Before(deadline) {
			return found, err
		}
		select {
		case <-ctx.Done():
			return found, nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// share is one address's part of a job, and what came of it.
type share struct {
	open, close []Hole
	result      Result
}

func (l Local) from(ctx context.Context, source netip.Addr, job Job, hops []router, mine *share) {
	client := &http.Client{
		Transport: l.Transport(source), Timeout: upnp.RequestTimeout,
		// The gateway is the device that was found, not one it points at.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	control, err := find(ctx, client, job, hops)
	firewall := upnp.NewFirewall(client, control)

	// Once the gateway has not answered, nothing more is asked of it from
	// here: each request would only wait as long again.
	try := func(holes []Hole, done *[]Hole, ask func(Hole) error) {
		for _, hole := range holes {
			if err != nil {
				mine.result.Failed = append(mine.result.Failed, Failure{Hole: hole, Error: err.Error()})
				continue
			}
			if job.DryRun {
				*done = append(*done, hole)
				continue
			}
			asked := ask(hole)
			if asked == nil {
				*done = append(*done, hole)
				continue
			}
			failure := Failure{Hole: hole, Error: asked.Error()}
			var refused *upnp.Error
			if errors.As(asked, &refused) {
				failure.Code = refused.Code
			} else {
				failure.Uncertain = true
				err = asked
			}
			mine.result.Failed = append(mine.result.Failed, failure)
		}
	}
	try(mine.open, &mine.result.Opened, func(hole Hole) error {
		_, err := firewall.Open(ctx, hole.Address, hole.Port, hole.Protocol, job.Lease)
		return err
	})
	try(mine.close, &mine.result.Closed, func(hole Hole) error {
		return firewall.Close(ctx, hole.Address, hole.Port, hole.Protocol)
	})
}

// find is where the gateway takes pinhole requests over IPv6.
//
// The default route's next hop, at the port and path the description has over
// IPv4, and believed only when it is the same device: a network can have two
// routers, and a pinhole in the wrong one opens nothing.
func find(ctx context.Context, client *http.Client, job Job, hops []router) (string, error) {
	var candidates []string
	root, err := url.Parse(job.Root)
	if err != nil {
		return "", err
	}
	overIPv6 := func(host string) bool {
		parsed, err := netip.ParseAddr(host)
		return err == nil && parsed.Is6() && !parsed.Is4In6()
	}
	switch {
	case job.Override != "":
		candidates = []string{job.Override}
	case overIPv6(root.Hostname()):
		candidates = []string{job.Root}
	default:
		port := root.Port()
		if port == "" {
			port = "80"
		}
		for _, hop := range hops {
			there := *root
			there.Host = net.JoinHostPort(hop.String(), port)
			candidates = append(candidates, there.String())
		}
	}
	if len(candidates) == 0 {
		return "", errors.New("there is no IPv6 default route to find the gateway by")
	}

	var failures []error
	for _, candidate := range candidates {
		found, err := upnp.Describe(ctx, client, candidate)
		switch {
		case err != nil:
			failures = append(failures, fmt.Errorf("the gateway did not answer over IPv6: %w", err))
		case job.Override == "" && found.UDN != job.UDN:
			failures = append(failures, fmt.Errorf("%s is a different device from %s", candidate, job.Root))
		case found.Firewall == "":
			failures = append(failures, errors.New(NoService))
		default:
			return found.Firewall, nil
		}
	}
	return "", errors.Join(failures...)
}
