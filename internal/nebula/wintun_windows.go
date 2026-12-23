//go:build windows

package nebula

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// windowsTunHint returns the note to append when Nebula fails to start on Windows.
//
// Nebula loads wintun.dll from a fixed path relative to the executable, and when
// it is missing the error names neither the DLL nor the path.
//
// This is a hint on a failure, not a preflight check. A check would hard-code a
// path out of Nebula's internals, and refuse to start a working host if it moved.
func windowsTunHint() string {
	arch := runtime.GOARCH
	if arch == "386" {
		// wintun ships 386 as x86, and Nebula matches that when it builds the path.
		arch = "x86"
	}

	exe, err := os.Executable()
	if err != nil {
		return "\n\nIf this is a Wintun error: Nebula needs wintun.dll under dist\\windows\\wintun\\bin\\" + arch + " beside the agent executable. See docs/nebula.md."
	}

	want := filepath.Join(filepath.Dir(exe), "dist", "windows", "wintun", "bin", arch, "wintun.dll")
	if _, statErr := os.Stat(want); statErr == nil {
		// The DLL is where Nebula looks, so this failure is something else and a
		// Wintun hint would only mislead.
		return ""
	}

	return fmt.Sprintf("\n\nIf this is a Wintun error: no wintun.dll at %s. Nebula on Windows needs it there, and it is not shipped with the agent. See docs/nebula.md.", want)
}
