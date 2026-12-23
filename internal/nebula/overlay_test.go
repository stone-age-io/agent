//go:build !race

// Not in race builds: Nebula 1.12's disabled TUN sets its channel to nil in
// Close while a reader may be in Read (overlay/tun_disabled.go), so every stop
// here is a race report about Nebula's code. CI and `make test` run this
// package a second time without -race.

package nebula

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/slackhq/nebula/cert"
	"golang.org/x/crypto/curve25519"
)

// These tests run real Nebula hosts on loopback. `tun.disabled` means no TUN
// device and no root, while handshakes are real, so the rule they pin can be
// tested here: the last config the agent has is never stopped because a
// lighthouse did not answer.

const lighthouseIP = "10.9.0.1"

// testMesh is a CA and one lighthouse address, which has nothing listening
// until startLighthouse.
type testMesh struct {
	t     *testing.T
	ca    cert.Certificate
	caKey ed25519.PrivateKey
	port  int
}

func newTestMesh(t *testing.T) *testMesh {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := (&cert.TBSCertificate{
		Version: cert.Version1, Name: "ca", IsCA: true, Curve: cert.Curve_CURVE25519,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(2 * time.Hour), PublicKey: pub,
	}).Sign(nil, cert.Curve_CURVE25519, key)
	if err != nil {
		t.Fatal(err)
	}
	return &testMesh{t: t, ca: ca, caKey: key, port: freeUDPPort(t)}
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// config is a Nebula config for one host. lighthousePort is where the host
// looks for the lighthouse; 0 makes this host the lighthouse.
func (m *testMesh) config(name, ip string, lighthousePort int) string {
	m.t.Helper()
	priv := make([]byte, curve25519.ScalarSize)
	if _, err := rand.Read(priv); err != nil {
		m.t.Fatal(err)
	}
	pub, err := curve25519.X25519(priv, curve25519.Basepoint)
	if err != nil {
		m.t.Fatal(err)
	}
	crt, err := (&cert.TBSCertificate{
		Version: cert.Version1, Name: name, Curve: cert.Curve_CURVE25519,
		Networks:  []netip.Prefix{netip.MustParsePrefix(ip + "/24")},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), PublicKey: pub,
	}).Sign(m.ca, cert.Curve_CURVE25519, m.caKey)
	if err != nil {
		m.t.Fatal(err)
	}

	pem := func(b []byte, err error) string {
		if err != nil {
			m.t.Fatal(err)
		}
		return "    " + strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", "\n    ")
	}
	role := fmt.Sprintf("static_host_map:\n  %q: [\"127.0.0.1:%d\"]\n"+
		"lighthouse:\n  interval: 1\n  hosts: [%q]\nlisten: {host: 127.0.0.1, port: 0}\n",
		lighthouseIP, lighthousePort, lighthouseIP)
	if lighthousePort == 0 {
		role = fmt.Sprintf("lighthouse: {am_lighthouse: true}\nlisten: {host: 127.0.0.1, port: %d}\n", m.port)
	}
	return fmt.Sprintf("pki:\n  ca: |\n%s\n  cert: |\n%s\n  key: |\n%s\n%s"+
		"tun: {disabled: true}\nfirewall:\n"+
		"  outbound: [{port: any, proto: any, host: any}]\n"+
		"  inbound: [{port: any, proto: any, host: any}]\n",
		pem(m.ca.MarshalPEM()), pem(crt.MarshalPEM()),
		pem(cert.MarshalPrivateKeyToPEM(cert.Curve_CURVE25519, priv), nil), role)
}

func (m *testMesh) startLighthouse() {
	m.t.Helper()
	lh := testManager(m.t, &fakeSource{fetched: Fetched{
		YAML: m.config("lighthouse", lighthouseIP, 0), Revision: "lh", Changed: true,
	}})
	if err := lh.Start(); err != nil {
		m.t.Fatalf("start the lighthouse: %v", err)
	}
	m.t.Cleanup(lh.Stop)
}

// overlayManager is a manager with a short verify window and, if cached is not
// empty, a config in its cache.
func overlayManager(t *testing.T, src Source, cached string) *Manager {
	t.Helper()
	m := testManager(t, src)
	m.verifyTimeout = time.Second
	if cached != "" {
		if err := os.WriteFile(m.cacheFile, []byte(cached), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(m.Stop)
	return m
}

func waitForLighthouse(t *testing.T, m *Manager) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if m.Health().LighthouseUp {
			return
		}
	}
	t.Fatal("the host never reached the lighthouse")
}

// A site that boots before its uplink: the platform and the lighthouse are both
// unreachable. Nebula must stay up on the cache and join by itself later.
func TestBootOnCacheJoinsWhenTheLighthouseReturns(t *testing.T) {
	mesh := newTestMesh(t)
	m := overlayManager(t, &fakeSource{err: errors.New("platform unreachable")},
		mesh.config("host", "10.9.0.2", mesh.port))

	if err := m.Start(); err != nil {
		t.Fatalf("Start() = %v, want Nebula running on the cache", err)
	}
	mesh.startLighthouse()
	waitForLighthouse(t, m)
}

