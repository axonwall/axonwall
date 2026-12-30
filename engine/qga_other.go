//go:build !linux

package engine

import "context"

// DiscoverVirtioQgaPort is unsupported on non-Linux hosts.
func DiscoverVirtioQgaPort(sysVirtioDir, devDir string) (string, error) {
	return "", errQgaNoPort
}

// StartQemuGuestAgent is a no-op stub on non-Linux builds.
func StartQemuGuestAgent(ctx context.Context, version string, satIDFn func() string) *QgaDaemon {
	d := &QgaDaemon{done: make(chan struct{})}
	close(d.done)
	return d
}
