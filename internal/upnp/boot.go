package upnp

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// BootTimeout is how long BootID waits for an answer.
const BootTimeout = 2 * time.Second

var bootHeader = regexp.MustCompile(`(?im)^bootid\.upnp\.org:[ \t]*(\d+)`)

// BootID is the number the gateway at location gives itself each time its
// UPnP service starts, or "" when it does not say.
//
// Uptime is not enough: OpenWrt has miniupnpd report the router's own, which a
// restart of miniupnpd alone does not change. Only SSDP carries this. It is
// asked of the one address rather than searched for, so a host's firewall
// takes the answer for the reply it is.
func BootID(ctx context.Context, location string) string {
	parsed, err := url.Parse(location)
	if err != nil {
		return ""
	}
	return bootID(ctx, net.JoinHostPort(parsed.Hostname(), strconv.Itoa(ssdp.Port)), BootTimeout)
}

func bootID(ctx context.Context, address string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Connected, so nothing else on the network can answer for it.
	socket, err := (&net.Dialer{}).DialContext(ctx, "udp", address)
	if err != nil {
		return ""
	}
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	defer socket.Close()

	// Either version of gateway will do, and one answers to one or both.
	for _, target := range Targets {
		fmt.Fprintf(socket, "M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: %s\r\n\r\n", address, target)
	}
	buffer := make([]byte, 8192)
	for {
		n, err := socket.Read(buffer)
		if err != nil {
			return ""
		}
		if match := bootHeader.FindSubmatch(buffer[:n]); match != nil {
			return string(match[1])
		}
	}
}
