package upnp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/danielbodart/portical/internal/model"
	"github.com/danielbodart/portical/internal/xml"
)

// FirewallService is the service that opens pinholes: ports let through the
// gateway's IPv6 firewall, with nothing rewritten.
const FirewallService = "urn:schemas-upnp-org:service:WANIPv6FirewallControl:1"

// Codes a pinhole's fate turns on.
const (
	// NotAuthorised is asking for an address other than one's own, or, of
	// miniupnpd, for a port below 1024.
	NotAuthorised = 606
	// PinholeSpaceExhausted is also miniupnpd finding its rules gone - see
	// Firewall.Open.
	PinholeSpaceExhausted = 701
	NoSuchPinhole         = 704
)

// MaxPinholeLease is the longest lease a pinhole can have, in seconds. There
// is no pinhole that never expires.
const MaxPinholeLease = 86400

// closingLease is the lease a pinhole is given on its way out, so that one
// whose delete is lost still ends soon.
const closingLease = 60

// Description is what a device description says about pinholes.
type Description struct {
	// The device's own identity, the same whichever address it is read from.
	UDN string
	// Where pinholes are asked for, or "" when the device offers none.
	Firewall string
}

// Describe reads the device description at location.
//
// The firewall is always at location's own host, whatever the description
// says. A pinhole has to be asked for over IPv6, and a URLBase naming the
// gateway's IPv4 address would quietly take the request there, to be refused.
func Describe(ctx context.Context, client *http.Client, location string) (Description, error) {
	description, err := fetch(ctx, client, location)
	if err != nil {
		return Description{}, err
	}
	udn, _ := xml.Text(description, "UDN")
	found := Description{UDN: strings.TrimSpace(udn)}

	control, err := controlURL(description, location, FirewallService)
	if err != nil || control == nil {
		return found, err
	}
	request, err := http.NewRequest(http.MethodGet, location, nil)
	if err != nil {
		return Description{}, err
	}
	port := control.Port()
	if port == "" {
		port = "80"
	}
	control.Host = net.JoinHostPort(request.URL.Hostname(), port)
	found.Firewall = control.String()
	return found, nil
}

// Firewall is a gateway's IPv6 firewall. Its client has to ask from the
// address each pinhole names.
//
// No UniqueID is ever kept. They start again from 1 when miniupnpd does, so
// one from before would name somebody else's pinhole. Nor is a pinhole ever
// looked up by one: miniupnpd answers for an id it does not have with
// whatever was in memory.
type Firewall struct{ client *Client }

// NewFirewall is the firewall at a Description's URL.
func NewFirewall(client *http.Client, controlURL string) *Firewall {
	return &Firewall{client: New(client, controlURL, FirewallService)}
}

// Open opens a pinhole, or gives one that is already open a new lease, and
// returns its UniqueID.
func (f *Firewall) Open(ctx context.Context, address netip.Addr, port int, protocol model.Protocol, lease int) (int, error) {
	id, err := f.add(ctx, address, port, protocol, lease)
	// Once more, at once. When something else flushed the firewall - on
	// OpenWrt, any reload of it - miniupnpd still believes in the rule, fails
	// to replace it and says there is no room. Failing is what makes it look
	// again, so the second request opens the pinhole.
	var refused *Error
	if errors.As(err, &refused) && refused.Code == PinholeSpaceExhausted {
		id, err = f.add(ctx, address, port, protocol, lease)
	}
	return id, err
}

func (f *Firewall) add(ctx context.Context, address netip.Addr, port int, protocol model.Protocol, lease int) (int, error) {
	number := "6"
	if protocol == model.UDP {
		number = "17"
	}
	// In the specification's order, as for AddPortMapping.
	response, err := f.client.call(ctx, "AddPinhole",
		argument{"RemoteHost", ""},
		argument{"RemotePort", "0"},
		argument{"InternalClient", address.String()},
		argument{"InternalPort", strconv.Itoa(port)},
		argument{"Protocol", number},
		argument{"LeaseTime", strconv.Itoa(lease)},
	)
	if err != nil {
		return 0, err
	}
	text, _ := xml.Text(response, "UniqueID")
	id, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return 0, fmt.Errorf("AddPinhole gave an unreadable UniqueID %q", text)
	}
	return id, nil
}

// Close closes a pinhole, and succeeds when it was already gone.
//
// Asking for it again is the only way to learn its id for certain - see
// Firewall.
func (f *Firewall) Close(ctx context.Context, address netip.Addr, port int, protocol model.Protocol) error {
	id, err := f.Open(ctx, address, port, protocol, closingLease)
	if err != nil {
		return err
	}
	_, err = f.client.call(ctx, "DeletePinhole", argument{"UniqueID", strconv.Itoa(id)})
	var refused *Error
	if errors.As(err, &refused) && refused.Code == NoSuchPinhole {
		return nil
	}
	return err
}

// Status is whether the firewall is on, and whether it allows pinholes.
func (f *Firewall) Status(ctx context.Context) (enabled, allowed bool, err error) {
	response, err := f.client.call(ctx, "GetFirewallStatus")
	if err != nil {
		return false, false, err
	}
	yes := func(name string) bool {
		value, _ := xml.Text(response, name)
		value = strings.ToLower(strings.TrimSpace(value))
		return value == "1" || value == "true" || value == "yes"
	}
	return yes("FirewallEnabled"), yes("InboundPinholeAllowed"), nil
}
