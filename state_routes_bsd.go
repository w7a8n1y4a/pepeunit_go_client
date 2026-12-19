//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package pepeunit

import (
	"net"
	"syscall"

	"golang.org/x/net/route"
)

func systemDefaultRoutes() []defaultRoute {
	data, err := route.FetchRIB(syscall.AF_UNSPEC, route.RIBTypeRoute, 0)
	if err != nil {
		return nil
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, data)
	if err != nil {
		return nil
	}

	var routes []defaultRoute
	for _, message := range messages {
		record, ok := message.(*route.RouteMessage)
		if !ok || record.Index == 0 || record.Flags&(syscall.RTF_UP|syscall.RTF_REJECT|syscall.RTF_HOST) != syscall.RTF_UP ||
			len(record.Addrs) <= syscall.RTAX_NETMASK {
			continue
		}
		destination := routeIP(record.Addrs[syscall.RTAX_DST])
		mask := routeIP(record.Addrs[syscall.RTAX_NETMASK])
		if !destination.IsUnspecified() || (mask != nil && !mask.IsUnspecified()) {
			continue
		}
		gateway := routeIP(record.Addrs[syscall.RTAX_GATEWAY])
		routes = append(routes, defaultRoute{
			interfaceIndex: record.Index,
			ipv4:           destination.To4() != nil,
			gateway:        gateway,
		})
	}
	return routes
}

func routeIP(address route.Addr) net.IP {
	switch ip := address.(type) {
	case *route.Inet4Addr:
		return net.IP(ip.IP[:])
	case *route.Inet6Addr:
		return net.IP(ip.IP[:])
	default:
		return nil
	}
}
