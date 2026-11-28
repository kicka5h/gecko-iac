// Package secrets stores sensitive values for a Gecko project.
//
// Each project has its own encrypted store with its own salt and passphrase,
// so unlocking one project's secrets never unlocks another's. Inside a store,
// a secret is either project-wide or scoped to one workspace.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SecretBackend is a flat key/value view of secrets.
type SecretBackend interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
	List() ([]string, error)
}

const (
	// FileName is the store's file name inside a project's .gecko directory.
	FileName = "secrets.gecko"

	// EnvFile overrides where a project's store lives.
	EnvFile = "GECKO_SECRETS_FILE"
	// EnvPassphrase supplies the passphrase without a prompt.
	EnvPassphrase = "GECKO_SECRETS_PASSPHRASE"
	// EnvPassphraseFile names a file whose first line is the passphrase.
	EnvPassphraseFile = "GECKO_SECRETS_PASSPHRASE_FILE"

	formatName    = "gecko-secrets"
	formatVersion = 2
	kdfName       = "pbkdf2-sha256"
	// kdfIterations follows current guidance for PBKDF2-HMAC-SHA256.
	kdfIterations = 600_000
	saltSize      = 16
	keySize       = 32
)

// ErrNotFound is returned when a secret does not exist in any scope.
var ErrNotFound = errors.New("secret not found")

// ErrWrongPassphrase is returned when the store cannot be decrypted.
var ErrWrongPassphrase = errors.New("cannot decrypt the secrets store: wrong passphrase, or the file is damaged")

// envelope is the on-disk format. Everything except Data is public; it is
// bound to the ciphertext as additional authenticated data so the KDF
// parameters cannot be swapped without detection.
type envelope struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Data       string `json:"data"`
}

func (e *envelope) aad() []byte {
	return []byte(fmt.Sprintf("%s|%d|%s|%d|%s", e.Format, e.Version, e.KDF, e.Iterations, e.Salt))
}

// contents is the decrypted payload.
type contents struct {
	// Project holds secrets visible in every workspace.
	Project map[string]string `json:"project"`
	// Workspaces holds secrets visible in one workspace only.
	Workspaces map[string]map[string]string `json:"workspaces"`
}

func newContents() *contents {
	return &contents{Project: map[string]string{}, Workspaces: map[string]map[string]string{}}
}

// Store is one project's encrypted secrets file.
type Store struct {
	path       string
	passphrase string
	iterations int // overridable in tests
}

// DefaultPath returns where a project's store lives: $GECKO_SECRETS_FILE if
// set, otherwise <project>/.gecko/secrets.gecko.
func DefaultPath(projectDir string) (string, error) {
	if p := strings.TrimSpace(os.Getenv(EnvFile)); p != "" {
		return p, nil
	}
	if projectDir == "" {
		return "", fmt.Errorf("cannot locate the secrets store: no project directory and %s is not set", EnvFile)
	}
	return filepath.Join(projectDir, ".gecko", FileName), nil
}

// Open returns the store at path. The file is read lazily, so opening a store
// that does not exist yet is not an error.
func Open(path, passphrase string) (*Store, error) {
	if path == "" {
		return nil, errors.New("secrets store path is empty")
	}
	if passphrase == "" {
		return nil, errors.New("secrets passphrase is empty")
	}
	return &Store{path: path, passphrase: passphrase, iterations: kdfIterations}, nil
}

// Path returns the store's file path.
func (s *Store) Path() string { return s.path }

// Exists reports whether the store file is present.
func (s *Store) Exists() bool {
	_, err := os.Stat(s.path)
	return err == nil
}

