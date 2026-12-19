package pepeunit

import (
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

func systemDefaultRoutes() []defaultRoute {
	// GetAdaptersAddresses requires this flag to return the adapter gateways.
	const includeGateways = 0x0080
	size := uint32(15000)
	buffer := make([]byte, size)
	adapters := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
	err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, includeGateways, 0, adapters, &size)
	if err == windows.ERROR_BUFFER_OVERFLOW && size > uint32(len(buffer)) {
		buffer = make([]byte, size)
		adapters = (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
		err = windows.GetAdaptersAddresses(windows.AF_UNSPEC, includeGateways, 0, adapters, &size)
	}
	if err != nil {
		return nil
	}

	var routes []defaultRoute
	for adapter := adapters; adapter != nil; adapter = adapter.Next {
		if adapter.OperStatus != windows.IfOperStatusUp {
			continue
		}
		index := adapter.IfIndex
		if index == 0 {
			index = adapter.Ipv6IfIndex
		}
		for gateway := adapter.FirstGatewayAddress; gateway != nil; gateway = gateway.Next {
			if ip := gateway.Address.IP(); ip != nil {
				ipv4 := ip.To4() != nil
				metric := adapter.Ipv6Metric
				if ipv4 {
					metric = adapter.Ipv4Metric
				}
				routes = append(routes, defaultRoute{
					interfaceIndex: int(index),
					ipv4:           ipv4,
					metric:         uint64(metric),
					gateway:        append(net.IP(nil), ip...),
				})
			}
		}
	}
	return routes
}
