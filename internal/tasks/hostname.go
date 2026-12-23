package tasks

import (
	"os"

	"github.com/stone-age-io/agent/internal/utils"
)

// Hostname is the short name the operating system gives this machine, never a
// resolved FQDN. Empty when it cannot be read, and payloads then omit the field.
//
// It sits beside code, the identity the operator assigned, so a cloned image or a
// config on the wrong machine shows. Read each time, so it follows a rename.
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