func (s *Store) load() (*contents, error) {
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return newContents(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read secrets store %s: %w", s.path, err)
	}

	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Format != formatName {
		return s.loadLegacy(raw)
	}
	if env.Version != formatVersion {
		return nil, fmt.Errorf("secrets store %s has format version %d; this version of Gecko reads version %d",
			s.path, env.Version, formatVersion)
	}
	if env.KDF != kdfName || env.Iterations <= 0 {
		return nil, fmt.Errorf("secrets store %s uses an unsupported key derivation (%s)", s.path, env.KDF)
	}
	salt, err1 := base64.StdEncoding.DecodeString(env.Salt)
	nonce, err2 := base64.StdEncoding.DecodeString(env.Nonce)
	data, err3 := base64.StdEncoding.DecodeString(env.Data)
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, fmt.Errorf("secrets store %s is damaged (bad encoding)", s.path)
	}
	gcm, err := s.cipher(salt, env.Iterations)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("secrets store %s is damaged (bad nonce)", s.path)
	}
	plain, err := gcm.Open(nil, nonce, data, env.aad())
	if err != nil {
		return nil, ErrWrongPassphrase
	}
	c := newContents()
	if err := json.Unmarshal(plain, c); err != nil {
		return nil, fmt.Errorf("secrets store %s is damaged (bad payload)", s.path)
	}
	if c.Project == nil {
		c.Project = map[string]string{}
	}
	if c.Workspaces == nil {
		c.Workspaces = map[string]map[string]string{}
	}
	return c, nil
}

// loadLegacy reads the first store format: base64(nonce || AES-GCM) with the
// key taken straight from SHA-256(passphrase). Its secrets become
// project-wide, and the next save rewrites the file in the current format.
func (s *Store) loadLegacy(raw []byte) (*contents, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("secrets store %s is not in a format Gecko recognizes", s.path)
	}
	key := sha256.Sum256([]byte(s.passphrase))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(decoded) < gcm.NonceSize() {
		return nil, fmt.Errorf("secrets store %s is damaged (too short)", s.path)
	}
	plain, err := gcm.Open(nil, decoded[:gcm.NonceSize()], decoded[gcm.NonceSize():], nil)
	if err != nil {
		return nil, ErrWrongPassphrase
	}
	c := newContents()
	if err := json.Unmarshal(plain, &c.Project); err != nil {
		return nil, fmt.Errorf("secrets store %s is damaged (bad payload)", s.path)
	}
	return c, nil
}

func (s *Store) cipher(salt []byte, iterations int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, s.passphrase, salt, iterations, keySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// save encrypts under a fresh salt and nonce and replaces the file
// atomically: a crash leaves either the old store or the new one.
func (s *Store) save(c *contents) error {
	plain, err := json.Marshal(c)
	if err != nil {
		return err
	}
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return err
	}
	gcm, err := s.cipher(salt, s.iterations)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	env := envelope{
		Format:     formatName,
		Version:    formatVersion,
		KDF:        kdfName,
		Iterations: s.iterations,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
	}
	env.Data = base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, plain, env.aad()))
	out, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(out, '\n'))
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func validKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("secret key is empty")
	}
	if strings.ContainsAny(key, " \t\r\n}") {
		return fmt.Errorf("secret key %q may not contain whitespace or '}'", key)
	}
	return nil
}

