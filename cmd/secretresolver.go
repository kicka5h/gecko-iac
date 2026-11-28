package cmd

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/gecko-iac/gecko/internal/core"
	"github.com/gecko-iac/gecko/internal/lang"
	"github.com/gecko-iac/gecko/internal/secrets"
	"github.com/gecko-iac/gecko/internal/ui"
)

// secretResolverFor returns the function that turns secret("key") into a
// value for this project and workspace.
//
// The project's store is opened on first use, so a project that references
// no secrets never asks for a passphrase. A project without a store file
// resolves secrets from GECKO_SECRET_<KEY> environment variables only.
func secretResolverFor(loaded *lang.LoadedStack) core.SecretResolver {
	var (
		once    sync.Once
		backend secrets.SecretBackend
		openErr error
	)
	env := &secrets.EnvBackend{}
	workspace := loaded.Stack.Workspace

	return func(key string) (string, error) {
		once.Do(func() {
			path, err := secrets.DefaultPath(loaded.ProjectDir)
			if err != nil {
				openErr = err
				return
			}
			if _, err := os.Stat(path); os.IsNotExist(err) {
				backend = env
				return
			}
			pass, ok, err := secrets.PassphraseFromEnv()
			if err != nil {
				openErr = err
				return
			}
			if !ok {
				if pass, err = promptHidden("Secrets passphrase: "); err != nil {
					openErr = err
					return
				}
			}
			store, err := secrets.Open(path, pass)
			if err != nil {
				openErr = err
				return
			}
			backend = store.Scope(workspace)
		})
		if openErr != nil {
			// The store is unavailable; the environment may still have it.
			if v, err := env.Get(key); err == nil {
				return v, nil
			}
			return "", openErr
		}
		v, err := backend.Get(key)
		if errors.Is(err, secrets.ErrNotFound) {
			return "", fmt.Errorf("%w. Store it with: gecko hide set %s", err, key)
		}
		return v, err
	}
}

// resolveHabitatSecrets replaces secret placeholders in every habitat's
// configuration so providers receive real credentials. It runs before any
// spinner starts because it may need to prompt for the passphrase.
func resolveHabitatSecrets(loaded *lang.LoadedStack, resolve core.SecretResolver) error {
	for i, hint := range loaded.ProviderHints {
		if !core.ContainsSecret(hint.Config) {
			continue
		}
		resolved, err := core.ResolveSecrets(hint.Config, resolve)
		if err != nil {
			msg := fmt.Sprintf("habitat %q: %s", hint.Name, err)
			ui.Error(msg)
			return errors.New(msg)
		}
		loaded.ProviderHints[i].Config = resolved.(map[string]interface{})
	}
	return nil
}
