package slash

import (
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// toggleBackup makes m the last of the models that take over when the provider of
// the main one cannot answer, or no longer one of them.
func (r *Router) toggleBackup(snap config.ModelsConfig, m config.ModelSpec) (string, error) {
	safe, names := ui.TermSafe(m.Model), slices.Clone(snap.Main.Fallbacks)
	at := backupIndex(snap, m)
	switch {
	case at >= 0:
		names = slices.Delete(names, at, at+1)
	case llm.SameModel(m, snap.Main):
		return safe + " is the model in use; its backup is another one", nil
	default:
		names = append(names, m.Model)
	}
	_, note, err := r.saveConfig(func(path string) (bool, error) { return config.SaveFallbacks(path, names, m) })
	if err != nil {
		return "", err
	}
	if _, listed := snap.FindChoice(m.Model); !listed {
		r.setChoices(append(slices.Clone(snap.Choices), m))
	}
	r.opts.Models.SetFallbacks(names)
	if at >= 0 {
		return safe + " is no backup any more" + note, nil
	}
	said := "backup model set to " + safe + note + "\nit takes over by itself while the provider of the main model cannot answer"
	provider := ui.TermSafe(defaultProviderName(m.Provider))
	if defaultProviderName(snap.Main.Provider) == defaultProviderName(m.Provider) {
		return said + "; both come from " + provider + ", so it is no help when all of that is down", nil
	}
	return said + ", and your conversation goes to " + provider + " then", nil
}

// chosenModels are the models as the user has set them, also while a backup does the
// work of the main one.
func (r *Router) chosenModels() config.ModelsConfig {
	snap := r.opts.Models.ModelsSnapshot()
	snap.Main = r.opts.Models.Chosen()
	return snap
}

// backupIndex is the place of m among the backups of the main model, or -1.
func backupIndex(snap config.ModelsConfig, m config.ModelSpec) int {
	return slices.IndexFunc(snap.Main.Fallbacks, func(name string) bool { return strings.EqualFold(strings.TrimSpace(name), m.Model) })
}

// backupDoctorLines says what goes on when the provider of the main model cannot answer.
func (r *Router) backupDoctorLines() []string {
	if r.opts.Models == nil {
		return nil
	}
	main := r.opts.Models.Chosen()
	if len(main.Fallbacks) == 0 {
		return []string{"  [info] backup model: none, so work waits while the provider of " + ui.TermSafe(main.Model) + " is overloaded · b in /model sets one"}
	}
	return []string{"  [ok] backup model: " + ui.TermSafe(strings.Join(main.Fallbacks, ", then ")) + " takes over while the provider of " + ui.TermSafe(main.Model) + " cannot answer"}
}
