// Package secret resolves credentials by reference: environment variables
// or files, never inline values (FR-44).
package secret

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Ref points at a secret value.
type Ref struct {
	Env  string `yaml:"env"`
	File string `yaml:"file"`
}

// Empty reports whether the reference is unset.
func (r Ref) Empty() bool { return r.Env == "" && r.File == "" }

// Resolve reads the value. Files are read on every call so rotated
// secrets (projected service-account tokens) are picked up.
func Resolve(env, file string) (string, error) {
	switch {
	case env != "" && file != "":
		return "", errors.New("set either the Env or the File reference, not both")
	case env != "":
		v, ok := os.LookupEnv(env)
		if !ok || v == "" {
			return "", fmt.Errorf("environment variable %s is not set", env)
		}
		return v, nil
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("reading secret file: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

// HTTPAuth is the auth block of HTTP sources.
type HTTPAuth struct {
	TokenEnv        string `yaml:"tokenEnv"`
	TokenFile       string `yaml:"tokenFile"`
	BearerTokenEnv  string `yaml:"bearerTokenEnv"`
	BearerTokenFile string `yaml:"bearerTokenFile"`
	Username        string `yaml:"username"`
	PasswordEnv     string `yaml:"passwordEnv"`
	PasswordFile    string `yaml:"passwordFile"`
	// Headers are plain, non-secret headers such as X-Scope-OrgID.
	Headers map[string]string `yaml:"headers"`
	// SecretHeaders maps a header name to an env/file reference.
	SecretHeaders map[string]Ref `yaml:"secretHeaders"`
}

// Token returns the bearer token, if configured.
func (a HTTPAuth) Token() (string, error) {
	if a.TokenEnv != "" || a.TokenFile != "" {
		return Resolve(a.TokenEnv, a.TokenFile)
	}
	return Resolve(a.BearerTokenEnv, a.BearerTokenFile)
}

// Password returns the basic-auth password, if configured.
func (a HTTPAuth) Password() (string, error) { return Resolve(a.PasswordEnv, a.PasswordFile) }

// GitAuth is the auth block of output.repo.
type GitAuth struct {
	TokenEnv  string `yaml:"tokenEnv"`
	TokenFile string `yaml:"tokenFile"`
	// GitHub App credentials (recommended for GitHub).
	AppIDEnv          string `yaml:"appIDEnv"`
	AppID             string `yaml:"appID"` // not secret
	InstallationID    string `yaml:"installationID"`
	InstallationIDEnv string `yaml:"installationIDEnv"`
	PrivateKeyFile    string `yaml:"privateKeyFile"`
	PrivateKeyEnv     string `yaml:"privateKeyEnv"`
}

// Token returns a static token, if configured.
func (g GitAuth) Token() (string, error) { return Resolve(g.TokenEnv, g.TokenFile) }

// UsesApp reports whether GitHub App auth is configured.
func (g GitAuth) UsesApp() bool {
	return (g.AppID != "" || g.AppIDEnv != "") && (g.PrivateKeyFile != "" || g.PrivateKeyEnv != "")
}

// AppCredentials resolves the GitHub App id, installation id and key.
func (g GitAuth) AppCredentials() (appID, installationID string, key []byte, err error) {
	appID = g.AppID
	if appID == "" {
		if appID, err = Resolve(g.AppIDEnv, ""); err != nil {
			return
		}
	}
	installationID = g.InstallationID
	if installationID == "" && g.InstallationIDEnv != "" {
		if installationID, err = Resolve(g.InstallationIDEnv, ""); err != nil {
			return
		}
	}
	k, err := Resolve(g.PrivateKeyEnv, g.PrivateKeyFile)
	if err != nil {
		return
	}
	return appID, installationID, []byte(k), nil
}
