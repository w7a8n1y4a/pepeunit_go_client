package pepeunit

import (
	"math"
	"net"
	"reflect"
	"testing"

	"github.com/shirou/gopsutil/v3/cpu"
)

func TestCPUFrequencyUsesWholeHertz(t *testing.T) {
	processors := []cpu.InfoStat{{Mhz: 1000}, {Mhz: 2294.0008}, {Mhz: math.Inf(1)}, {Mhz: math.NaN()}}
	if got := highestCPUFrequency(processors); got != 2_294_000_800 {
		t.Fatalf("frequency = %d Hz", got)
	}
	if got := highestCPUFrequency([]cpu.InfoStat{{Mhz: 0}}); got != 0 {
		t.Fatalf("reported unavailable frequency as %d Hz", got)
	}
}

func TestNetworkKeepsRouteAndAddressOnSameInterface(t *testing.T) {
	addresses := []interfaceAddress{
		{name: "loopback", index: 1, ip: net.ParseIP("127.0.0.1"), mask: net.CIDRMask(8, 32)},
		{name: "virtual", index: 2, ip: net.ParseIP("10.0.0.2"), mask: net.CIDRMask(24, 32)},
		{name: "wifi", index: 3, ip: net.ParseIP("fd00::2"), mask: net.CIDRMask(64, 128)},
		{name: "wifi", index: 3, ip: net.ParseIP("192.168.1.2"), mask: net.CIDRMask(24, 32)},
	}
	routes := []defaultRoute{
		{interfaceIndex: 2, ipv4: true, metric: 20, gateway: net.ParseIP("10.0.0.1")},
		{interfaceIndex: 3, metric: 1, gateway: net.ParseIP("fe80::1")},
		{interfaceName: "wifi", ipv4: true, metric: 10, gateway: net.ParseIP("192.168.1.1")},
	}
	want := map[string]any{"ip": "192.168.1.2", "netmask": "255.255.255.0", "gateway": "192.168.1.1"}
	if got := networkFromInterfaces(addresses, routes); !reflect.DeepEqual(got, want) {
		t.Fatalf("routed network = %v, want %v", got, want)
	}
	want = map[string]any{"ip": "fd00::2", "netmask": "ffff:ffff:ffff:ffff::", "gateway": "fe80::1"}
	ipv6Routes := []defaultRoute{{interfaceIndex: 3, gateway: net.ParseIP("fe80::1")}}
	if got := networkFromInterfaces(addresses[:3], ipv6Routes); !reflect.DeepEqual(got, want) {
		t.Fatalf("IPv6 network = %v, want %v", got, want)
	}
	want = map[string]any{"ip": "10.0.0.2", "netmask": "255.255.255.0"}
	if got := networkFromInterfaces(addresses, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("network without a default gateway = %v, want %v", got, want)
	}
	if got := networkFromInterfaces(addresses[:1], nil); got != nil {
		t.Fatalf("reported loopback address as device network: %v", got)
	}
}
