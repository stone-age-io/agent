package platform

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/stone-age-io/agent/internal/nebula"
)

// nebulaHostsCollection is the third fixed collection this client knows about,
// for the same reason as the other two: the agent is opinionated about the
// stone-age.io schema, where a thing points at its Nebula identity through a
// `nebula_host` relation exactly as it points at its NATS identity through
// `nats_user`.
const nebulaHostsCollection = "nebula_hosts"

// nebulaHostRecord is this agent's Nebula identity. ConfigYAML embeds the host's
// private key, so it is requested only once Updated says it moved.
//
// For a device-held key (DeviceKey) the config embeds no key: pki.key is a path,
// which deviceNebulaConfig points at the local key.
type nebulaHostRecord struct {
	ConfigYAML string `json:"config_yaml"`
	Updated    string `json:"updated"`
	DeviceKey  bool   `json:"device_key"`
	PublicKey  string `json:"public_key"`
}

// NebulaSource reads this agent's Nebula config from the platform, over Client's
// session: a thing has one platform identity.
type NebulaSource struct {
	client *Client
}

// NebulaSource returns a nebula.Source backed by this platform client.
func (c *Client) NebulaSource() *NebulaSource {
	return &NebulaSource{client: c}
}

func (s *NebulaSource) Name() string { return "platform" }

// Fetch returns the Nebula config the platform holds for this agent, or reports it
// unchanged. Like Client.Sync it probes the `updated` timestamp and reads the
// body, which holds a private key, only when that moved.
//
// An empty knownRevision means the caller has nothing yet, and skips the probe.
func (s *NebulaSource) Fetch(knownRevision string) (nebula.Fetched, error) {
	c := s.client

	c.mu.Lock()
	defer c.mu.Unlock()

	prev := c.loadSession()

	token, record, err := c.authenticate(prev.Token)
	if err != nil {
		return nebula.Fetched{}, err
	}
	if record.NebulaHostID == "" {
		return nebula.Fetched{}, errors.New("thing record has no nebula_host assigned")
	}

	if knownRevision != "" {
		revision, err := c.probeNebulaRevision(token, record.NebulaHostID)
		if err != nil {
			return nebula.Fetched{}, err
		}

		if revision != "" && revision == knownRevision {
			// Bank the refreshed token and leave the key material on the platform.
			prev.Token = token
			prev.NebulaRevision = revision
			c.saveSession(prev)
			return nebula.Fetched{Revision: revision}, nil
		}
	}

	host, err := c.fetchNebulaHost(token, record.NebulaHostID)
	if err != nil {
		return nebula.Fetched{}, err
	}
	// A device-held key: enroll one if the platform has none, and point
	// pki.key at the local key file (devicekeys.go).
	if host.DeviceKey {
		if host, err = c.deviceNebulaConfig(token, record.NebulaHostID, host); err != nil {
			return nebula.Fetched{}, err
		}
	}
	if host.ConfigYAML == "" {
		return nebula.Fetched{}, errors.New("nebula host has no config (is the host active and its network configured on the platform?)")
	}

	// The session is only updated once the config is in hand. Recording a revision
	// the agent never received would make the next probe report "unchanged" for a
	// config it does not have.
	prev.Token = token
	prev.NebulaRevision = host.Updated
	c.saveSession(prev)

	return nebula.Fetched{
		YAML:     host.ConfigYAML,
		Revision: host.Updated,
		Changed:  true,
	}, nil
}

// probeNebulaRevision reads only the Nebula host's `updated` timestamp.
//
// `fields` is honoured on the record CRUD endpoints, unlike on auth responses,
// which is what lets the agent ask about its own config without the private key
// inside it coming back.
func (c *Client) probeNebulaRevision(token, nebulaHostID string) (string, error) {
	req, err := c.newRequest(http.MethodGet,
		c.url("/api/collections/"+nebulaHostsCollection+"/records/"+nebulaHostID, "", "updated"), nil)
	if err != nil {
		return "", err
	}
	c.setAuth(req, token)

	var host nebulaHostRecord
	if err := c.do(req, &host); err != nil {
		return "", fmt.Errorf("failed to probe nebula config revision: %w", err)
	}

	return host.Updated, nil
}

// fetchNebulaHost reads the full Nebula host record, including the config.
// An empty config is Fetch's to refuse: a device-held key has none until it is
// enrolled.
func (c *Client) fetchNebulaHost(token, nebulaHostID string) (*nebulaHostRecord, error) {
	req, err := c.newRequest(http.MethodGet,
		c.url("/api/collections/"+nebulaHostsCollection+"/records/"+nebulaHostID, "", ""), nil)
	if err != nil {
		return nil, err
	}
	c.setAuth(req, token)

	var host nebulaHostRecord
	if err := c.do(req, &host); err != nil {
		return nil, fmt.Errorf("failed to read nebula config: %w", err)
	}

	return &host, nil
}
