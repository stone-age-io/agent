//go:build !windows && !linux && !freebsd

package tasks

import (
	"fmt"
	"runtime"
)

// CollectInventory is a stub for unsupported platforms
func (e *Executor) CollectInventory(version string) (*Inventory, error) {
	// Return basic inventory with platform info but warn about limited support
	inv := newInventory(version)
	inv.OS = OSInfo{
		Platform: runtime.GOOS,
		Name:     "Unsupported Platform",
		Version:  "Unknown",
		Build:    "Unknown",
	}
	inv.CPU = CPUInfo{Cores: runtime.NumCPU(), Model: "Unknown"}
	inv.Disks = []DiskInfo{}
	inv.Network = NetworkInfo{PrimaryIP: "Unknown"}

	return inv, fmt.Errorf("full inventory collection not supported on platform: %s", runtime.GOOS)
}

// GetOSInfo is a stub for unsupported platforms. The health command falls
// back to runtime.GOOS on the error.
func GetOSInfo() (*OSInfo, error) {
	return nil, fmt.Errorf("OS info not supported on platform: %s", runtime.GOOS)
}
