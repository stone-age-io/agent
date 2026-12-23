//go:build !linux && !freebsd

package edge

import (
	"fmt"
	"runtime"
)

// SignalLeafReload cannot reach a separately supervised leaf on this platform,
// and does not try.
//
// On Windows a reload goes through the service control manager, which would mean
// knowing the leaf's service name and having the right to control it. So this
// says to restart the leaf. An embedded leaf is reloaded in-process everywhere.
func SignalLeafReload(pidFile string) error {
	return fmt.Errorf("cannot signal a separately supervised leaf to reload on %s: restart the leaf to apply the new nats-leaf.conf", runtime.GOOS)
}
