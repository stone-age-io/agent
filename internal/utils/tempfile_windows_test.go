//go:build windows

package utils

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func dacl(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd.String()
}

// The agent's files are under C:\ProgramData, where every local user can read
// by inheritance. A 0600 file must not inherit that, and replacing a file
// written by an older agent must fix it.
func TestWriteFileAtomicSecretIsNotReadableByUsers(t *testing.T) {
	dir := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;FRFX;;;BU)")
	if err != nil {
		t.Fatal(err)
	}
	list, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, list, nil); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "device.creds")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := dacl(t, path); !strings.Contains(got, ";;;BU)") {
		t.Fatalf("a plain write should inherit Users access, or this test proves nothing: %s", got)
	}

	for _, body := range []string{"first", "second"} {
		if err := WriteFileAtomic(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := dacl(t, path)
		if !strings.HasPrefix(got, "D:P") || strings.Contains(got, ";;;BU)") {
			t.Errorf("secret inherits access from its directory: %s", got)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != body {
			t.Errorf("owner reads %q, %v; want %q", data, err, body)
		}
	}

	// The leaf config holds no secret, and a nats-server that runs as another
	// account has to read it.
	public := filepath.Join(dir, "nats-leaf.conf")
	if err := WriteFileAtomic(public, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := dacl(t, public); !strings.Contains(got, ";;;BU)") {
		t.Errorf("a 0644 file should stay readable: %s", got)
	}
}
