package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// fileMascot keeps the banner mascot in ~/.kode/mascot.txt. Loading reads it
// like a config file (regular, at most 1 MiB) and validates it again, so a
// hand-edited or tampered file falls back to the default instead of reaching
// the terminal raw.
type fileMascot struct {
	path string
}

func (m fileMascot) Load() string {
	if art, ok := m.custom(); ok {
		return art
	}
	return ui.DefaultMascot
}

// custom returns the user's own mascot when one is saved and still valid.
func (m fileMascot) custom() (string, bool) {
	raw, err := config.ReadRegularFile(m.path)
	if err != nil {
		return "", false
	}
	art, err := ui.ValidateMascot(string(raw))
	return art, err == nil
}

// pickStartupMascot chooses the banner mascot: the user's own (set with
// /mascot) first, then the color axolotl when colors are on, else the ASCII
// default.
func pickStartupMascot(m fileMascot, styles ui.Styles) ui.BannerInfo {
	if art, ok := m.custom(); ok {
		return ui.BannerInfo{Mascot: art}
	}
	if sprite := ui.AxolotlWelcome(styles); sprite != nil {
		return ui.BannerInfo{Art: sprite, ArtWidth: ui.AxolotlWidth()}
	}
	return ui.BannerInfo{Mascot: ui.DefaultMascot}
}

// Save writes art atomically with mode 0600 (os.CreateTemp's default).
func (m fileMascot) Save(art string) error {
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".mascot-*")
	if err != nil {
		return fmt.Errorf("save mascot: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(art + "\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("save mascot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("save mascot: %w", err)
	}
	if err := os.Rename(tmp.Name(), m.path); err != nil {
		return fmt.Errorf("save mascot: %w", err)
	}
	return nil
}

func (m fileMascot) Reset() error {
	if err := os.Remove(m.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reset mascot: %w", err)
	}
	return nil
}
