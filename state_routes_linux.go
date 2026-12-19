//go:build linux

package pepeunit

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

const (
	linuxRouteUp     = 0x0001
	linuxRouteReject = 0x0200
)

func systemDefaultRoutes() []defaultRoute {
	var routes []defaultRoute
	ipv4, err := os.Open("/proc/net/route")
	if err == nil {
		routes = readDefaultRoutes(ipv4, linuxIPv4DefaultRoute)
		ipv4.Close()
	}
	ipv6, err := os.Open("/proc/net/ipv6_route")
	if err == nil {
		routes = append(routes, readDefaultRoutes(ipv6, linuxIPv6DefaultRoute)...)
		ipv6.Close()
	}
	return routes
}

func readDefaultRoutes(table io.Reader, parse func([]string) (defaultRoute, bool)) []defaultRoute {
	var routes []defaultRoute
	scanner := bufio.NewScanner(table)
	for scanner.Scan() {
		if route, ok := parse(strings.Fields(scanner.Text())); ok {
			routes = append(routes, route)
		}
	}
	return routes
}

func linuxIPv4DefaultRoute(fields []string) (defaultRoute, bool) {
	if len(fields) < 8 || fields[1] != "00000000" || fields[7] != "00000000" || !linuxRouteUsable(fields[3]) {
		return defaultRoute{}, false
	}
	gateway, err := strconv.ParseUint(fields[2], 16, 32)
	metric, metricErr := strconv.ParseUint(fields[6], 10, 64)
	if err != nil || metricErr != nil {
		return defaultRoute{}, false
	}
	ip := make(net.IP, net.IPv4len)
	binary.NativeEndian.PutUint32(ip, uint32(gateway))
	return defaultRoute{interfaceName: fields[0], ipv4: true, metric: metric, gateway: ip}, true
}

func linuxIPv6DefaultRoute(fields []string) (defaultRoute, bool) {
	const zeroAddress = "00000000000000000000000000000000"
	if len(fields) != 10 || fields[0] != zeroAddress || fields[1] != "00" || fields[3] != "00" || !linuxRouteUsable(fields[8]) {
		return defaultRoute{}, false
	}
	gateway, err := hex.DecodeString(fields[4])
	metric, metricErr := strconv.ParseUint(fields[5], 16, 64)
	if err != nil || len(gateway) != net.IPv6len || metricErr != nil {
		return defaultRoute{}, false
	}
	return defaultRoute{interfaceName: fields[9], metric: metric, gateway: net.IP(gateway)}, true
}

func linuxRouteUsable(flags string) bool {
	value, err := strconv.ParseUint(flags, 16, 32)
	return err == nil && value&(linuxRouteUp|linuxRouteReject) == linuxRouteUp
}
