package pepeunit

import (
	"context"
	"math"
	"net"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"
)

func (c *PepeunitClient) GetSystemState() map[string]any {
	return c.systemState(context.Background())
}

func (c *PepeunitClient) systemState(ctx context.Context) map[string]any {
	now := time.Now()
	clock := map[string]any{"uptime": now.Sub(c.startedAt).Milliseconds()}
	if unixMillis := now.UnixMilli(); unixMillis >= 0 {
		clock["current_datetime"] = unixMillis
	}
	processor := map[string]any{"cores": runtime.NumCPU()}
	if info, err := cpu.InfoWithContext(ctx); err == nil {
		if frequency := highestCPUFrequency(info); frequency > 0 {
			processor["frequency"] = frequency
		}
	}
	state := map[string]any{
		"pu_tag_version": c.currentSettings().PU_TAG_VERSION,
		"time":           clock,
		"cpu":            processor,
	}

	memory := make(map[string]any)
	if ram, err := mem.VirtualMemoryWithContext(ctx); err == nil && ram.Total > 0 {
		memory["ram_size"] = ram.Total
		if ram.Available <= ram.Total {
			memory["ram_free"] = ram.Available
		}
	}
	// The filesystem holding .env also holds data and default update files.
	envPath, err := filepath.EvalSymlinks(c.config.EnvFilePath)
	if err != nil {
		envPath = c.config.EnvFilePath
	}
	if usage, err := disk.UsageWithContext(ctx, filepath.Dir(envPath)); err == nil && usage.Total > 0 {
		memory["flash_size"] = usage.Total
		if usage.Free <= usage.Total {
			memory["flash_free"] = usage.Free
		}
	}
	if len(memory) > 0 {
		state["memory"] = memory
	}
	if network := systemNetworkState(); network != nil {
		state["network"] = network
	}
	return state
}

func highestCPUFrequency(info []cpu.InfoStat) uint64 {
	var highest float64
	for _, processor := range info {
		if hz := math.Round(processor.Mhz * 1_000_000); hz > highest && hz < float64(math.MaxInt64) {
			highest = hz
		}
	}
	return uint64(highest)
}

type defaultRoute struct {
	interfaceName  string
	interfaceIndex int
	ipv4           bool
	metric         uint64
	gateway        net.IP
}

type interfaceAddress struct {
	name  string
	index int
	ip    net.IP
	mask  net.IPMask
}

func systemNetworkState() map[string]any {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var addresses []interfaceAddress
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		values, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range values {
			switch addr := address.(type) {
			case *net.IPNet:
				addresses = append(addresses, interfaceAddress{iface.Name, iface.Index, addr.IP, addr.Mask})
			case *net.IPAddr:
				addresses = append(addresses, interfaceAddress{iface.Name, iface.Index, addr.IP, nil})
			}
		}
	}
	return networkFromInterfaces(addresses, systemDefaultRoutes())
}

func networkFromInterfaces(addresses []interfaceAddress, routes []defaultRoute) map[string]any {
	// IPv4 and IPv6 metrics are independent. Prefer IPv4 for this single address.
	sort.SliceStable(routes, func(i, j int) bool {
		if routes[i].ipv4 != routes[j].ipv4 {
			return routes[i].ipv4
		}
		return routes[i].metric < routes[j].metric
	})
	for _, route := range routes {
		for _, address := range addresses {
			sameInterface := (route.interfaceIndex != 0 && route.interfaceIndex == address.index) ||
				(route.interfaceName != "" && route.interfaceName == address.name)
			if sameInterface && address.ip.IsGlobalUnicast() && (address.ip.To4() != nil) == route.ipv4 {
				return address.state(route.gateway)
			}
		}
	}
	for _, address := range addresses {
		if address.ip.IsGlobalUnicast() {
			return address.state(nil)
		}
	}
	return nil
}

func (address interfaceAddress) state(gateway net.IP) map[string]any {
	state := map[string]any{"ip": address.ip.String()}
	if len(address.mask) == net.IPv4len || len(address.mask) == net.IPv6len {
		state["netmask"] = net.IP(address.mask).String()
	}
	if gateway != nil && !gateway.IsUnspecified() {
		state["gateway"] = gateway.String()
	}
	return state
}
