package tasks

import (
	"os"

	"github.com/stone-age-io/agent/internal/utils"
)

// Hostname is the name the operating system gives this machine: the short
// name `hostname` prints, never a resolved FQDN, which would mean a resolver
// call and a different answer per platform. Empty when it cannot be read, and
// every payload that carries it omits the field then rather than sending "".
//
// It sits beside code, not instead of it. code is the identity the operator
// assigned and the one every subject is built from; the hostname is what the
// box calls itself, and carrying both is what lets someone notice when they
// disagree -- a cloned image, a config copied to the wrong machine.
//
// Read at each collection, not cached at startup, so inventory and cmd.health
// follow a rename without a restart.
func Hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return name
}

// newInventory is the part of an inventory every platform fills the same way.
func newInventory(version string) *Inventory {
	return &Inventory{
		Agent:    AgentInfo{Version: version},
		Hostname: Hostname(),
		TS:       utils.NowRFC3339(),
	}
}
