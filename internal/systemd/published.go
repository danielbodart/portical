package systemd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/danielbodart/gokit/sockdiag"
	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/pinhole"
	"github.com/danielbodart/portical/internal/rules"
	"github.com/danielbodart/portical/internal/source"
)

type sockets struct {
	listeners []sockdiag.Listener
	low, high int
}

// listening is the host's sockets, read once for every unit in a pass that
// asks for `published`.
//
// Sockets listed without their cgroups (sockdiag.ErrUnknownCgroups) are not a
// failure: the pass goes on without `published`, and says why, as only failing
// to list the sockets at all should stop it.
func (s *Source) listening(ctx context.Context, warnings *[]string) (*sockets, error) {
	listeners, listed := s.sockets.Listening(ctx)
	unknown := errors.Is(listed, sockdiag.ErrUnknownCgroups)
	if listed != nil && !unknown {
		return nil, fmt.Errorf("listing listening sockets: %w", listed)
	}
	low, high, err := s.ephemeral()
	if err != nil {
		return nil, err
	}
	if unknown {
		*warnings = append(*warnings, "'published' cannot tell which unit owns a socket and forwards nothing: "+listed.Error())
	}
	return &sockets{listeners: listeners, low: low, high: high}, nil
}

// published is the rules `published` stands for: what the unit is listening
// on, counting the sockets of a .socket unit that activates it.
func (s *Source) published(ctx context.Context, unit Unit, open *sockets) ([]model.Rule, error) {
	groups, err := s.groups(ctx, unit)
	if err != nil {
		return nil, err
	}
	return listening(open, groups, s.options.HostAddress), nil
}

// groups is the cgroups a unit's sockets can be in.
func (s *Source) groups(ctx context.Context, unit Unit) ([]string, error) {
	var groups []string
	for _, name := range append([]string{unit.Name}, unit.TriggeredBy...) {
		group, err := s.bus.ControlGroup(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		// A unit with no cgroup, "", claims nothing: sockdiag.Listener.Within
		// never matches an empty group.
		groups = append(groups, group)
	}
	return groups, nil
}

// pinholes adds the pinholes a unit declares, or says why they cannot be
// worked out.
func (s *Source) pinholes(ctx context.Context, want wanted, open *sockets, desired *source.Desired) error {
	add := func(port int, protocol model.Protocol, address netip.Addr) {
		desired.Pinholes = append(desired.Pinholes, model.DesiredPinhole{Port: port, Protocol: protocol, Owner: want.unit.Name, Address: address})
	}
	named := map[string]bool{}
	for _, rule := range want.pinholes.Rules {
		named[rule.Identity()] = true
		add(rule.InternalPort, rule.Protocol, netip.Addr{})
	}
	if !want.pinholes.Published {
		return nil
	}

	groups, err := s.groups(ctx, want.unit)
	if err != nil {
		return err
	}
	found := listeningIPv6(open, groups)
	// A unit not listening at all has probably yet to start to. One that only
	// takes IPv4 never will be reachable, and looks as if it should be.
	if len(found) == 0 && len(listening(open, groups, s.options.HostAddress)) > 0 {
		desired.Errors = append(desired.Errors, want.unit.Name+": 'published' finds it listening over IPv4 only - opening nothing for it")
	}
	for _, listener := range found {
		if !named[model.Identity(model.Protocol(listener.Protocol), listener.Port)] {
			address := listener.Address
			if address.IsUnspecified() {
				address = netip.Addr{}
			}
			add(listener.Port, model.Protocol(listener.Protocol), address)
		}
	}
	return nil
}

// listeningIPv6 is the sockets in any of these cgroups that the internet
// could reach over IPv6: on every address, v6only or not, or on a public one.
// Ephemeral UDP ports are left out for listening's reason.
func listeningIPv6(open *sockets, groups []string) []sockdiag.Listener {
	var found []sockdiag.Listener
	for _, listener := range open.listeners {
		address := listener.Address
		if !listener.Within(groups...) || listener.Interface != 0 || address.Zone() != "" {
			continue
		}
		if !(address.Is6() && address.IsUnspecified()) && !pinhole.Public(address) {
			continue
		}
		if listener.Protocol == sockdiag.UDP && listener.Port >= open.low && listener.Port <= open.high {
			continue
		}
		// Several sockets can share a port, with SO_REUSEPORT.
		if !slices.ContainsFunc(found, func(other sockdiag.Listener) bool {
			return other.Port == listener.Port && other.Protocol == listener.Protocol && other.Address == address
		}) {
			found = append(found, listener)
		}
	}
	return found
}

// listening is the rules for the sockets in any of these cgroups, or beneath
// one.
//
// Beneath, because a service may put its workers in sub-cgroups of its own.
// UDP sockets on ephemeral ports are left out: every unconnected UDP socket is
// listed, and a service's client sockets - a resolver, a game server
// registering with a master list - sit there and must not be forwarded.
func listening(open *sockets, groups []string, hostAddress string) []model.Rule {
	host, _ := netip.ParseAddr(hostAddress)
	var found []model.Rule

	for _, listener := range open.listeners {
		if !listener.Within(groups...) || !reachable(listener, host) {
			continue
		}
		if listener.Protocol == sockdiag.UDP && listener.Port >= open.low && listener.Port <= open.high {
			continue
		}
		found = append(found, model.Rule{ExternalPort: listener.Port, InternalPort: listener.Port, Protocol: model.Protocol(listener.Protocol)})
	}

	return rules.Collapse(found)
}

// reachable is whether the gateway's traffic could reach this socket.
//
// Wildcards, and the host's own address. An IPv6 wildcard counts unless the
// socket is v6only, because otherwise it takes IPv4 as well, which is Linux's
// default. Loopback, other specific addresses and anything bound to an
// interface (127.0.0.53%lo) cannot be what a forward is for.
func reachable(listener sockdiag.Listener, host netip.Addr) bool {
	address := listener.Address
	switch {
	case listener.Interface != 0 || address.Zone() != "":
		return false
	case address.Is4() && address.IsUnspecified():
		return true
	case address.IsUnspecified():
		return !listener.V6Only
	}
	return host.IsValid() && address.Unmap() == host.Unmap()
}

// The kernel's own default, for a host that will not say.
const (
	defaultEphemeralLow  = 32768
	defaultEphemeralHigh = 60999
)

// EphemeralPorts is the kernel's range for ports it picks itself, inclusive,
// from /proc/sys/net/ipv4/ip_local_port_range, or the kernel's default where
// that cannot be read.
func EphemeralPorts() (low, high int, err error) {
	return ephemeralPorts(os.DirFS("/proc/sys/net/ipv4"))
}

func ephemeralPorts(proc fs.FS) (low, high int, err error) {
	data, err := fs.ReadFile(proc, "ip_local_port_range")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return defaultEphemeralLow, defaultEphemeralHigh, nil
	}
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 2 {
		low, lowErr := strconv.Atoi(fields[0])
		high, highErr := strconv.Atoi(fields[1])
		if lowErr == nil && highErr == nil && low >= 1 && low <= high && high <= rules.MaxPort {
			return low, high, nil
		}
	}
	return 0, 0, fmt.Errorf("cannot read ip_local_port_range '%s'", strings.TrimSpace(string(data)))
}