// The first config a device ever gets has nothing to fall back to.
func TestFirstConfigIsKeptWithoutALighthouse(t *testing.T) {
	mesh := newTestMesh(t)
	host := mesh.config("host", "10.9.0.2", mesh.port)
	m := overlayManager(t, &fakeSource{fetched: Fetched{YAML: host, Revision: "r1", Changed: true}}, "")

	if err := m.Start(); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if h := m.Health(); !h.Running || h.RolledBack || h.ConfigRevision != "r1" {
		t.Errorf("Health() = %+v, want running on r1", h)
	}
}

// Rollback still works at boot: a new config that cannot reach the mesh loses
// to a different one in the cache that can.
func TestBootFallsBackToADifferentCachedConfig(t *testing.T) {
	mesh := newTestMesh(t)
	mesh.startLighthouse()
	good := mesh.config("host", "10.9.0.2", mesh.port)
	bad := mesh.config("host", "10.9.0.2", freeUDPPort(t))
	m := overlayManager(t, &fakeSource{fetched: Fetched{YAML: bad, Revision: "bad", Changed: true}}, good)

	if err := m.Start(); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	waitForLighthouse(t, m)
	if !m.Health().RolledBack {
		t.Error("RolledBack = false on the cached config")
	}
	if got, _ := m.readCache(); got != good {
		t.Error("the config that failed replaced the cached one")
	}
}

// A bad config is rolled back, and the rollback itself is not stopped when the
// lighthouse is down, which is the second case.
func TestSyncRollsBackAndStaysUp(t *testing.T) {
	for _, lighthouseUp := range []bool{true, false} {
		t.Run(fmt.Sprintf("lighthouse up %v", lighthouseUp), func(t *testing.T) {
			mesh := newTestMesh(t)
			good := mesh.config("host", "10.9.0.2", mesh.port)
			src := &fakeSource{fetched: Fetched{YAML: good, Revision: "good", Changed: true}}
			m := overlayManager(t, src, "")
			if err := m.Start(); err != nil {
				t.Fatal(err)
			}
			if lighthouseUp {
				mesh.startLighthouse()
				waitForLighthouse(t, m)
			}

			src.fetched = Fetched{YAML: mesh.config("host", "10.9.0.3", freeUDPPort(t)), Revision: "bad", Changed: true}
			if _, err := m.Sync(); err == nil {
				t.Fatal("Sync() adopted a config that reached no lighthouse")
			}
			if h := m.Health(); !h.Running || !h.RolledBack || h.ConfigRevision != "good" {
				t.Fatalf("Health() = %+v, want running on the good config, rolled back", h)
			}

			if !lighthouseUp {
				mesh.startLighthouse()
			}
			waitForLighthouse(t, m)
		})
	}
}

// Once the platform answers with the config the cache already had, only the
// revision changes. A second apply would drop every tunnel.
func TestSyncToTheRunningConfigDoesNotRestart(t *testing.T) {
	mesh := newTestMesh(t)
	host := mesh.config("host", "10.9.0.2", mesh.port)
	src := &fakeSource{err: errors.New("platform unreachable")}
	m := overlayManager(t, src, host)
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	before := m.control

	src.err, src.fetched = nil, Fetched{YAML: host, Revision: "r1", Changed: true}
	if changed, err := m.Sync(); changed || err != nil {
		t.Errorf("Sync() = %v, %v, want no change", changed, err)
	}
	if m.control != before {
		t.Error("Nebula was restarted for a config it was already running")
	}
	if h := m.Health(); h.RolledBack || h.ConfigRevision != "r1" {
		t.Errorf("Health() = %+v, want r1 and not rolled back", h)
	}
}

// After a failed start, Sync and Restart both try the cache. The nebula check
// tells the operator to send a restart in exactly this state.
func TestSyncAndRestartBringUpAStoppedOverlay(t *testing.T) {
	for name, bringUp := range map[string]func(*Manager) error{
		"sync":    func(m *Manager) error { _, err := m.Sync(); return err },
		"restart": (*Manager).Restart,
	} {
		t.Run(name, func(t *testing.T) {
			mesh := newTestMesh(t)
			m := overlayManager(t, &fakeSource{err: errors.New("platform unreachable")},
				mesh.config("host", "10.9.0.2", mesh.port))
			if err := bringUp(m); err != nil {
				t.Fatalf("%s with nothing running: %v", name, err)
			}
			// Again, now that it runs and still has no lighthouse.
			if err := m.Restart(); err != nil {
				t.Fatalf("Restart() without a lighthouse: %v", err)
			}
			if !m.Health().Running {
				t.Error("the overlay is not running")
			}
		})
	}
}
