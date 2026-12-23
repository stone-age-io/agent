package edge

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/stone-age-io/agent/internal/platform"
	"github.com/stone-age-io/agent/internal/utils"
)

// LeafConfName is the file the bootstrap writes the leaf server config to. It is
// also what the embedded server loads by default, so the one-shot and the daemon
// agree without the operator naming the path twice.
const LeafConfName = "nats-leaf.conf"

// WriteLeafConfig turns a platform leaf config into the two files a stock
// nats-server needs: nats-leaf.conf and the credentials it references. It does
// not use the network.
//
// The creds file is 0600, because it embeds the nkey seed. The conf is 0644: it
// carries only public trust material and paths. Both go through a temp file and a
// rename, so a reload or a reconnect never reads a half-written file.
func WriteLeafConfig(lc *platform.LeafConfig, outputDir, credsFile, mqttListen string) (confPath, credsPath string, err error) {
	// 0755 matches the conf's 0644: it holds only public trust material. The
	// creds are the secret, and they are written 0600.
	if err := os.MkdirAll(outputDir, 0o755); err != nil { //nolint:gosec // G301, see above
		return "", "", err
	}

	// The creds go beside the conf, which names them by ABSOLUTE path (see
	// leafConf). So the pair is not relocatable: after a move, re-run
	// `agent -leaf-config` there.
	credsPath = filepath.Join(outputDir, filepath.Base(credsFile))
	if err := utils.WriteFileAtomic(credsPath, []byte(lc.Creds), 0o600); err != nil {
		return "", "", fmt.Errorf("write creds: %w", err)
	}

	conf, err := leafConf(lc, outputDir, credsFile, mqttListen)
	if err != nil {
		return "", "", err
	}
	confPath = filepath.Join(outputDir, LeafConfName)
	if err := utils.WriteFileAtomic(confPath, []byte(conf), 0o644); err != nil {
		return "", "", fmt.Errorf("write %s: %w", LeafConfName, err)
	}

	return confPath, credsPath, nil
}
