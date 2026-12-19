//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package pepeunit

func systemDefaultRoutes() []defaultRoute {
	return nil
}
