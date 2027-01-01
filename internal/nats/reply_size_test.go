package nats

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/micro"
	"github.com/stone-age-io/agent/internal/config"
)

// A reply over max_payload cannot be sent, and used to reach the caller as a
// timeout. cmd.logs is the command that runs the same on every platform.
func TestOversizedReplyIsAnErrorNotATimeout(t *testing.T) {
	log := filepath.Join(t.TempDir(), "big.log")
	line := strings.Repeat("x", 999) + "\n"
	if err := os.WriteFile(log, []byte(strings.Repeat(line, 3000)), 0o600); err != nil {
		t.Fatal(err)
	}

	url := runServer(t, []string{">"})
	startAgent(t, url, func(cfg *config.Config) { cfg.Commands.AllowedLogPaths = []string{log} })
	ops := connectOps(t, url)

	fetch := func(lines int) (map[string]any, string) {
		data, _ := json.Marshal(map[string]any{"log_path": log, "lines": lines})
		msg := request(t, ops, "agents.srv-01.cmd.logs", string(data))
		var body map[string]any
		if err := json.Unmarshal(msg.Data, &body); err != nil {
			t.Fatalf("reply is not JSON: %q", msg.Data)
		}
		return body, msg.Header.Get(micro.ErrorCodeHeader)
	}

	body, code := fetch(3000)
	if body["status"] != "error" || code != codeInternal {
		t.Errorf("status = %v, code = %q, want error and %s", body["status"], code, codeInternal)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "reply too large") {
		t.Errorf("error = %q, want it to say the reply is too large", msg)
	}

	if body, _ := fetch(500); body["status"] != "success" {
		t.Errorf("a smaller request: status = %v, want success", body["status"])
	}
}

func TestFitExecResponse(t *testing.T) {
	const limit = 10_000
	tests := []struct {
		name   string
		output string
		cut    bool
	}{
		{"short output is untouched", "ok", false},
		{"plain text", "START" + strings.Repeat("a", 50_000) + "END", true},
		{"escaping that grows the body", "START" + strings.Repeat("\x01", 50_000) + "END", true},
		{"escaping only in the tail", "START" + strings.Repeat("a", 50_000) + strings.Repeat("\x01", 50_000) + "END", true},
		{"JSON becomes a string", `["START` + strings.Repeat("a", 50_000) + `END"]`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := fitExecResponse(execResponse("x.sh", tt.output, 3, errors.New("command exited with code 3")), tt.output, limit)

			raw, err := json.Marshal(resp)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) > limit {
				t.Errorf("reply is %d bytes, limit %d", len(raw), limit)
			}
			if resp.Status != "error" || resp.ExitCode == nil || *resp.ExitCode != 3 {
				t.Errorf("status or exit code lost: %+v", resp)
			}
			var out string
			if err := json.Unmarshal(resp.Output, &out); err != nil {
				t.Fatalf("output is not a string: %v", err)
			}
			if !tt.cut {
				if out != tt.output {
					t.Errorf("output = %q, want it unchanged", out)
				}
				return
			}
			if !strings.Contains(out, "[output truncated:") || !strings.Contains(out, "START") || !strings.Contains(out, "END") {
				t.Error("output must keep its start and end and mark the cut")
			}
			if len(raw) < limit/4 {
				t.Errorf("reply is only %d bytes of %d: cut far more than needed", len(raw), limit)
			}
		})
	}
}

// A command that prints more than max_payload still delivers its exit code.
func TestOversizedExecOutputArrivesShortened(t *testing.T) {
	command := `head -c 2000000 /dev/zero | tr '\0' x`
	if runtime.GOOS == "windows" {
		command = `'x' * 2000000`
	}

	url := runServer(t, []string{">"})
	startAgent(t, url, func(cfg *config.Config) {
		cfg.Commands.AllowedCommands = []string{command}
		cfg.Commands.Timeout = 30 * time.Second
	})
	ops := connectOps(t, url)

	data, _ := json.Marshal(map[string]string{"command": command})
	msg, err := ops.Request("agents.srv-01.cmd.exec", data, 40*time.Second)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	var body struct {
		Status   string `json:"status"`
		ExitCode *int   `json:"exit_code"`
		Output   string `json:"output"`
	}
	if err := json.Unmarshal(msg.Data, &body); err != nil {
		t.Fatalf("unmarshal reply: %v", err)
	}
	if body.Status != "success" || body.ExitCode == nil || *body.ExitCode != 0 {
		t.Errorf("status = %q, exit_code = %v, want success and 0", body.Status, body.ExitCode)
	}
	if !strings.Contains(body.Output, "[output truncated:") {
		t.Error("the cut is not marked")
	}
}
