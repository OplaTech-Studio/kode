package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/SangTran-127/kode/internal/config"
)

type savedPermissionsFile struct {
	AllowCommands []string `yaml:"allow_commands"`
}

func loadSavedPermissions(path string) ([]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := config.ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read permissions file %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var parsed savedPermissionsFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode permissions file %s: %w", path, err)
	}
	return parsed.AllowCommands, nil
}

func savePermissionsFile(path string, allowCommands []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create permissions dir: %w", err)
	}
	encoded, err := yaml.Marshal(savedPermissionsFile{AllowCommands: allowCommands})
	if err != nil {
		return fmt.Errorf("marshal permissions file: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return fmt.Errorf("write temp permissions file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename permissions file: %w", err)
	}
	return nil
}
