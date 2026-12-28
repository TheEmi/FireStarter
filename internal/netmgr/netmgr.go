// Package netmgr manages host networking for microVMs: a Linux bridge, one tap
// device per VM, NAT and port forwarding through an nftables table that FireStarter
// owns exclusively ("ip firestarter").
package netmgr

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"

	"firestarter/internal/store"
)

type Manager struct {
	mu sync.Mutex
}

func New() *Manager { return &Manager{} }

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

// Gateway returns the host address on the bridge (first usable address) and the prefix.
func Gateway(subnet string) (netip.Addr, netip.Prefix, error) {
	p, err := netip.ParsePrefix(subnet)
	if err != nil {
		return netip.Addr{}, p, fmt.Errorf("invalid subnet %q: %w", subnet, err)
	}
	p = p.Masked()
	if !p.Addr().Is4() || p.Bits() > 29 {
		return netip.Addr{}, p, fmt.Errorf("subnet %q must be IPv4 with prefix <= /29", subnet)
	}
	return p.Addr().Next(), p, nil
}

// Netmask renders a prefix length as dotted quad (for the kernel ip= parameter).
func Netmask(bits int) string {
	m := net.CIDRMask(bits, 32)
	return net.IP(m).String()
}

// AllocateIP returns the first free address in subnet, skipping the network,
// gateway and broadcast addresses and anything in used.
func AllocateIP(subnet string, used []string) (string, error) {
	gw, p, err := Gateway(subnet)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{gw.String(): true}
	for _, u := range used {
		taken[u] = true
	}
	for a := gw.Next(); p.Contains(a); a = a.Next() {
		if !p.Contains(a.Next()) { // broadcast
			break
		}
		if !taken[a.String()] {
			return a.String(), nil
		}
	}
	return "", fmt.Errorf("subnet %s is exhausted", subnet)
}

// MACFor derives a stable, locally administered MAC from an IPv4 address.
func MACFor(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is4() {
		return "06:00:00:00:00:01"
	}
	b := a.As4()
	return fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3])
}

// TapName returns the host tap device for an app (max 15 chars).
func TapName(appID string) string {
	id := appID
	if len(id) > 10 {
		id = id[:10]
	}
	return "fs" + id
}

// EnsureBridge creates and configures the bridge to match the settings.
func (m *Manager) EnsureBridge(ns store.NetworkSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	gw, p, err := Gateway(ns.Subnet)
	if err != nil {
		return err
	}
	if _, err := net.InterfaceByName(ns.Bridge); err != nil {
		if _, err := run("ip", "link", "add", "name", ns.Bridge, "type", "bridge"); err != nil {
			return err
		}
	}
	want := fmt.Sprintf("%s/%d", gw, p.Bits())
	out, _ := run("ip", "-o", "-4", "addr", "show", "dev", ns.Bridge)
	if !strings.Contains(out, " "+want+" ") {
		run("ip", "addr", "flush", "dev", ns.Bridge)
		if _, err := run("ip", "addr", "add", want, "dev", ns.Bridge); err != nil {
			return err
		}
	}
	if _, err := run("ip", "link", "set", ns.Bridge, "up"); err != nil {
		return err
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644); err != nil {
		return fmt.Errorf("enable ip_forward: %w", err)
	}
	// Allow DNAT of locally generated traffic to 127.0.0.1 port forwards.
	os.WriteFile("/proc/sys/net/ipv4/conf/all/route_localnet", []byte("1"), 0644)
	if ns.DockerFix {
		dockerUserAccept(ns.Bridge)
	}
	return nil
}

// dockerUserAccept inserts accept rules into Docker's DOCKER-USER chain, because
// Docker sets the iptables FORWARD policy to DROP which would black-hole VM traffic.
func dockerUserAccept(bridge string) {
	if _, err := run("iptables", "-n", "-L", "DOCKER-USER"); err != nil {
		return // Docker not installed / not using iptables
	}
	for _, dir := range []string{"-i", "-o"} {
		if _, err := run("iptables", "-C", "DOCKER-USER", dir, bridge, "-j", "ACCEPT"); err != nil {
			run("iptables", "-I", "DOCKER-USER", dir, bridge, "-j", "ACCEPT")
		}
	}
}

