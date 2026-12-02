package util

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/getsops/sops/v3/decrypt"
	"gopkg.in/yaml.v3"
)

const defaultSecretsFile = "secrets.sops.yaml"

var (
	secretsOnce sync.Once
	secrets     map[string]string
	secretsErr  error
)

// InitializeSecrets decrypts the repository's SOPS document once. The
// encrypted file is present in the repository for local runs and in the
// container image for Kubernetes workloads.
func InitializeSecrets() error {
	secretsOnce.Do(func() {
		path, err := findSecretsFile()
		if err != nil {
			secretsErr = err
			return
		}
		if err := configureAgeIdentity(); err != nil {
			secretsErr = err
			return
		}

		cleartext, err := decrypt.File(path, "yaml")
		if err != nil {
			secretsErr = fmt.Errorf("decrypt SOPS secrets file %q: %w", path, err)
			return
		}
		var document map[string]any
		if err := yaml.Unmarshal(cleartext, &document); err != nil {
			secretsErr = fmt.Errorf("parse SOPS secrets file %q: %w", path, err)
			return
		}

		secrets = make(map[string]string)
		if err := flattenSecrets("", document, secrets); err != nil {
			secretsErr = fmt.Errorf("validate SOPS secrets file %q: %w", path, err)
			return
		}
	})

	return secretsErr
}

// GetSecret resolves a required dot-separated path in the nested SOPS
// document, such as "rail.nationalRail.darwin.stomp.username".
func GetSecret(path string) (string, error) {
	value, err := GetOptionalSecret(path)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", fmt.Errorf("secret %q is missing or empty in %s", path, defaultSecretsFile)
	}
	return value, nil
}

// GetOptionalSecret resolves an optional value while still returning SOPS
// file, identity, and decryption errors to the caller.
func GetOptionalSecret(path string) (string, error) {
	if err := InitializeSecrets(); err != nil {
		return "", err
	}
	return secrets[path], nil
}

func configureAgeIdentity() error {
	if os.Getenv("SOPS_AGE_KEY_FILE") != "" {
		return nil
	}

	candidates := []string{filepath.Join(string(filepath.Separator), "var", "run", "secrets", "sops", "keys.txt")}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".config", "sops", "age", "keys.txt"))
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			if err := os.Setenv("SOPS_AGE_KEY_FILE", candidate); err != nil {
				return fmt.Errorf("set SOPS age identity file path: %w", err)
			}
			return nil
		}
	}
	return errors.New("SOPS age identity not found; set SOPS_AGE_KEY_FILE or install the identity at ~/.config/sops/age/keys.txt")
}

func findSecretsFile() (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("find SOPS secrets file: get working directory: %w", err)
	}
	for {
		path := filepath.Join(directory, defaultSecretsFile)
		if _, err := os.Stat(path); err == nil {
			return path, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("stat SOPS secrets file %q: %w", path, err)
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			break
		}
		directory = parent
	}
	return "", fmt.Errorf("SOPS secrets file %q was not found in the current directory or its parents", defaultSecretsFile)
}

func flattenSecrets(prefix string, value any, output map[string]string) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			path := key
			if prefix != "" {
				path = prefix + "." + key
			}
			if err := flattenSecrets(path, child, output); err != nil {
				return err
			}
		}
	case string:
		if prefix == "" {
			return errors.New("secret values must be nested beneath a name")
		}
		output[prefix] = typed
	default:
		return fmt.Errorf("secret %q must be a string", prefix)
	}
	return nil
}
