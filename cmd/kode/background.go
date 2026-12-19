package main

import (
	"errors"

	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

type appBackgroundAdapter struct {
	app *app
}

func toSlashBackgroundInfo(s tools.BackgroundSnapshot) slash.BackgroundProcessInfo {
	return slash.BackgroundProcessInfo{
		ID:        s.ID,
		Command:   s.Command,
		Running:   s.Running,
		ExitCode:  s.ExitCode,
		Killed:    s.Killed,
		TimedOut:  s.TimedOut,
		StartedAt: s.StartedAt,
		EndedAt:   s.EndedAt,
		Tail:      s.Tail,
		Dropped:   s.Dropped,
	}
}

func (b appBackgroundAdapter) ListBackground() []slash.BackgroundProcessInfo {
	if b.app == nil || b.app.Tools == nil {
		return nil
	}
	snaps := b.app.Tools.ListBackground()
	out := make([]slash.BackgroundProcessInfo, len(snaps))
	for i, s := range snaps {
		out[i] = toSlashBackgroundInfo(s)
	}
	return out
}

func (b appBackgroundAdapter) GetBackground(id string) (slash.BackgroundProcessInfo, bool) {
	if b.app == nil || b.app.Tools == nil {
		return slash.BackgroundProcessInfo{}, false
	}
	s, ok := b.app.Tools.GetBackground(id)
	if !ok {
		return slash.BackgroundProcessInfo{}, false
	}
	return toSlashBackgroundInfo(s), true
}

func (b appBackgroundAdapter) KillBackground(id string) (slash.BackgroundProcessInfo, error) {
	if b.app == nil || b.app.Tools == nil {
		return slash.BackgroundProcessInfo{}, errors.New("background process manager is not initialized")
	}
	s, err := b.app.Tools.KillBackground(id)
	if err != nil {
		return slash.BackgroundProcessInfo{}, err
	}
	return toSlashBackgroundInfo(s), nil
}
