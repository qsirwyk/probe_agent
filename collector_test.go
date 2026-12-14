package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func fakeSysNet(t *testing.T, physical ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, n := range physical {
		if err := os.MkdirAll(filepath.Join(dir, n, "device"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := sysClassNet
	sysClassNet = dir
	t.Cleanup(func() { sysClassNet = old })
}

func fakeRoute(t *testing.T, content string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "route")
	os.WriteFile(p, []byte(content), 0o644)
	old := procNetRoute
	procNetRoute = p
	t.Cleanup(func() { procNetRoute = old })
}

func keys(m map[string]bool) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestTrafficIfacesPhysicalOnly(t *testing.T) {
	fakeSysNet(t, "eth7", "eth8")
	fakeRoute(t, "")
	c := &Collector{}
	got := keys(c.trafficIfaces([]string{"lo", "eth7", "eth8", "tailscale0", "docker0", "veth123", "br-abc", "wg0"}))
	if want := []string{"eth7", "eth8"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestTrafficIfacesConfigured(t *testing.T) {
	fakeSysNet(t, "eth7", "eth8")
	c := &Collector{Ifaces: []string{"eth7"}}
	if got := keys(c.trafficIfaces([]string{"eth7", "eth8"})); !reflect.DeepEqual(got, []string{"eth7"}) {
		t.Fatalf("got %v", got)
	}
}

func TestTrafficIfacesDefaultRouteFallback(t *testing.T) {
	fakeSysNet(t)
	fakeRoute(t, "Iface\tDestination\tGateway\nvenet0\t00000000\t00000000\ntailscale0\t00000000\t00000000\nvenet0\t0A000000\t00000000\n")
	c := &Collector{}
	if got := keys(c.trafficIfaces([]string{"lo", "venet0", "tailscale0"})); !reflect.DeepEqual(got, []string{"venet0"}) {
		t.Fatalf("got %v", got)
	}
}

func TestTrafficIfacesLastResort(t *testing.T) {
	fakeSysNet(t)
	fakeRoute(t, "")
	c := &Collector{}
	if got := keys(c.trafficIfaces([]string{"lo", "venet0", "tailscale0", "docker0"})); !reflect.DeepEqual(got, []string{"venet0"}) {
		t.Fatalf("got %v", got)
	}
}
