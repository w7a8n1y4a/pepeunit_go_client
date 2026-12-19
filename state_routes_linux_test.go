package pepeunit

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"testing"
)

func TestLinuxReportsUsableDefaultRoutes(t *testing.T) {
	rawGateway := binary.NativeEndian.Uint32(net.ParseIP("192.168.4.1").To4())
	ipv4 := fmt.Sprintf(`Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT
eth0 00000000 %08x 0003 0 0 100 00000000 0 0 0
eth1 00000000 %08x 0203 0 0 10 00000000 0 0 0
eth2 00000001 %08x 0003 0 0 10 00000000 0 0 0
`, rawGateway, rawGateway, rawGateway)
	routes := readDefaultRoutes(strings.NewReader(ipv4), linuxIPv4DefaultRoute)
	if len(routes) != 1 || routes[0].interfaceName != "eth0" ||
		routes[0].gateway.String() != "192.168.4.1" || routes[0].metric != 100 {
		t.Fatalf("IPv4 routes = %+v", routes)
	}

	const ipv6 = `00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000258 00000001 00000000 00000003 eth0
00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 ffffffff 00000001 00000000 00200200 lo
`
	routes = readDefaultRoutes(strings.NewReader(ipv6), linuxIPv6DefaultRoute)
	if len(routes) != 1 || routes[0].interfaceName != "eth0" ||
		routes[0].gateway.String() != "fe80::1" || routes[0].metric != 600 {
		t.Fatalf("IPv6 routes = %+v", routes)
	}
}
