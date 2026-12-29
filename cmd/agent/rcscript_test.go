package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The order is what makes rc.conf count: load_rc_config after rcvar and before the
// default, and all of it before run_rc_command.
func TestRCScript(t *testing.T) {
	at := 0
	for _, want := range []string{
		". /etc/rc.subr", `name="agent"`, `rcvar="agent_enable"`, `load_rc_config "$name"`,
		`: ${agent_enable:="YES"}`, "export IS_DAEMON=1", `run_rc_command "$1"`,
	} {
		i := strings.Index(rcScript[at:], "\n"+want+"\n")
		if i < 0 {
			t.Fatalf("%q is missing, or comes too early", want)
		}
		at += i + 1
	}
	if strings.Contains(rcScript, "agent_env=") {
		t.Error("agent_env belongs to rc.conf")
	}

	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to check the syntax with")
	}
	cmd := exec.Command(sh, "-n")
	cmd.Stdin = strings.NewReader(rcScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("sh -n: %v\n%s", err, out)
	}
}
