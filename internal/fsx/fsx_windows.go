//go:build windows

package fsx

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"syscall"
	"time"
	"unsafe"
)

var (
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procConvertSDDL          = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procGetSDDacl            = advapi32.NewProc("GetSecurityDescriptorDacl")
	procSetNamedSecurityInfo = advapi32.NewProc("SetNamedSecurityInfoW")
	procLocalFree            = kernel32.NewProc("LocalFree")
)

const (
	sddlRevision1                    = 1
	seFileObject                     = 1
	daclSecurityInformation          = 0x00000004
	protectedDACLSecurityInformation = 0x80000000
)

// Restrict replaces the access list of path with one that grants full
// control to the current user and to SYSTEM and nothing to anyone else, and
// stops the file from inheriting wider access from its directory. Unix mode
// bits have no effect on Windows, so without this a secrets or state file is
// readable by whoever can read the folder it is in.
func Restrict(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("cannot determine the current user to protect %s: %w", path, err)
	}
	// D:P = a protected DACL (no inherited entries). FA = full access.
	// OICI makes a directory's entries apply to what is created inside it.
	flags := ""
	if info.IsDir() {
		flags = "OICI"
	}
	sddl := fmt.Sprintf("D:P(A;%s;FA;;;%s)(A;%s;FA;;;SY)", flags, u.Uid, flags)

	sddlPtr, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return err
	}
	var sd uintptr
	if r, _, callErr := procConvertSDDL.Call(
		uintptr(unsafe.Pointer(sddlPtr)), sddlRevision1, uintptr(unsafe.Pointer(&sd)), 0,
	); r == 0 {
		return fmt.Errorf("cannot build an access list for %s: %w", path, callErr)
	}
	defer func() { _, _, _ = procLocalFree.Call(sd) }()

	var present, defaulted int32
	var dacl uintptr
	if r, _, callErr := procGetSDDacl.Call(
		sd, uintptr(unsafe.Pointer(&present)), uintptr(unsafe.Pointer(&dacl)), uintptr(unsafe.Pointer(&defaulted)),
	); r == 0 || present == 0 {
		return fmt.Errorf("cannot read the access list built for %s: %w", path, callErr)
	}

	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if r, _, _ := procSetNamedSecurityInfo.Call(
		uintptr(unsafe.Pointer(pathPtr)), seFileObject,
		daclSecurityInformation|protectedDACLSecurityInformation,
		0, 0, dacl, 0,
	); r != 0 {
		return fmt.Errorf("cannot restrict %s to the current user: %w", path, syscall.Errno(r))
	}
	return nil
}

// Replace moves src over dst. On Windows the move fails while another
// process has dst open (an editor, antivirus, a backup agent), which is
// usually over within milliseconds, so it is retried briefly.
func Replace(src, dst string) error {
	const (
		errAccessDenied     = syscall.Errno(5)
		errSharingViolation = syscall.Errno(32)
		errLockViolation    = syscall.Errno(33)
	)
	var err error
	delay := 5 * time.Millisecond
	for attempt := 0; attempt < 12; attempt++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		var errno syscall.Errno
		if !errors.As(err, &errno) || (errno != errAccessDenied && errno != errSharingViolation && errno != errLockViolation) {
			return err
		}
		time.Sleep(delay)
		if delay < 320*time.Millisecond {
			delay *= 2
		}
	}
	return fmt.Errorf("%w (another program is holding %s open)", err, dst)
}

// syncDir is not needed on Windows: directory metadata is journaled by NTFS
// and a directory handle cannot be flushed this way.
func syncDir(string) {}
