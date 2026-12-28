package netmgr

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"

	"firestarter/internal/store"
)

func testDHCP() *DHCPServer {
	ns := store.DefaultSettings().Network // 10.88.0.0/24, gateway 10.88.0.1
	ns.DNS = []string{"1.1.1.1", "9.9.9.9"}
	return &DHCPServer{
		Network: func() store.NetworkSettings { return ns },
		Lookup: func(mac net.HardwareAddr) (DHCPLease, bool) {
			if mac.String() == MACFor("10.88.0.4") {
				return DHCPLease{IP: netip.MustParseAddr("10.88.0.4"), Hostname: "queue-order"}, true
			}
			return DHCPLease{}, false
		},
	}
}

// dhcpPacket builds a client message like lwip's.
func dhcpPacket(mac string, msgType byte, ciaddr string, opts ...[]byte) []byte {
	b := make([]byte, 240)
	b[0], b[1], b[2] = 1, 1, 6
	binary.BigEndian.PutUint32(b[4:8], 0xdeadbeef)
	b[10] = 0x80 // broadcast flag
	if ciaddr != "" {
		a := netip.MustParseAddr(ciaddr).As4()
		copy(b[12:16], a[:])
	}
	hw, _ := net.ParseMAC(mac)
	copy(b[28:], hw)
	copy(b[236:], dhcpCookie)
	b = append(b, 53, 1, msgType)
	for _, o := range opts {
		b = append(b, o...)
	}
	return append(b, 255)
}

func ipOpt(code byte, ip string) []byte {
	a := netip.MustParseAddr(ip).As4()
	return append([]byte{code, 4}, a[:]...)
}

func TestDHCPDiscoverRequest(t *testing.T) {
	d := testDHCP()
	mac := MACFor("10.88.0.4")

	resp, dst, ok := d.handle(dhcpPacket(mac, dhcpDiscover, ""))
	if !ok {
		t.Fatal("no offer")
	}
	if dst.String() != "255.255.255.255" {
		t.Errorf("offer sent to %s, want broadcast (the client has no address yet)", dst)
	}
	if resp[0] != 2 || !bytes.Equal(resp[4:8], []byte{0xde, 0xad, 0xbe, 0xef}) || !bytes.Equal(resp[16:20], []byte{10, 88, 0, 4}) {
		t.Fatalf("bad offer header % x", resp[:44])
	}
	o := parseOptions(resp[240:])
	for code, want := range map[byte][]byte{
		53: {dhcpOffer}, 54: {10, 88, 0, 1}, 1: {255, 255, 255, 0}, 3: {10, 88, 0, 1},
		6: {1, 1, 1, 1, 9, 9, 9, 9}, 12: []byte("queue-order"), 51: binary.BigEndian.AppendUint32(nil, 7*24*3600),
	} {
		if !bytes.Equal(o[code], want) {
			t.Errorf("option %d = % x, want % x", code, o[code], want)
		}
	}

	resp, _, ok = d.handle(dhcpPacket(mac, dhcpRequest, "", ipOpt(50, "10.88.0.4"), ipOpt(54, "10.88.0.1")))
	if !ok || parseOptions(resp[240:])[53][0] != dhcpAck || !bytes.Equal(resp[16:20], []byte{10, 88, 0, 4}) {
		t.Fatal("request not acknowledged")
	}

	// Renewal: the client has the address and unicasts; the reply is unicast.
	resp, dst, ok = d.handle(dhcpPacket(mac, dhcpRequest, "10.88.0.4"))
	if !ok || parseOptions(resp[240:])[53][0] != dhcpAck || dst.String() != "10.88.0.4" {
		t.Fatalf("renewal: ok=%v dst=%s", ok, dst)
	}
}

func TestDHCPRefusesWhatIsNotOurs(t *testing.T) {
	d := testDHCP()
	mac := MACFor("10.88.0.4")

	// An address the app no longer has is refused, so the client starts over.
	resp, _, ok := d.handle(dhcpPacket(mac, dhcpRequest, "", ipOpt(50, "10.88.0.9")))
	if !ok || parseOptions(resp[240:])[53][0] != dhcpNak || !bytes.Equal(resp[16:20], []byte{0, 0, 0, 0}) {
		t.Fatal("stale address not refused with a NAK")
	}
	for name, pkt := range map[string][]byte{
		"unknown MAC":        dhcpPacket("52:54:00:12:34:56", dhcpDiscover, ""),
		"another VM's MAC":   dhcpPacket(MACFor("10.88.0.7"), dhcpDiscover, ""),
		"other server":       dhcpPacket(mac, dhcpRequest, "", ipOpt(50, "10.88.0.4"), ipOpt(54, "192.168.1.1")),
		"reply, not request": append([]byte{2}, dhcpPacket(mac, dhcpDiscover, "")[1:]...),
		"truncated":          dhcpPacket(mac, dhcpDiscover, "")[:100],
		"no message type":    append(dhcpPacket(mac, dhcpDiscover, "")[:240], 255),
		"bad option length":  append(dhcpPacket(mac, dhcpDiscover, "")[:240], 53, 200, 1),
	} {
		if _, _, ok := d.handle(pkt); ok {
			t.Errorf("%s: answered", name)
		}
	}
}
