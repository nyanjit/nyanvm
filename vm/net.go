package vm

import (
	"fmt"
	"net/netip"

	"gvisor.dev/gvisor/pkg/sentry/inet"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	_ "gvisor.dev/gvisor/pkg/sentry/socket/netlink"       // AF_NETLINK
	_ "gvisor.dev/gvisor/pkg/sentry/socket/netlink/route" // NETLINK_ROUTE: getifaddrs, ip
	"gvisor.dev/gvisor/pkg/sentry/socket/netstack"        // AF_INET, AF_INET6
	"gvisor.dev/gvisor/pkg/sentry/uniqueid"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/raw"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// Guests get gVisor's netstack with a loopback interface (lo, 127.0.0.1/8
// and ::1/128), as runsc gives a sandbox with network=none: local TCP, UDP
// and ICMP work; nothing reaches the host network. Child network namespaces
// get the same.

type netstackCreator struct {
	clock tcpip.Clock
	uid   uniqueid.Provider
}

func newNetworkNamespace(clock tcpip.Clock, userns *auth.UserNamespace, uid uniqueid.Provider) (*inet.Namespace, error) {
	c := &netstackCreator{clock: clock, uid: uid}
	s, err := c.CreateStack()
	if err != nil {
		return nil, err
	}
	return inet.NewRootNamespace(s, c, userns), nil
}

// CreateStack implements inet.NetworkStackCreator.
func (c *netstackCreator) CreateStack() (inet.Stack, error) {
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4, icmp.NewProtocol6},
		Clock:              c.clock,
		Stats:              netstack.Metrics,
		HandleLocal:        true,
		RawFactory:         raw.EndpointFactory{},
	})
	sack := tcpip.TCPSACKEnabled(true)
	ttl := tcpip.DefaultTTLOption(netstack.DefaultTTL)
	moderate := tcpip.TCPModerateReceiveBufferOption(true)
	for _, err := range []tcpip.Error{
		s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack),
		s.SetNetworkProtocolOption(ipv4.ProtocolNumber, &ttl),
		s.SetNetworkProtocolOption(ipv6.ProtocolNumber, &ttl),
		s.SetTransportProtocolOption(tcp.ProtocolNumber, &moderate),
	} {
		if err != nil {
			return nil, fmt.Errorf("vm: netstack option: %s", err)
		}
	}
	const lo = 1
	if err := s.CreateNICWithOptions(lo, ethernet.NewWithNetworkMTU(loopback.New()), stack.NICOptions{Name: "lo", DeliverLinkPackets: true}); err != nil {
		return nil, fmt.Errorf("vm: loopback: %s", err)
	}
	var routes []tcpip.Route
	for _, p := range []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8"), netip.MustParsePrefix("::1/128")} {
		proto := ipv4.ProtocolNumber
		if p.Addr().Is6() {
			proto = ipv6.ProtocolNumber
		}
		if err := s.AddProtocolAddress(lo, tcpip.ProtocolAddress{Protocol: proto, AddressWithPrefix: p}, stack.AddressProperties{}); err != nil {
			return nil, fmt.Errorf("vm: loopback address %v: %s", p, err)
		}
		routes = append(routes, tcpip.Route{Destination: p.Masked(), NIC: lo})
	}
	s.SetRouteTable(routes)
	return netstack.NewStack(s, c.uid.UniqueID()), nil
}
