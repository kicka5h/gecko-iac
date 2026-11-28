package fsx

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWriteFileAtomicReplacesAndRestricts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	if err := WriteFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("two")); err != nil {
		t.Fatalf("replacing an existing file: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "two" {
		t.Errorf("content = %q", data)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("temporary files were left behind: %v", entries)
	}
	assertPrivate(t, path)
}

// A second process reading the file (another gecko command, an antivirus
// scan) must not make a write fail. On Windows a file cannot be replaced
// while someone has it open, so the replacement has to wait for the reader.
func TestReplaceWaitsForABriefReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := WriteFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = reader.Close()
		close(released)
	}()
	if err := WriteFileAtomic(path, []byte("two")); err != nil {
		t.Fatalf("replacing a file that a reader had open briefly: %v", err)
	}
	<-released
	if data, _ := os.ReadFile(path); string(data) != "two" {
		t.Errorf("content = %q", data)
	}
}

func TestMkdirPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "state")
	if err := MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if err := MkdirPrivate(dir); err != nil {
		t.Fatalf("second call: %v", err)
	}
	assertPrivate(t, dir)
	// The owner can still use it.
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o600); err != nil {
		t.Errorf("owner cannot write into the private directory: %v", err)
	}
}

// assertPrivate checks that nobody but the owner (and, on Windows, SYSTEM)
// has access to path.
func assertPrivate(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s has mode %o; group and others must have no access", path, perm)
		}
		return
	}
	out, err := exec.Command("icacls", path).CombinedOutput()
	if err != nil {
		t.Fatalf("icacls: %v\n%s", err, out)
	}
	acl := string(out)
	for _, wide := range []string{"Everyone", "BUILTIN\\Users", "Authenticated Users", "(I)"} {
		if strings.Contains(acl, wide) {
			t.Errorf("%s is accessible beyond its owner (found %q):\n%s", path, wide, acl)
		}
	}
	if !strings.Contains(acl, "NT AUTHORITY\\SYSTEM") {
		t.Errorf("expected an explicit SYSTEM entry on %s:\n%s", path, acl)
	}
}
