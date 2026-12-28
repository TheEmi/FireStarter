package netmgr

// A minimal DHCP server for the VM bridge.
//
// Linux microVMs get their address from the kernel command line (ip=) and
// unikernels from netdev.ip=, but a Unikraft kernel built without
// CONFIG_LIBUKNETDEV_EINFO_LIBPARAM ignores netdev.ip and asks for DHCP instead
// (kraft's base runtime does). This server answers such VMs with the same
// address FireStarter assigned them: it is encoded in the VM's MAC (MACFor), and
// only MACs that belong to an app are answered. Nothing else is leased out.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"firestarter/internal/store"
)

// DHCPLease is what a VM is told.
type DHCPLease struct {
	IP       netip.Addr
	Hostname string
}

// DHCPServer answers DHCP requests on the bridge.
type DHCPServer struct {
	// Lookup returns the lease for a VM's MAC, or false for unknown MACs.
	Lookup func(mac net.HardwareAddr) (DHCPLease, bool)
	// Network returns the current network settings (subnet, DNS).
	Network func() store.NetworkSettings

	mu     sync.Mutex
	conn   net.PacketConn
	bridge string
	failed string // bridge a bind failed for, so it is logged once

	port, clientPort int // 67 and 68; tests use others
}

const dhcpLease = 7 * 24 * time.Hour // the address never changes; renewals keep it

// Ensure serves on the bridge, rebinding when the bridge changed. Binding
// needs root (port 67); a failure is logged once and returned.
func (d *DHCPServer) Ensure(bridge string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil && d.bridge == bridge {
		return nil
	}
	if d.conn != nil {
		d.conn.Close()
		d.conn = nil
	}
	port := d.port
	if port == 0 {
		port = 67
	}
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			if serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); serr != nil {
				return
			}
			if serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1); serr != nil {
				return
			}
			// Only the bridge: never answer on the host's other networks.
			serr = syscall.BindToDevice(int(fd), bridge)
		})
		if err != nil {
			return err
		}
		return serr
	}}
	conn, err := lc.ListenPacket(nil, "udp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		if d.failed != bridge {
			d.failed = bridge
			log.Printf("dhcp: cannot serve on %s: %v (unikernels whose kernel ignores netdev.ip get no address)", bridge, err)
		}
		return err
	}
	d.conn, d.bridge, d.failed = conn, bridge, ""
	go d.serve(conn)
	return nil
}

// Close stops the server.
func (d *DHCPServer) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conn != nil {
		d.conn.Close()
		d.conn = nil
	}
}

func (d *DHCPServer) serve(conn net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		resp, dst, ok := d.handle(buf[:n])
		if !ok {
			continue
		}
		cport := d.clientPort
		if cport == 0 {
			cport = 68
		}
		if _, err := conn.WriteTo(resp, &net.UDPAddr{IP: dst.AsSlice(), Port: cport}); err != nil {
			log.Printf("dhcp: reply: %v", err)
		}
	}
}

// DHCP message types (option 53).
const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpAck      = 5
	dhcpNak      = 6
)

var dhcpCookie = []byte{99, 130, 83, 99}

// handle builds the reply to one request and where to send it.
func (d *DHCPServer) handle(req []byte) (resp []byte, dst netip.Addr, ok bool) {
	if len(req) < 240 || req[0] != 1 || req[1] != 1 || req[2] != 6 || string(req[236:240]) != string(dhcpCookie) {
		return nil, dst, false
	}
	opts := parseOptions(req[240:])
	mt := opts[53]
	if len(mt) != 1 || (mt[0] != dhcpDiscover && mt[0] != dhcpRequest) {
		return nil, dst, false
	}
	mac := net.HardwareAddr(append([]byte(nil), req[28:34]...))
	ns := d.Network()
	gw, p, err := Gateway(ns.Subnet)
	if err != nil {
		return nil, dst, false
	}
	lease, known := d.Lookup(mac)
	if !known || !p.Contains(lease.IP) {
		return nil, dst, false // not one of ours: stay silent
	}
	ciaddr, _ := netip.AddrFromSlice(req[12:16])
	reply := byte(dhcpOffer)
	if mt[0] == dhcpRequest {
		if sid := opts[54]; len(sid) == 4 && netip.AddrFrom4([4]byte(sid)) != gw {
			return nil, dst, false // the client chose another server
		}
		want := ciaddr
		if r := opts[50]; len(r) == 4 {
			want = netip.AddrFrom4([4]byte(r))
		}
		reply = dhcpAck
		if want != lease.IP {
			reply = dhcpNak // e.g. a lease from before the app's address changed
		}
	}

	b := make([]byte, 240, 400)
	b[0], b[1], b[2] = 2, 1, 6
	copy(b[4:8], req[4:8])     // xid
	copy(b[10:12], req[10:12]) // flags
	copy(b[12:16], req[12:16]) // ciaddr
	if reply != dhcpNak {
		ip4 := lease.IP.As4()
		copy(b[16:20], ip4[:]) // yiaddr
	}
	copy(b[24:28], req[24:28])   // giaddr
	copy(b[28:44], req[28:44])   // chaddr
	copy(b[236:240], dhcpCookie) // magic
	gw4 := gw.As4()
	opt := func(code byte, v []byte) { b = append(append(b, code, byte(len(v))), v...) }
	opt(53, []byte{reply})
	opt(54, gw4[:])
	if reply != dhcpNak {
		mask := net.CIDRMask(p.Bits(), 32)
		secs := func(d time.Duration) []byte { return binary.BigEndian.AppendUint32(nil, uint32(d/time.Second)) }
		opt(51, secs(dhcpLease))
		opt(58, secs(dhcpLease/2))
		opt(59, secs(dhcpLease*7/8))
		opt(1, mask)
		opt(3, gw4[:])
		var dns []byte
		for _, s := range ns.DNS {
			if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
				a4 := a.As4()
				dns = append(dns, a4[:]...)
			}
		}
		if len(dns) > 0 && len(dns) <= 255 {
			opt(6, dns)
		}
		if h := lease.Hostname; h != "" && len(h) <= 63 {
			opt(12, []byte(h))
		}
	}
	b = append(b, 255)

	// A client that has its address (renewing) gets a unicast reply; one
	// that has none yet cannot answer ARP, so it gets a broadcast.
	if ciaddr.IsValid() && !ciaddr.IsUnspecified() && reply == dhcpAck {
		dst = ciaddr
	} else {
		dst = netip.AddrFrom4([4]byte{255, 255, 255, 255})
	}
	return b, dst, true
}

func parseOptions(b []byte) map[byte][]byte {
	out := map[byte][]byte{}
	for i := 0; i < len(b); {
		code := b[i]
		if code == 255 {
			break
		}
		if code == 0 { // pad
			i++
			continue
		}
		if i+1 >= len(b) || i+2+int(b[i+1]) > len(b) {
			break
		}
		l := int(b[i+1])
		out[code] = b[i+2 : i+2+l]
		i += 2 + l
	}
	return out
}
