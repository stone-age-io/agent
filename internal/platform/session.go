package platform

import (
	"encoding/json"
	"errors"
	"os"

	"go.uber.org/zap"

	"github.com/stone-age-io/agent/internal/utils"
)

// session is what the agent keeps between runs so it does not need the thing's
// password again: the platform auth token, and the revisions of what it already
// holds. The token is a bearer credential, so the file is written 0600.
type session struct {
	Token         string `json:"token"`
	CredsRevision string `json:"creds_revision"`

	// NebulaRevision is the same signal for the Nebula config. Both live here so
	// there is one session per thing, matching the one platform identity it has.
	// Every writer must read-modify-write under Client.mu, or one sync drops the
	// other's revision.
	NebulaRevision string `json:"nebula_revision"`

	// HubDomain is the hub's JetStream domain, cached from the last leaf-config
	// fetch, so an edge that cannot reach the platform can still sync its
	// buckets. nats-leaf.conf does not carry it.
	HubDomain string `json:"hub_domain"`
}

// loadSession returns the stored session, or a zero session if there isn't a
// usable one. A missing, unreadable, or corrupt session file is not an error:
// every caller falls back to password authentication, which is the same path a
// first boot takes.
func (c *Client) loadSession() session {
	var s session

	data, err := os.ReadFile(c.auth.SessionFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.logger.Warn("Could not read platform session file",
				zap.String("path", c.auth.SessionFile),
				zap.Error(err))
		}
		return s
	}

	if err := json.Unmarshal(data, &s); err != nil {
		c.logger.Warn("Ignoring unreadable platform session file",
			zap.String("path", c.auth.SessionFile),
			zap.Error(err))
		return session{}
	}

	return s
}

// saveSession persists the session.
//
// A failure here costs the agent its password-free path on the next start, which
// is worth a warning but is not worth failing an otherwise successful credential
// update — the .creds file is already correct by this point.
func (c *Client) saveSession(s session) {
	data, err := json.Marshal(s)
	if err != nil {
		c.logger.Warn("Failed to encode platform session", zap.Error(err))
		return
	}

	if err := utils.WriteFileAtomic(c.auth.SessionFile, data, 0o600); err != nil {
		c.logger.Warn("Failed to save platform session",
			zap.String("path", c.auth.SessionFile),
			zap.Error(err))
	}
}
