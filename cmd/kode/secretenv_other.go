//go:build !darwin && !linux

package main

import "github.com/OplaTech-Studio/kode/internal/config"

// scrubSecretEnv does nothing where kode has no sandbox to keep secrets from;
// /doctor leaves the secrets line out.
func scrubSecretEnv() *config.SecretEnvStatus { return nil }