// Get returns a secret as seen from a workspace: the workspace's own value if
// it has one, otherwise the project-wide value, otherwise the
// GECKO_SECRET_<KEY> environment variable.
func (s *Store) Get(workspace, key string) (string, error) {
	c, err := s.load()
	if err != nil {
		return "", err
	}
	if workspace != "" {
		if v, ok := c.Workspaces[workspace][key]; ok {
			return v, nil
		}
	}
	if v, ok := c.Project[key]; ok {
		return v, nil
	}
	if v := os.Getenv(envKey(key)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%w: %q", ErrNotFound, key)
}

// Set stores a secret. An empty workspace makes it project-wide.
func (s *Store) Set(workspace, key, value string) error {
	if err := validKey(key); err != nil {
		return err
	}
	c, err := s.load()
	if err != nil {
		return err
	}
	if workspace == "" {
		c.Project[key] = value
	} else {
		if c.Workspaces[workspace] == nil {
			c.Workspaces[workspace] = map[string]string{}
		}
		c.Workspaces[workspace][key] = value
	}
	return s.save(c)
}

// Delete removes a secret from exactly one scope and reports whether it
// existed there.
func (s *Store) Delete(workspace, key string) (bool, error) {
	c, err := s.load()
	if err != nil {
		return false, err
	}
	var existed bool
	if workspace == "" {
		_, existed = c.Project[key]
		delete(c.Project, key)
	} else {
		_, existed = c.Workspaces[workspace][key]
		delete(c.Workspaces[workspace], key)
		if len(c.Workspaces[workspace]) == 0 {
			delete(c.Workspaces, workspace)
		}
	}
	if !existed {
		return false, nil
	}
	return true, s.save(c)
}

// Entry names one stored secret. Values are never listed.
type Entry struct {
	Key       string
	Workspace string // empty for project-wide
}

// List returns every stored key with its scope, project-wide first.
func (s *Store) List() ([]Entry, error) {
	c, err := s.load()
	if err != nil {
		return nil, err
	}
	var out []Entry
	for k := range c.Project {
		out = append(out, Entry{Key: k})
	}
	for ws, m := range c.Workspaces {
		for k := range m {
			out = append(out, Entry{Key: k, Workspace: ws})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Workspace != out[j].Workspace {
			return out[i].Workspace < out[j].Workspace
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// Rekey re-encrypts the store under a new passphrase.
func (s *Store) Rekey(newPassphrase string) error {
	if newPassphrase == "" {
		return errors.New("new passphrase is empty")
	}
	c, err := s.load()
	if err != nil {
		return err
	}
	s.passphrase = newPassphrase
	return s.save(c)
}

// Scope returns a flat view of the store as seen from one workspace. Writes
// through the view go to that workspace (or project-wide when it is empty).
func (s *Store) Scope(workspace string) SecretBackend { return &scoped{s, workspace} }

type scoped struct {
	store     *Store
	workspace string
}

func (v *scoped) Get(key string) (string, error) { return v.store.Get(v.workspace, key) }
func (v *scoped) Set(key, value string) error    { return v.store.Set(v.workspace, key, value) }
func (v *scoped) Delete(key string) error {
	_, err := v.store.Delete(v.workspace, key)
	return err
}
func (v *scoped) List() ([]string, error) {
	entries, err := v.store.List()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var keys []string
	for _, e := range entries {
		if (e.Workspace == "" || e.Workspace == v.workspace) && !seen[e.Key] {
			seen[e.Key] = true
			keys = append(keys, e.Key)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func envKey(key string) string {
	r := strings.NewReplacer(".", "_", "-", "_")
	return "GECKO_SECRET_" + strings.ToUpper(r.Replace(key))
}

// EnvBackend reads secrets from GECKO_SECRET_<KEY> environment variables. It
// needs no store file and no passphrase, which suits CI.
type EnvBackend struct{}

func (e *EnvBackend) Get(key string) (string, error) {
	val := os.Getenv(envKey(key))
	if val == "" {
		return "", fmt.Errorf("%w: %q (environment variable %s is not set)", ErrNotFound, key, envKey(key))
	}
	return val, nil
}

func (e *EnvBackend) Set(_, _ string) error { return errors.New("env backend is read-only") }
func (e *EnvBackend) Delete(_ string) error { return errors.New("env backend is read-only") }
func (e *EnvBackend) List() ([]string, error) {
	var keys []string
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "GECKO_SECRET_") {
			parts := strings.SplitN(env, "=", 2)
			keys = append(keys, strings.ToLower(strings.TrimPrefix(parts[0], "GECKO_SECRET_")))
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// PassphraseFromEnv returns the passphrase from the environment, if one is
// configured there.
func PassphraseFromEnv() (string, bool, error) {
	if p := os.Getenv(EnvPassphrase); p != "" {
		return p, true, nil
	}
	if f := strings.TrimSpace(os.Getenv(EnvPassphraseFile)); f != "" {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", false, fmt.Errorf("cannot read %s: %w", EnvPassphraseFile, err)
		}
		line := strings.SplitN(string(data), "\n", 2)[0]
		line = strings.TrimRight(line, "\r")
		if line == "" {
			return "", false, fmt.Errorf("%s points at a file with an empty first line", EnvPassphraseFile)
		}
		return line, true, nil
	}
	return "", false, nil
}
