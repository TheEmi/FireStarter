package netmgr

import (
	"os"
	"strings"
	"testing"

	"firestarter/internal/store"
)

func TestAllocateIP(t *testing.T) {
	ip, err := AllocateIP("10.88.0.0/24", nil)
	if err != nil || ip != "10.88.0.2" {
		t.Fatalf("got %s %v", ip, err)
	}
	ip, _ = AllocateIP("10.88.0.0/24", []string{"10.88.0.2", "10.88.0.3"})
	if ip != "10.88.0.4" {
		t.Fatalf("got %s", ip)
	}
	// /29: .1 gateway, .2-.6 usable, .7 broadcast
	used := []string{"10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5", "10.0.0.6"}
	if _, err := AllocateIP("10.0.0.0/29", used); err == nil {
		t.Fatal("expected exhaustion")
	}
	if _, err := AllocateIP("10.0.0.0/30", nil); err == nil {
		t.Fatal("expected /30 to be rejected")
	}
}

func TestMACAndTap(t *testing.T) {
	if m := MACFor("10.88.0.2"); m != "06:00:0a:58:00:02" {
		t.Fatal(m)
	}
	if n := TapName("0123456789abcdef"); len(n) > 15 {
		t.Fatal(n)
	}
	if Netmask(24) != "255.255.255.0" {
		t.Fatal(Netmask(24))
	}
}

func TestRules(t *testing.T) {
	ns := store.NetworkSettings{Bridge: "fsbr0", Subnet: "10.88.0.0/24", NAT: true}
	apps := []store.App{{Name: "web", Net: store.NetConfig{IP: "10.88.0.2", NoEgress: true,
		Ports: []store.PortMap{{HostPort: 8080, GuestPort: 80, Proto: "tcp"}, {HostPort: 53, GuestPort: 53, Proto: "udp"}}}}}
	r, err := Rules(ns, apps)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"tcp dport 8080 dnat to 10.88.0.2:80",
		"udp dport 53 dnat to 10.88.0.2:53",
		"fib daddr type local tcp dport 8080",
		`ip saddr 10.88.0.0/24 oifname != "fsbr0" masquerade`,
		`ip saddr 10.88.0.2 oifname != "fsbr0" ct state new drop`,
	} {
		if !strings.Contains(r, want) {
			t.Errorf("rules missing %q:\n%s", want, r)
		}
	}
}

func TestScaleToZeroSkipsTCPDNAT(t *testing.T) {
	ns := store.NetworkSettings{Bridge: "fsbr0", Subnet: "10.88.0.0/24"}
	a := store.App{Name: "lazy", Net: store.NetConfig{IP: "10.88.0.5", Ports: []store.PortMap{
		{HostPort: 8081, GuestPort: 80, Proto: "tcp"}, {HostPort: 5353, GuestPort: 53, Proto: "udp"}}},
		Runtime: store.RuntimeConfig{Scale: store.ScaleConfig{ToZero: true}}}
	rules, err := Rules(ns, []store.App{a})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rules, "dport 8081") {
		t.Fatal("tcp port of a scale-to-zero app must not be DNATed")
	}
	if !strings.Contains(rules, "udp dport 5353 dnat to 10.88.0.5:53") {
		t.Fatal("udp forward missing")
	}
}

func TestPrivateNetworks(t *testing.T) {
	ns := store.NetworkSettings{Bridge: "fsbr0", Subnet: "10.88.0.0/24", NAT: true}
	apps := []store.App{
		{Name: "db", Net: store.NetConfig{IP: "10.88.0.2", PrivateNetwork: "shop"}},
		{Name: "api", Net: store.NetConfig{IP: "10.88.0.3", AltIP: "10.88.0.9", PrivateNetwork: "shop"}},
		{Name: "blog", Net: store.NetConfig{IP: "10.88.0.4", PrivateNetwork: "blog"}},
		{Name: "public", Net: store.NetConfig{IP: "10.88.0.5"}},
	}
	rules, err := Rules(ns, apps)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"table bridge firestarter {\n",
		`comment "private network blog"`, "elements = { 10.88.0.4 }",
		`comment "private network shop"`, "elements = { 10.88.0.2, 10.88.0.3, 10.88.0.9 }",
		"ip saddr @pn1 ip daddr != @pn1 ip daddr 10.88.0.0/24 drop",
		"ip daddr @pn1 ip saddr != @pn1 ip saddr 10.88.0.0/24 drop",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("missing %q in\n%s", want, rules)
		}
	}
	// Without private networks there is no bridge table at all.
	rules, _ = Rules(ns, apps[3:])
	if strings.Contains(rules, "bridge") {
		t.Errorf("unexpected bridge table:\n%s", rules)
	}
	if os.Getenv("FS_DUMP_RULES") != "" {
		r, _ := Rules(ns, apps)
		os.WriteFile(os.Getenv("FS_DUMP_RULES"), []byte(r), 0o644)
	}
}

func TestLoopbackFromOutsideIsDropped(t *testing.T) {
	r, err := Rules(store.DefaultSettings().Network, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r, `iifname != "lo" ip daddr 127.0.0.0/8 drop`) || !strings.Contains(r, "hook prerouting priority raw") {
		t.Fatalf("no CVE-2020-8558 guard in:\n%s", r)
	}
}

func TestVMsOnlyReachAllowedHostPorts(t *testing.T) {
	st := store.DefaultSettings()
	st.Proxy.Enabled = true
	st.Network.HostPorts = []int{9000, 9000}
	st.Network.DNS = []string{"10.88.0.1"}
	r, err := Rules(WithProxyPorts(st.Network, st.Proxy), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"type filter hook input priority filter",
		`iifname "fsbr0" ct state established,related accept`,
		`iifname "fsbr0" tcp dport { 80, 443, 9000 } accept`,
		`iifname "fsbr0" meta l4proto { tcp, udp } th dport 53 accept`,
		`iifname "fsbr0" udp sport 68 udp dport 67 accept`,
		`iifname "fsbr0" counter drop`,
	} {
		if !strings.Contains(r, want) {
			t.Errorf("missing %q in:\n%s", want, r)
		}
	}
	st.Network.HostAccess = true
	if r, _ := Rules(st.Network, nil); strings.Contains(r, "vm_to_host") {
		t.Error("host_access should remove the filter")
	}
}
