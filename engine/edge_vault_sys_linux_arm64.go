//go:build linux && arm64

package engine

const (
	sysIoprioSet = 30
	sysFadvise64 = 223
)
