package upnp

import (
	"context"
	"net"
	"testing"
	"time"
)

// answering is a device that answers every search with these headers.
func answering(t *testing.T, headers string) string {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	go func() {
		buffer := make([]byte, 2048)
		for {
			_, from, err := socket.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			if headers != "" {
				socket.WriteToUDP([]byte("HTTP/1.1 200 OK\r\n"+headers+"\r\n\r\n"), from)
			}
		}
	}()
	return socket.LocalAddr().String()
}

func TestBootIDIsWhatTheGatewaySays(t *testing.T) {
	address := answering(t, "LOCATION: http://10.0.0.1:5000/rootDesc.xml\r\n01-NLS: 1796750214\r\nBOOTID.UPNP.ORG: 1796750214")
	if got := bootID(context.Background(), address, 5*time.Second); got != "1796750214" {
		t.Errorf("got %q", got)
	}
}

func TestBootIDIsNothingFromAGatewayThatDoesNotSayOrDoesNotAnswer(t *testing.T) {
	for _, headers := range []string{"LOCATION: http://10.0.0.1:5000/rootDesc.xml", ""} {
		if got := bootID(context.Background(), answering(t, headers), 50*time.Millisecond); got != "" {
			t.Errorf("got %q", got)
		}
	}
}
