package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// kode's exec-time environment (the block the kernel copied in at execve) is
// readable by other processes of the same user: kern.procargs2 on macOS, which
// a Seatbelt profile cannot hide on a Mac with SIP disabled, and
// /proc/<pid>/environ on Linux. API keys exported in the user's shell would
// sit there for every command kode runs to read back. So at startup kode
// re-executes itself (same PID and argv) with those variables removed and
// hands them over through an inherited descriptor; the new process puts them
// back into its live environment, which lives on its heap and is not what
// those interfaces show. Everything inside kode (Load, ChildEnv, UserShellEnv,
// the HTTP proxy settings) then sees exactly the environment it saw before.

// SecretsFDEnv names the descriptor carrying the secret variables across the
// re-exec. Its presence also marks the re-executed process, so kode never
// re-executes twice.
const SecretsFDEnv = "KODE_SECRETS_FD"

// MaxSecretPayload bounds the secrets moved across the re-exec. Above it kode
// keeps its environment as it is and /doctor warns.
const MaxSecretPayload = 64 << 10

// SecretEnvStatus is what happened to the secret variables in kode's
// environment at startup, for /doctor.
type SecretEnvStatus struct {
	// Removed counts the variables taken out of kode's exec-time environment.
	Removed int
	// Exposed counts the secret variables still in it because moving them
	// failed (Err says why).
	Exposed int
	Err     error
}

// SecretEnvPlan is the environment kode re-executes with, minus the secret
// variables, and those variables NUL-separated (an environment value cannot
// contain NUL) for the descriptor.
type SecretEnvPlan struct {
	Keep    []string
	Payload []byte
	Count   int
}

// PlanSecretEnv splits kode's environment for the startup re-exec. A variable
// is secret when ChildEnv would hide it from a child (FilterChildEnv's rule):
// KODE_API_KEY, KODE_REMOTE_API_KEY, every api_key_env named in
// ~/.kode/config.yaml (read leniently: config is not loaded yet, and a broken
// file only loses its names), and every name or value looksLikeSecretEnv
// matches, which includes every KODE_* name ending in _API_KEY, _KEY, _TOKEN
// or _SECRET. Count is 0 when there is nothing to move, or when
// SecretsFDEnv is set (this already is the re-executed process).
func PlanSecretEnv() (SecretEnvPlan, error) {
	if _, ok := os.LookupEnv(SecretsFDEnv); ok {
		return SecretEnvPlan{}, nil
	}
	return PlanSessionEnv()
}

// PlanSessionEnv splits kode's environment in the same way for a kode process
// that this one starts, which finds the secrets as after a re-exec. Without
// secrets there is only Keep.
func PlanSessionEnv() (SecretEnvPlan, error) {
	keep, removed := splitSecretEnv(os.Environ(), configuredKeyEnvs())
	if len(removed) == 0 {
		return SecretEnvPlan{Keep: keep}, nil
	}
	payload := []byte(strings.Join(removed, "\x00"))
	plan := SecretEnvPlan{Keep: keep, Payload: payload, Count: len(removed)}
	if len(payload) > MaxSecretPayload {
		return plan, fmt.Errorf("secret variables take %d bytes, more than %d", len(payload), MaxSecretPayload)
	}
	return plan, nil
}

func splitSecretEnv(env []string, keyEnvs []string) (keep, removed []string) {
	cfg := Config{Providers: map[string]ProviderConfig{}}
	for i, name := range keyEnvs {
		cfg.Providers[strconv.Itoa(i)] = ProviderConfig{APIKeyEnv: name}
	}
	return partitionChildEnv(cfg, env)
}

// configuredKeyEnvs returns the api_key_env names in ~/.kode/config.yaml,
// ignoring every error: an unreadable file names nothing.
func configuredKeyEnvs() []string {
	home, err := DefaultHomeDir()
	if err != nil {
		return nil
	}
	raw, err := readConfigFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		return nil
	}
	var cfg Config
	// Not strict and errors ignored: yaml.v3 keeps what it decoded before a
	// type error, and Load reports the problem properly later.
	_ = yaml.Unmarshal(raw, &cfg)
	names := []string{cfg.Remote.APIKeyEnv, cfg.Web.Search.APIKeyEnv, DefaultWebSearchKeyEnv(cfg.Web.Search.Provider)}
	for _, p := range cfg.Providers {
		names = append(names, p.APIKeyEnv)
	}
	for _, srv := range cfg.MCP.Servers {
		names = append(names, srv.APIKeyEnv)
		names = append(names, srv.EnvKeys...)
	}
	return names
}

// TakeSecretsFD reports whether this is the re-executed process and, if so,
// the descriptor SecretsFDEnv names (-1 when the value is not a descriptor
// number above stderr). It removes SecretsFDEnv from the environment so no
// child inherits it.
func TakeSecretsFD() (fd int, ok bool) {
	v, ok := os.LookupEnv(SecretsFDEnv)
	if !ok {
		return 0, false
	}
	_ = os.Unsetenv(SecretsFDEnv)
	n, err := strconv.Atoi(v)
	if err != nil || n <= 2 {
		return -1, true
	}
	return n, true
}

// RestoreSecretEnv puts the variables PlanSecretEnv removed back into kode's
// live environment. That copy is not visible to other processes, unlike the
// exec-time block kern.procargs2 and /proc/<pid>/environ read.
func RestoreSecretEnv(payload []byte) SecretEnvStatus {
	if len(payload) == 0 {
		return SecretEnvStatus{Err: errors.New("secret descriptor was empty")}
	}
	n := 0
	for kv := range bytes.SplitSeq(payload, []byte{0}) {
		name, value, found := strings.Cut(string(kv), "=")
		if !found || name == "" {
			return SecretEnvStatus{Removed: n, Err: fmt.Errorf("secret descriptor entry %d is not NAME=VALUE", n+1)}
		}
		if err := os.Setenv(name, value); err != nil {
			return SecretEnvStatus{Removed: n, Err: fmt.Errorf("restore secret variable %d: %w", n+1, err)}
		}
		n++
	}
	return SecretEnvStatus{Removed: n}
}
