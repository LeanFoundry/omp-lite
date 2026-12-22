package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	commandKeyTimeout   = 5 * time.Second
	commandKeyMaxOutput = 64 << 10
	commandKeyWaitDelay = time.Second
)

// cappedBuffer keeps the first commandKeyMaxOutput+1 bytes written and drops
// the rest, so a chatty command never blocks on a full pipe.
type cappedBuffer struct{ buf bytes.Buffer }

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := commandKeyMaxOutput + 1 - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// APIKeyFor resolves a provider credential with the documented native
// precedence: models.yml apiKey (a variable name, !command or literal) >
// environment > a stored credential supplied by the caller. As in omp, what
// the user wrote for a provider beats a vendor variable exported for another
// endpoint. Secret values never appear in errors.
func (c *Config) APIKeyFor(ctx context.Context, provider string, env map[string]string, stored CredentialResolver) (string, CredentialStatus, error) {
	status := CredentialStatus{Provider: provider, Source: "missing"}
	p, ok := c.Providers[provider]
	if !ok && len(c.catalog[provider]) == 0 {
		return "", status, fmt.Errorf("config: provider %q is not configured in models.yml", provider)
	}
	if strings.EqualFold(p.Auth, "none") {
		status.Source = "none"
		status.Available = true
		status.Detail = "provider auth: none"
		return "", status, nil
	}

	// 1. models.yml: the variable apiKey names, its !command, or a literal.
	var commandErr error
	switch {
	case p.APIKey == "":
	case isEnvName(p.APIKey) && strings.TrimSpace(env[p.APIKey]) != "":
		status.Source = "env"
		status.Available = true
		status.Detail = "environment variable " + p.APIKey
		return strings.TrimSpace(env[p.APIKey]), status, nil
	case strings.HasPrefix(p.APIKey, "!"):
		value, err := resolveCommandSecret(ctx, strings.TrimSpace(strings.TrimPrefix(p.APIKey, "!")))
		if err == nil && value != "" {
			status.Source = "command"
			status.Available = true
			status.Detail = "apiKey !command"
			return value, status, nil
		}
		// A failing command resolves to no value; the rest of the order
		// applies, and the redacted failure is reported if nothing does.
		commandErr = err
	default:
		// A name such as ACME_PROXY_KEY that reached here is an unset
		// variable: a stored key beats it.
		if envVariableRe.MatchString(p.APIKey) {
			if key, found, err := storedCredential(ctx, provider, stored); err == nil && found && key != "" {
				status.Source = "stored"
				status.Available = true
				status.Detail = "stored credential (" + p.APIKey + " is unset)"
				return key, status, nil
			}
		}
		status.Source = "config"
		status.Available = true
		status.Detail = "models.yml apiKey"
		return p.APIKey, status, nil
	}

	// 2. Environment: omp's names for the provider, then PROVIDER_API_KEY.
	for _, name := range c.providerEnvNames(provider) {
		if v := strings.TrimSpace(env[name]); v != "" {
			status.Source = "env"
			status.Available = true
			status.Detail = "environment variable " + name
			return v, status, nil
		}
	}

	// 3. Stored credential.
	key, found, err := storedCredential(ctx, provider, stored)
	if err == nil && found && key != "" {
		status.Source = "stored"
		status.Available = true
		status.Detail = "stored credential"
		if commandErr != nil {
			status.Detail += " (apiKey command failed)"
		}
		return key, status, nil
	}
	if commandErr != nil {
		return "", status, fmt.Errorf("config: provider %q api key command failed: %w", provider, redactError(commandErr, p.APIKey))
	}
	if err != nil {
		return "", status, fmt.Errorf("config: provider %q stored credential: %w", provider, err)
	}
	return "", status, fmt.Errorf("config: provider %q has no credential (checked models.yml, environment, stored credentials)", provider)
}

// CredentialAvailability classifies a provider's credential source without
// running !commands or exposing secrets, for doctor.
func (c *Config) CredentialAvailability(provider string, env map[string]string) CredentialStatus {
	status := CredentialStatus{Provider: provider, Source: "missing"}
	p, ok := c.Providers[provider]
	if !ok && len(c.catalog[provider]) == 0 {
		return status
	}
	if strings.EqualFold(p.Auth, "none") {
		status.Source = "none"
		status.Available = true
		status.Detail = "auth: none"
		return status
	}
	switch {
	case p.APIKey == "":
	case isEnvName(p.APIKey) && strings.TrimSpace(env[p.APIKey]) != "":
		status.Source = "env"
		status.Available = true
		status.Detail = "env " + p.APIKey
		return status
	case strings.HasPrefix(p.APIKey, "!"):
		status.Source = "command"
		status.Available = true
		status.Detail = "apiKey !command (not executed)"
		return status
	default:
		status.Source = "config"
		status.Available = true
		status.Detail = "models.yml apiKey"
		status.YieldsToStored = envVariableRe.MatchString(p.APIKey)
		return status
	}
	for _, name := range c.providerEnvNames(provider) {
		if strings.TrimSpace(env[name]) != "" {
			status.Source = "env"
			status.Available = true
			status.Detail = "env " + name
			return status
		}
	}
	return status
}

