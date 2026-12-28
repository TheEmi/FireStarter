package deploy

import (
	"strings"
	"testing"

	"firestarter/internal/store"
)

func TestBootArgsUnikernel(t *testing.T) {
	ns := store.NetworkSettings{Subnet: "10.88.0.0/24", DNS: []string{"1.1.1.1"}}
	a := store.App{Kind: store.KindUnikernel, Net: store.NetConfig{IP: "10.88.0.5"},
		Runtime: store.RuntimeConfig{Env: map[string]string{"B": "2", "A": "1"}}}
	got, _ := BootArgs(a, store.Deployment{Initrd: "/x/initrd", EntryArgs: "/server"}, ns)
	for _, want := range []string{"netdev.ip=10.88.0.5/24:10.88.0.1:1.1.1.1", `vfs.fstab=[ "initrd0:/:extract::ramfs=2:" ]`, `env.vars=[ "A=1" "B=2" ]`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if !strings.HasSuffix(got, " -- /server") {
		t.Errorf("args not appended: %q", got)
	}
}

func TestBootArgsMicroVM(t *testing.T) {
	ns := store.NetworkSettings{Subnet: "10.88.0.0/24", DNS: []string{"1.1.1.1", "8.8.8.8"}}
	a := store.App{Name: "My App", Kind: store.KindMicroVM, Net: store.NetConfig{IP: "10.88.0.7"},
		Runtime: store.RuntimeConfig{Env: map[string]string{"GREETING": "hello world"}, Args: "--port 80"}}
	got, _ := BootArgs(a, store.Deployment{}, ns)
	for _, want := range []string{"init=/firestarter-init", "ip=10.88.0.7::10.88.0.1:255.255.255.0:my-app:eth0:off",
		"FIRESTARTER_DNS=1.1.1.1,8.8.8.8", `GREETING="hello world"`, " -- --port 80"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestBootArgsOverride(t *testing.T) {
	ns := store.NetworkSettings{Subnet: "10.88.0.0/24"}
	a := store.App{Net: store.NetConfig{IP: "10.88.0.9"}, Runtime: store.RuntimeConfig{BootArgs: "ip={ip}/{bits} gw={gw} dns={dns}"}}
	got, _ := BootArgs(a, store.Deployment{}, ns)
	if got != "ip=10.88.0.9/24 gw=10.88.0.1 dns=10.88.0.1" {
		t.Fatal(got)
	}
}
