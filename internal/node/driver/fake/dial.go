package fake

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
)

// guestKey is where a guest serves: its network and address.
type guestKey struct {
	network string
	addr    netip.AddrPort
}

// ServeGuest has serve answer each connection made to addr in the network,
// as a guest's server would; nil stops it. Dial reaches it on port 22, or
// on a port the interface's edge ports hold, as the real firewall lets.
func (h *Host) ServeGuest(networkUID string, addr netip.AddrPort, serve func(net.Conn)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.guests == nil {
		h.guests = map[guestKey]func(net.Conn){}
	}
	k := guestKey{networkUID, addr}
	if serve == nil {
		delete(h.guests, k)
		return
	}
	h.guests[k] = serve
}

// Dials lists what Dial reached for, as "network address:port".
func (h *Host) Dials() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.dials...)
}

func (d network) Dial(_ context.Context, networkUID string, addr netip.AddrPort) (*net.TCPConn, error) {
	return d.dial(networkUID, addr, false)
}

// DialAnyPort is Dial as a port forward's, which the firewall lets in to
// any port of an interface but a file share's server's.
func (d network) DialAnyPort(_ context.Context, networkUID string, addr netip.AddrPort) (*net.TCPConn, error) {
	return d.dial(networkUID, addr, true)
}

func (d network) dial(networkUID string, addr netip.AddrPort, anyPort bool) (*net.TCPConn, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	if d.h.netErr != nil {
		return nil, d.h.netErr
	}
	if _, ok := d.h.networks[networkUID]; !ok {
		return nil, fmt.Errorf("network %s has no namespace on the host", networkUID)
	}
	d.h.dials = append(d.h.dials, networkUID+" "+addr.String())
	if !d.h.dialOpen(networkUID, addr, anyPort) {
		// The real firewall drops it, and the dial times out.
		return nil, fmt.Errorf("network %s: dial %s: the firewall drops it: %w", networkUID, addr, syscall.ETIMEDOUT)
	}
	serve, ok := d.h.guests[guestKey{networkUID, addr}]
	if !ok {
		return nil, fmt.Errorf("network %s: dial %s: %w", networkUID, addr, syscall.ECONNREFUSED)
	}
	client, server, err := tcpPair()
	if err != nil {
		return nil, err
	}
	go serve(server)
	return client, nil
}

// tcpPair is a TCP connection's two ends: unlike net.Pipe's, either can
// reset it.
func tcpPair() (client, server *net.TCPConn, err error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = l.Close() }()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		return nil, nil, err
	}
	s, err := l.Accept()
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	return c.(*net.TCPConn), s.(*net.TCPConn), nil
}