// KeyAvailable reports whether provider has a credential without running a
// command or reading a secret, as omp's model availability does: auth none, an
// environment variable, a models.yml apiKey (a !command counts by its presence
// and is never run), or a stored agent.db credential (stored is the set of
// providers that have one, from store.AvailableProviders). It is false for a
// provider omp serves through its own code (the catalog's customProviders:
// omp-lite's generic transports would send those a key they cannot use) and
// for one turned off in omp's auth rules. `omp-lite models` and the Alt+P
// picker use this rule.
func (c *Config) KeyAvailable(provider string, env map[string]string, stored map[string]bool) bool {
	if c.modelCatalog != nil && containsString(c.modelCatalog.CustomProviders, provider) {
		return false
	}
	now := time.Now()
	for _, login := range c.LoginProviders() {
		if login.ID == provider && login.DisabledAt(now) {
			return false
		}
	}
	return stored[provider] || c.CredentialAvailability(provider, env).Available
}

// SetKeyAvailable sets how an unset role skips catalog providers the user has
// no credential for, as the model pickers do. newAvailable runs once per
// resolution and returns Config.KeyAvailable bound to the current environment
// and stored credentials, which only the caller has. Without it every catalog
// provider counts.
func (c *Config) SetKeyAvailable(newAvailable func() func(provider string) bool) {
	c.keyAvailable = newAvailable
}

func storedCredential(ctx context.Context, provider string, stored CredentialResolver) (string, bool, error) {
	if stored == nil {
		return "", false, nil
	}
	return stored(ctx, provider)
}

// resolveCommandSecret runs `sh -c <script>` with a 5s timeout and a 64 KiB
// stdout cap. Errors never include command output.
func resolveCommandSecret(ctx context.Context, script string) (string, error) {
	if strings.TrimSpace(script) == "" {
		return "", fmt.Errorf("empty api key command")
	}
	ctx, cancel := context.WithTimeout(ctx, commandKeyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Env = os.Environ()
	// A writer, not a pipe: Wait gives up on pipes that a pipeline child still
	// holds once the shell is killed, and the writer drains output past the cap.
	var out cappedBuffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	cmd.WaitDelay = commandKeyWaitDelay
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("api key command: %w", err)
	}
	waitErr := cmd.Wait()
	data := out.buf.Bytes()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("api key command timed out after %s", commandKeyTimeout)
	}
	if waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay) {
		return "", fmt.Errorf("api key command: %w", waitErr)
	}
	if len(data) > commandKeyMaxOutput {
		return "", fmt.Errorf("api key command output exceeds %d bytes", commandKeyMaxOutput)
	}
	return strings.TrimSpace(string(data)), nil
}

// envVariableRe matches the conventional spelling of an environment variable
// name, which a literal key does not have.
var envVariableRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)

func isEnvName(value string) bool {
	if value == "" {
		return false
	}
	for i, r := range value {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// providerEnvNames lists the environment variables a provider's key is read
// from, in order: the names omp reads for it (the catalog's envKeys, in omp's
// order), then the conventional PROVIDER_API_KEY unless omp's list has it.
func (c *Config) providerEnvNames(provider string) []string {
	var names []string
	if c.modelCatalog != nil {
		names = append(names, c.modelCatalog.EnvKeys[provider]...)
	}
	if conventional := providerEnvName(provider); !containsString(names, conventional) {
		names = append(names, conventional)
	}
	return names
}

func providerEnvName(provider string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(provider) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	b.WriteString("_API_KEY")
	return b.String()
}

// redactError strips any configured credential material from an error.
func redactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, secret := range secrets {
		secret = strings.TrimSpace(strings.TrimPrefix(secret, "!"))
		if len(secret) >= 8 {
			msg = strings.ReplaceAll(msg, secret, "********")
		}
	}
	return fmt.Errorf("%s", msg)
}
