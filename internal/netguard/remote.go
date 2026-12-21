package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
)

// LocalAddress is one of this computer's IPv4 addresses, with the name of
// the network interface that has it.
type LocalAddress struct {
	Name string
	IP   netip.Addr
}

// LocalAddresses lists the addresses another device could reach /rc at: the
// IPv4 addresses of the interfaces that are up, without the loopback and
// link-local ones. It reads the system's interface table and opens nothing.
func LocalAddresses() []LocalAddress {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var found []LocalAddress
	for _, ifc := range interfaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var raw net.IP
			switch v := a.(type) {
			case *net.IPNet:
				raw = v.IP
			case *net.IPAddr:
				raw = v.IP
			}
			ip, ok := netip.AddrFromSlice(raw)
			if ip = ip.Unmap(); !ok || !ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if !slices.ContainsFunc(found, func(l LocalAddress) bool { return l.IP == ip }) {
				found = append(found, LocalAddress{Name: ifc.Name, IP: ip})
			}
		}
	}
	return found
}

// shared is the range carriers and VPNs such as Tailscale give out.
var shared = netip.MustParsePrefix("100.64.0.0/10")

// Public reports whether an address can be reached from the internet: one
// that is not loopback, private, link-local or in the shared range.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && !ip.IsUnspecified() && !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !shared.Contains(ip)
}

// ListenRemote opens the only inbound TCP sockets in debbie, after the user
// has confirmed /rc at the terminal: one on loopback and one on each address
// of this computer that they ticked there, or with all a single one on every
// IPv4 interface. All of them have one port: the one asked for, or a free
// one for 0.
func ListenRemote(addrs []netip.Addr, all bool, port int) ([]net.Listener, error) {
	targets, err := remoteTargets(addrs, all)
	if err != nil {
		return nil, err
	}
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("%d is not a port", port)
	}
	// A free port of the first address can be taken on the next one: then
	// another is picked. A port that was asked for is tried once.
	for attempt := 0; ; attempt++ {
		listeners, err := listenEach(targets, port)
		if err == nil || port != 0 || attempt == 7 {
			return listeners, err
		}
	}
}

// remoteTargets is where ListenRemote listens: loopback first, always.
func remoteTargets(addrs []netip.Addr, all bool) ([]netip.Addr, error) {
	if all {
		return []netip.Addr{netip.IPv4Unspecified()}, nil
	}
	targets := []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1})}
	for _, ip := range addrs {
		if ip = ip.Unmap(); !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() {
			return nil, errors.New("/rc listens on IPv4 addresses of this computer")
		}
		if !slices.Contains(targets, ip) {
			targets = append(targets, ip)
		}
	}
	return targets, nil
}

func listenEach(targets []netip.Addr, port int) ([]net.Listener, error) {
	var listeners []net.Listener
	for _, ip := range targets {
		ln, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(port))))
		if err != nil {
			for _, open := range listeners {
				open.Close()
			}
			what := ip.String()
			if port != 0 {
				what = fmt.Sprintf("%s, port %d", ip, port)
			}
			var op *net.OpError
			if errors.As(err, &op) {
				err = op.Err
			}
			return nil, fmt.Errorf("Couldn't listen on %s: %v", what, err)
		}
		listeners = append(listeners, ln)
		port = ln.Addr().(*net.TCPAddr).Port
	}
	return listeners, nil
}
