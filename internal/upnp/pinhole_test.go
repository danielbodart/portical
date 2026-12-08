package upnp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/danielbodart/gokit/httpx"
	"github.com/danielbodart/portical/internal/fakes"
	"github.com/danielbodart/portical/internal/model"
)

const rootOverIPv6 = "http://[fe80::1%25eth1]:5000/rootDesc.xml"

var (
	asking  = netip.MustParseAddr("2001:db8::5")
	another = netip.MustParseAddr("2001:db8::6")
)

// firewall is the fake gateway's, asked from the given address.
func firewall(t *testing.T, fake *fakes.Gateway, from netip.Addr) *Firewall {
	t.Helper()
	client := &http.Client{Transport: httpx.HandlerTransport(fake.From(from.String()))}
	found, err := Describe(ctx, client, rootOverIPv6)
	if err != nil {
		t.Fatal(err)
	}
	return NewFirewall(client, found.Firewall)
}

func open(t *testing.T, f *Firewall, address netip.Addr, port int) int {
	t.Helper()
	id, err := f.Open(ctx, address, port, model.TCP, MaxPinholeLease)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func assertPinholes(t *testing.T, fake *fakes.Gateway, want ...fakes.Pinhole) {
	t.Helper()
	if got := fake.Pinholes(); len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDescribeFindsTheDeviceAndItsFirewall(t *testing.T) {
	fake := fakes.NewGateway(fakes.Quirks{Pinholes: true})
	got, err := Describe(ctx, fake.Client(), rootOverIPv6)
	want := Description{UDN: fakes.UDN, Firewall: "http://[fe80::1%25eth1]:5000/ctl/IP6FCtl"}
	if err != nil || got != want {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestDescribeSaysWhenThereIsNoFirewallService(t *testing.T) {
	got, err := Describe(ctx, fakes.NewGateway(fakes.Quirks{}).Client(), fakes.RootURL)
	if err != nil || got != (Description{UDN: fakes.UDN}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Following an IPv4 URLBase would ask over IPv4, which is always refused.
func TestDescribeStaysOnTheAddressItAskedWhateverURLBaseSays(t *testing.T) {
	client := serving(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<root><URLBase>http://10.0.0.1:49152/</URLBase><UDN>uuid:1</UDN><service>
			<serviceType>%s</serviceType><controlURL>/ctl/6</controlURL></service></root>`, FirewallService)
	})
	got, err := Describe(ctx, client, "http://[2001:db8::1]:5000/rootDesc.xml")
	if err != nil || got.Firewall != "http://[2001:db8::1]:49152/ctl/6" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestOpenSendsTheSpecificationsArgumentsInOrder(t *testing.T) {
	var body string
	client := serving(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body = string(data)
		io.WriteString(w, "<UniqueID> 7 </UniqueID>")
	})
	id, err := NewFirewall(client, "http://[2001:db8::1]/c").Open(ctx, asking, 19132, model.UDP, 3600)
	if err != nil || id != 7 {
		t.Errorf("got %d, %v", id, err)
	}
	want := "<RemoteHost></RemoteHost><RemotePort>0</RemotePort><InternalClient>2001:db8::5</InternalClient>" +
		"<InternalPort>19132</InternalPort><Protocol>17</Protocol><LeaseTime>3600</LeaseTime>"
	if !strings.Contains(body, want) {
		t.Errorf("got %s", body)
	}
}

func TestOpeningAPinholeAgainKeepsIt(t *testing.T) {
	fake := fakes.NewGateway(fakes.Quirks{Pinholes: true})
	f := firewall(t, fake, asking)
	if first, second := open(t, f, asking, 8080), open(t, f, asking, 8080); first != second {
		t.Errorf("got %d then %d", first, second)
	}
	assertPinholes(t, fake, fakes.Pinhole{ID: 1, Address: "2001:db8::5", Port: 8080, Protocol: model.TCP, Lease: MaxPinholeLease})
}

func TestOpenAsksAgainWhenTheFirewallWasFlushed(t *testing.T) {
	fake := fakes.NewGateway(fakes.Quirks{Pinholes: true})
	f := firewall(t, fake, asking)
	open(t, f, asking, 8080)
	fake.Flush()
	fake.ClearActions()
	open(t, f, asking, 8080)
	if len(fake.Pinholes()) != 1 || fake.Received("AddPinhole") != 2 {
		t.Errorf("got %+v after %q", fake.Pinholes(), fake.Actions())
	}
}

func TestOpenGivesUpWhenThereReallyIsNoRoom(t *testing.T) {
	asked := 0
	client := serving(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "<errorCode>701</errorCode>")
	})
	_, err := NewFirewall(client, "http://[2001:db8::1]/c").Open(ctx, asking, 8080, model.TCP, 60)
	var refused *Error
	if !errors.As(err, &refused) || refused.Code != PinholeSpaceExhausted || asked != 2 {
		t.Errorf("got %v after %d", err, asked)
	}
}

func TestOpenReportsARefusal(t *testing.T) {
	f := firewall(t, fakes.NewGateway(fakes.Quirks{Pinholes: true}), asking)
	for name, try := range map[string]func() error{
		"another address": func() error { _, err := f.Open(ctx, another, 8080, model.TCP, 60); return err },
		"a low port":      func() error { _, err := f.Open(ctx, asking, 443, model.TCP, 60); return err },
	} {
		var refused *Error
		if err := try(); !errors.As(err, &refused) || refused.Code != NotAuthorised {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// After a restart the gateway hands out the same ids again, to whoever asks
// first.
func TestCloseClosesItsOwnPinholeAfterTheIDsStartAgain(t *testing.T) {
	fake := fakes.NewGateway(fakes.Quirks{Pinholes: true})
	mine, theirs := firewall(t, fake, asking), firewall(t, fake, another)
	open(t, mine, asking, 8080)
	fake.Restart()
	open(t, theirs, another, 9090)
	if err := mine.Close(ctx, asking, 8080, model.TCP); err != nil {
		t.Fatal(err)
	}
	assertPinholes(t, fake, fakes.Pinhole{ID: 1, Address: "2001:db8::6", Port: 9090, Protocol: model.TCP, Lease: MaxPinholeLease})
}

func TestCloseSucceedsWhenThePinholeIsAlreadyGone(t *testing.T) {
	client := serving(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("SOAPAction"), "AddPinhole") {
			io.WriteString(w, "<UniqueID>1</UniqueID>")
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "<errorCode>704</errorCode>")
	})
	if err := NewFirewall(client, "http://[2001:db8::1]/c").Close(ctx, asking, 8080, model.TCP); err != nil {
		t.Error(err)
	}
}

func TestStatusReadsWhetherPinholesAreAllowed(t *testing.T) {
	enabled, allowed, err := firewall(t, fakes.NewGateway(fakes.Quirks{Pinholes: true}), asking).Status(ctx)
	if !enabled || !allowed || err != nil {
		t.Errorf("got %v %v %v", enabled, allowed, err)
	}
}

func TestUptimeIsWhatTheGatewaySays(t *testing.T) {
	gateway, fake := connect(t, fakes.Quirks{})
	fake.SetUptime(90 * time.Second)
	if got, err := gateway.Uptime(ctx); got != 90*time.Second || err != nil {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestAtRemembersWhereTheDescriptionWas(t *testing.T) {
	if gateway, _ := connect(t, fakes.Quirks{}); gateway.Location != fakes.RootURL {
		t.Errorf("got %s", gateway.Location)
	}
}