// CreateTap creates the tap device for a VM and attaches it to the bridge.
func (m *Manager) CreateTap(name string, ns store.NetworkSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	run("ip", "link", "del", name) // stale from a crash
	if _, err := run("ip", "tuntap", "add", "dev", name, "mode", "tap"); err != nil {
		return err
	}
	if _, err := run("ip", "link", "set", name, "master", ns.Bridge); err != nil {
		return err
	}
	if ns.IsolateVMs {
		if _, err := run("ip", "link", "set", "dev", name, "type", "bridge_slave", "isolated", "on"); err != nil {
			return err
		}
	}
	_, err := run("ip", "link", "set", name, "up")
	return err
}

func (m *Manager) DeleteTap(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run("ip", "link", "del", name)
}

// Rules renders the nftables ruleset for the given settings and apps.
func Rules(ns store.NetworkSettings, apps []store.App) (string, error) {
	gw, p, err := Gateway(ns.Subnet)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	// Creating then deleting makes the script idempotent; the whole file is atomic.
	// The "watcher" table is from before the rename to FireStarter.
	b.WriteString("table ip watcher {}\ndelete table ip watcher\n")
	b.WriteString("table ip firestarter {}\ndelete table ip firestarter\ntable ip firestarter {\n")

	// route_localnet (needed for port forwards from localhost) would also let
	// machines on the same network reach services bound to 127.0.0.1 by
	// sending packets for 127.0.0.0/8 to this host (CVE-2020-8558). Drop those.
	b.WriteString("  chain localnet {\n    type filter hook prerouting priority raw; policy accept;\n")
	b.WriteString("    iifname != \"lo\" ip daddr 127.0.0.0/8 drop\n  }\n")

	writeHostFilter(&b, ns, gw)

	b.WriteString("  chain prerouting {\n    type nat hook prerouting priority dstnat; policy accept;\n")
	for _, a := range apps {
		writeDNAT(&b, a, "")
	}
	b.WriteString("  }\n")

	b.WriteString("  chain output {\n    type nat hook output priority -100; policy accept;\n")
	for _, a := range apps {
		writeDNAT(&b, a, "fib daddr type local ")
	}
	b.WriteString("  }\n")

	b.WriteString("  chain postrouting {\n    type nat hook postrouting priority srcnat; policy accept;\n")
	// Port-forwarded traffic coming from the host itself (localhost) needs SNAT to the bridge address.
	fmt.Fprintf(&b, "    oifname %q ip saddr 127.0.0.0/8 masquerade\n", ns.Bridge)
	if ns.NAT {
		if ns.EgressIface != "" {
			fmt.Fprintf(&b, "    ip saddr %s oifname %q masquerade\n", p, ns.EgressIface)
		} else {
			fmt.Fprintf(&b, "    ip saddr %s oifname != %q masquerade\n", p, ns.Bridge)
		}
	}
	b.WriteString("  }\n")

	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy accept;\n")
	for _, a := range apps {
		for _, ip := range appIPs(a) {
			if a.Net.NoEgress {
				fmt.Fprintf(&b, "    iifname %q ip saddr %s oifname != %q ct state new drop\n", ns.Bridge, ip, ns.Bridge)
			}
		}
	}
	b.WriteString("  }\n}\n")
	writePrivateNetworks(&b, p, apps)
	return b.String(), nil
}

// WithProxyPorts adds the ports of the built-in proxy to the host ports VMs may
// reach, so an app can call another app through its domain.
func WithProxyPorts(ns store.NetworkSettings, ps store.ProxySettings) store.NetworkSettings {
	ns.HostPorts = append([]int(nil), ns.HostPorts...)
	if ps.Enabled && ps.Builtin() {
		for _, addr := range []string{ps.HTTPAddr, ps.HTTPSAddr} {
			if _, port, err := net.SplitHostPort(addr); err == nil {
				if n, err := strconv.Atoi(port); err == nil && n > 0 {
					ns.HostPorts = append(ns.HostPorts, n)
				}
			}
		}
	}
	return ns
}

