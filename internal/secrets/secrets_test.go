package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testStore opens a store with a low iteration count so tests stay fast.
func testStore(t *testing.T, path, pass string) *Store {
	t.Helper()
	s, err := Open(path, pass)
	if err != nil {
		t.Fatal(err)
	}
	s.iterations = 10
	return s
}

func TestRoundTripAndScopes(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gecko", FileName)
	s := testStore(t, path, "pw")

	if err := s.Set("", "db.password", "shared"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("prod", "db.password", "prod-only"); err != nil {
		t.Fatal(err)
	}

	reopened := testStore(t, path, "pw")
	for ws, want := range map[string]string{"": "shared", "dev": "shared", "prod": "prod-only"} {
		got, err := reopened.Get(ws, "db.password")
		if err != nil || got != want {
			t.Errorf("Get(%q) = %q, %v; want %q", ws, got, err, want)
		}
	}
	if _, err := reopened.Get("dev", "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key: %v", err)
	}

	entries, err := reopened.List()
	if err != nil || len(entries) != 2 || entries[0].Workspace != "" || entries[1].Workspace != "prod" {
		t.Errorf("List = %+v, %v", entries, err)
	}

	existed, err := reopened.Delete("prod", "db.password")
	if err != nil || !existed {
		t.Fatalf("Delete = %v, %v", existed, err)
	}
	if got, _ := reopened.Get("prod", "db.password"); got != "shared" {
		t.Errorf("after deleting the workspace value, prod sees %q", got)
	}
	if existed, _ := reopened.Delete("prod", "db.password"); existed {
		t.Error("deleting a missing secret reported success")
	}
}

func TestWrongPassphraseAndTampering(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := testStore(t, path, "right")
	if err := s.Set("", "k", "v"); err != nil {
		t.Fatal(err)
	}

	if _, err := testStore(t, path, "wrong").Get("", "k"); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("wrong passphrase: %v", err)
	}

	// Lowering the iteration count in the header must not go unnoticed.
	raw, _ := os.ReadFile(path)
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	env.Iterations = 1
	tampered, _ := json.Marshal(env)
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore(t, path, "right").Get("", "k"); err == nil {
		t.Error("tampered header accepted")
	}
}

func TestFileHasNoPlaintextAndFreshSaltPerSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := testStore(t, path, "pw")
	if err := s.Set("", "token", "super-secret-value"); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	if strings.Contains(string(first), "super-secret-value") || strings.Contains(string(first), "token") {
		t.Error("store file contains plaintext")
	}
	var a, b envelope
	_ = json.Unmarshal(first, &a)
	if a.KDF != kdfName || a.Version != formatVersion || a.Salt == "" {
		t.Errorf("unexpected header: %+v", a)
	}
	if err := s.Set("", "token", "super-secret-value"); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	_ = json.Unmarshal(second, &b)
	if a.Salt == b.Salt || a.Nonce == b.Nonce {
		t.Error("salt or nonce reused across saves")
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("store is readable by others: %v", info.Mode().Perm())
	}
	leftovers, _ := filepath.Glob(path + ".tmp-*")
	if len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}
}

func TestStoresAreIndependent(t *testing.T) {
	a := testStore(t, filepath.Join(t.TempDir(), FileName), "pw-a")
	b := testStore(t, filepath.Join(t.TempDir(), FileName), "pw-b")
	if err := a.Set("", "proxmox.api.token", "customer-a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Set("", "proxmox.api.token", "customer-b"); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.Get("", "proxmox.api.token"); v != "customer-a" {
		t.Errorf("store A = %q", v)
	}
	if v, _ := b.Get("", "proxmox.api.token"); v != "customer-b" {
		t.Errorf("store B = %q", v)
	}
	// B's passphrase does not open A.
	if _, err := testStore(t, a.Path(), "pw-b").Get("", "proxmox.api.token"); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("store A opened with B's passphrase: %v", err)
	}
}

func TestLegacyStoreIsReadAndUpgraded(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	key := sha256.Sum256([]byte("old-pw"))
	block, _ := aes.NewCipher(key[:])
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	sealed := gcm.Seal(nonce, nonce, []byte(`{"db.password":"legacy"}`), nil)
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(sealed)), 0o600); err != nil {
		t.Fatal(err)
	}

	s := testStore(t, path, "old-pw")
	if v, err := s.Get("dev", "db.password"); err != nil || v != "legacy" {
		t.Fatalf("legacy read = %q, %v", v, err)
	}
	if err := s.Set("", "new", "x"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var env envelope
	if json.Unmarshal(raw, &env) != nil || env.Version != formatVersion {
		t.Error("store was not rewritten in the current format")
	}
	if v, _ := s.Get("", "db.password"); v != "legacy" {
		t.Error("legacy secret lost in upgrade")
	}
}

func TestRekey(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s := testStore(t, path, "old")
	_ = s.Set("", "k", "v")
	if err := s.Rekey("new"); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore(t, path, "old").Get("", "k"); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("old passphrase still works: %v", err)
	}
	if v, err := testStore(t, path, "new").Get("", "k"); err != nil || v != "v" {
		t.Errorf("new passphrase: %q, %v", v, err)
	}
}

func TestEnvFallbackAndDefaultPath(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), FileName), "pw")
	t.Setenv("GECKO_SECRET_PROXMOX_API_TOKEN", "from-env")
	if v, err := s.Get("dev", "proxmox.api.token"); err != nil || v != "from-env" {
		t.Errorf("env fallback = %q, %v", v, err)
	}

	t.Setenv(EnvFile, "")
	p, err := DefaultPath("/srv/customer-a")
	if err != nil || p != filepath.Join("/srv/customer-a", ".gecko", FileName) {
		t.Errorf("DefaultPath = %q, %v", p, err)
	}
	t.Setenv(EnvFile, "/vault/a.gecko")
	if p, _ := DefaultPath("/srv/customer-a"); p != "/vault/a.gecko" {
		t.Errorf("%s not honored: %q", EnvFile, p)
	}
	if _, err := DefaultPath(""); err != nil {
		t.Errorf("env path should not need a project dir: %v", err)
	}
}

func TestPassphraseFromEnv(t *testing.T) {
	t.Setenv(EnvPassphrase, "")
	t.Setenv(EnvPassphraseFile, "")
	if _, ok, err := PassphraseFromEnv(); ok || err != nil {
		t.Errorf("unset: ok=%v err=%v", ok, err)
	}
	f := filepath.Join(t.TempDir(), "pw")
	_ = os.WriteFile(f, []byte("from-file\r\nignored\n"), 0o600)
	t.Setenv(EnvPassphraseFile, f)
	if p, ok, err := PassphraseFromEnv(); !ok || err != nil || p != "from-file" {
		t.Errorf("file: %q ok=%v err=%v", p, ok, err)
	}
	t.Setenv(EnvPassphrase, "direct")
	if p, _, _ := PassphraseFromEnv(); p != "direct" {
		t.Errorf("env should win: %q", p)
	}
}
