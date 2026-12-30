//go:build windows

package utils

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ownerOnlySDDL is 0600 on Windows: full access for SYSTEM, Administrators and
// the file's owner, and nobody else. P stops the directory's rules from being
// inherited, which is the point: C:\ProgramData lets every local user read.
const ownerOnlySDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)"

// createTemp creates a temp file in dir. Windows ignores the mode bits, so a
// mode that gives group and others nothing becomes an access list instead.
//
// The list is given to CreateFile, not set afterwards: another user could open
// the file in between, and would keep that access once the secret was written.
func createTemp(dir string, perm os.FileMode) (*os.File, error) {
	if perm&0o077 != 0 {
		return os.CreateTemp(dir, ".tmp-*")
	}

	sd, err := windows.SecurityDescriptorFromString(ownerOnlySDDL)
	if err != nil {
		return nil, fmt.Errorf("build access list: %w", err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))

	name := filepath.Join(dir, ".tmp-"+rand.Text())
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(namePtr, windows.GENERIC_WRITE, 0, sa,
		windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "create", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}
