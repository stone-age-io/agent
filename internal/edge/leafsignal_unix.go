//go:build linux || freebsd

package edge

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// SignalLeafReload sends SIGHUP, nats-server's own reload signal, to the
// separately supervised leaf whose pid is in pidFile.
//
// A leaf started from a conf without a `pid_file` line has no pid file; restart
// it once.
//
// It refuses its own pid. A box switched from an embedded leaf to a separate one
// can still have the agent's pid in the file, and SIGHUP would terminate it.
func SignalLeafReload(pidFile string) error {
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no %s: the leaf is not running, or was started before its config named pid_file; restart it once", pidFile)
		}
		return fmt.Errorf("read %s: %w", pidFile, err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("%s does not hold a usable process id (%q)", pidFile, strings.TrimSpace(string(raw)))
	}
	if pid == os.Getpid() {
		return fmt.Errorf("%s names this agent's own process, left by an embedded leaf; restart the separately supervised leaf once so it writes its own", pidFile)
	}

	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		return fmt.Errorf("send SIGHUP to the leaf (pid %d from %s): %w", pid, pidFile, err)
	}
	return nil
}