// writeHostFilter limits what VMs reach on the host itself: without it a VM
// can talk to everything listening on the bridge address or any other host
// address (the dashboard, sshd, databases bound to 0.0.0.0). Replies to
// connections the host opened (health checks, the proxy) stay allowed, and
// traffic routed through the host (internet, port forwards) is not affected:
// that is the forward hook.
func writeHostFilter(b *strings.Builder, ns store.NetworkSettings, gw netip.Addr) {
	if ns.HostAccess {
		return
	}
	br := fmt.Sprintf("iifname %q ", ns.Bridge)
	b.WriteString("  chain vm_to_host {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    " + br + "ct state established,related accept\n")
	b.WriteString("    " + br + "icmp type { echo-request, destination-unreachable, time-exceeded } accept\n")
	b.WriteString("    " + br + "udp sport 68 udp dport 67 accept comment \"FireStarter's DHCP for unikernels\"\n")
	for _, d := range ns.DNS {
		if d == gw.String() {
			b.WriteString("    " + br + "meta l4proto { tcp, udp } th dport 53 accept\n")
			break
		}
	}
	ports := []string{}
	seen := map[int]bool{}
	for _, n := range ns.HostPorts {
		if n > 0 && n < 65536 && !seen[n] {
			seen[n] = true
			ports = append(ports, strconv.Itoa(n))
		}
	}
	sort.Slice(ports, func(i, j int) bool { a, _ := strconv.Atoi(ports[i]); b, _ := strconv.Atoi(ports[j]); return a < b })
	if len(ports) > 0 {
		b.WriteString("    " + br + "tcp dport { " + strings.Join(ports, ", ") + " } accept\n")
	}
	b.WriteString("    " + br + "counter drop comment \"VMs may not reach other host services\"\n  }\n")
}

// appIPs are the addresses an app's VMs can use: the live one, and the second
// address of zero-downtime apps (where a new deployment boots).
func appIPs(a store.App) []string {
	out := []string{}
	for _, ip := range []string{a.Net.IP, a.Net.AltIP} {
		if ip != "" {
			out = append(out, ip)
		}
	}
	return out
}

// PrivateNetworks groups app addresses by private network name.
func PrivateNetworks(apps []store.App) (names []string, members map[string][]string) {
	members = map[string][]string{}
	for _, a := range apps {
		if n := a.Net.PrivateNetwork; n != "" {
			if _, ok := members[n]; !ok {
				names = append(names, n)
			}
			members[n] = append(members[n], appIPs(a)...)
		}
	}
	sort.Strings(names)
	return names, members
}

// writePrivateNetworks filters VM-to-VM traffic on the bridge: a member of a
// private network only talks to members of the same network, and VMs outside
// it cannot reach its members. Traffic to and from the host (the gateway,
// reverse proxy and port forwards) is routed, not bridged, so it is not
// affected. The table only exists while there are private networks
// (ApplyRules removes it otherwise), so hosts without bridge nftables support
// are unaffected unless the feature is used.
func writePrivateNetworks(b *strings.Builder, subnet netip.Prefix, apps []store.App) {
	names, members := PrivateNetworks(apps)
	if len(names) == 0 {
		return
	}
	b.WriteString("table bridge firestarter {}\ndelete table bridge firestarter\ntable bridge firestarter {\n")
	for i, n := range names {
		fmt.Fprintf(b, "  set pn%d {\n    type ipv4_addr\n    comment %q\n", i, "private network "+n)
		if len(members[n]) > 0 {
			fmt.Fprintf(b, "    elements = { %s }\n", strings.Join(members[n], ", "))
		}
		b.WriteString("  }\n")
	}
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy accept;\n")
	for i := range names {
		fmt.Fprintf(b, "    ip saddr @pn%d ip daddr != @pn%d ip daddr %s drop\n", i, i, subnet)
		fmt.Fprintf(b, "    ip daddr @pn%d ip saddr != @pn%d ip saddr %s drop\n", i, i, subnet)
	}
	b.WriteString("  }\n}\n")
}

func writeDNAT(b *strings.Builder, a store.App, prefix string) {
	if a.Net.IP == "" {
		return
	}
	for _, pm := range a.Net.Ports {
		proto := pm.Proto
		if proto != "udp" {
			proto = "tcp"
		}
		if pm.HostPort <= 0 || pm.GuestPort <= 0 {
			continue
		}
		if proto == "tcp" && a.Runtime.Scale.ToZero {
			continue // served by FireStarter's own listener so a connection can wake the VM
		}
		fmt.Fprintf(b, "    %s%s dport %d dnat to %s:%d comment %q\n", prefix, proto, pm.HostPort, a.Net.IP, pm.GuestPort, "app "+a.Name)
	}
}

// ApplyRules loads the ruleset into the kernel atomically.
func (m *Manager) ApplyRules(ns store.NetworkSettings, apps []store.App) error {
	rules, err := Rules(ns, apps)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft: %v: %s", err, out)
	}
	if !strings.Contains(rules, "table bridge firestarter {\n") {
		run("nft", "delete", "table", "bridge", "firestarter") // no private networks (left)
	}
	return nil
}

// Teardown removes the nftables table (used when the subnet/bridge changes or on uninstall).
func (m *Manager) Teardown(bridge string) {
	run("nft", "delete", "table", "ip", "firestarter")
	run("nft", "delete", "table", "bridge", "firestarter")
}
