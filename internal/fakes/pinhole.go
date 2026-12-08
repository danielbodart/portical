package fakes

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danielbodart/portical/internal/model"
)

// UDN is the fake gateway's identity, at whichever address it is reached.
const UDN = "uuid:1b2449a8-0000-4a7a-8c03-747a663c21ed"

const pinholeService = `<service>
            <serviceType>urn:schemas-upnp-org:service:WANIPv6FirewallControl:1</serviceType>
            <serviceId>urn:upnp-org:serviceId:WANIPv6Firewall1</serviceId>
            <controlURL>/ctl/IP6FCtl</controlURL>
          </service>`

// Pinhole is a port open through the fake gateway's IPv6 firewall.
type Pinhole struct {
	ID       int
	Address  string
	Port     int
	Protocol model.Protocol
	Lease    int
}

func (p Pinhole) same(other Pinhole) bool {
	return p.Address == other.Address && p.Port == other.Port && p.Protocol == other.Protocol
}

// Pinholes is a copy of what is open.
func (g *Gateway) Pinholes() []Pinhole {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.pinholes)
}

// SetUptime changes how long the gateway says it has been up.
func (g *Gateway) SetUptime(uptime time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.uptime = uptime
}

// Restart is the router losing power: everything goes, and ids start again.
func (g *Gateway) Restart() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mappings, g.pinholes, g.ghosts = nil, nil, nil
	g.lastID, g.uptime = 0, 0
}

// Flush is the router's firewall being reloaded behind miniupnpd's back: the
// pinholes go, and it does not notice until it fails to replace one. Seen of
// 2.3.9 and 2.3.10.
func (g *Gateway) Flush() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ghosts, g.pinholes = g.pinholes, nil
}

func (g *Gateway) addPinhole(field func(string) string, requester string) (int, string) {
	port, err := strconv.Atoi(field("InternalPort"))
	if err != nil {
		return fault(402)
	}
	lease, err := strconv.Atoi(field("LeaseTime"))
	if err != nil || lease < 1 || lease > 86400 {
		return fault(402)
	}
	protocol, ok := map[string]model.Protocol{"6": model.TCP, "17": model.UDP}[field("Protocol")]
	if !ok {
		return fault(705)
	}
	wanted := Pinhole{Address: field("InternalClient"), Port: port, Protocol: protocol, Lease: lease}
	if wanted.Address != requester || port < 1024 {
		return fault(606)
	}

	stale := slices.ContainsFunc(g.ghosts, wanted.same)
	g.ghosts = nil
	if stale {
		return fault(701)
	}
	if index := slices.IndexFunc(g.pinholes, wanted.same); index >= 0 {
		g.pinholes[index].Lease = lease
		wanted.ID = g.pinholes[index].ID
	} else {
		g.lastID++
		wanted.ID = g.lastID
		g.pinholes = append(g.pinholes, wanted)
	}
	return http.StatusOK, envelope("AddPinholeResponse", "UniqueID", strconv.Itoa(wanted.ID))
}

func (g *Gateway) deletePinhole(field func(string) string, requester string) (int, string) {
	id, err := strconv.Atoi(field("UniqueID"))
	index := slices.IndexFunc(g.pinholes, func(p Pinhole) bool { return p.ID == id })
	// 402 for an id it does not have, not the specification's 704.
	if err != nil || index < 0 {
		return fault(402)
	}
	if g.pinholes[index].Address != requester {
		return fault(606)
	}
	g.pinholes = slices.Delete(g.pinholes, index, index+1)
	return http.StatusOK, envelope("DeletePinholeResponse")
}
