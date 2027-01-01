package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What another screen shows of the agents beside a conversation. Who has the board open gets it
// from the feed. The list of the sessions reads teamFile, which is there while a team is at work,
// and boardFile has the board as it was last, for when the process of the session has ended.

const (
	teamFile  = "team.json"
	boardFile = "board.json"
	// maxTeamFile bounds what is read of either.
	maxTeamFile = 1 << 20
	// teamRarely is how many seconds pass between two looks at a team that nobody watches.
	teamRarely = 3
)

// teamShown is what the other screens have heard of the team and the agents of a session.
type teamShown struct {
	looked int // seconds
	line   string
	agents []ui.PageAgent
	listed []byte // what teamFile holds
	board  []byte // the latest, and whether boardFile has it
	kept   bool
	asked  bool // whether the process before has left one
}

// showTeam tells the other screens how the team of the session and its agents stand. It runs once
// a second.
func (b *bgSession) showTeam(ctx context.Context) {
	if b.host == nil {
		return
	}
	watched := b.host.Watched()
	b.mu.Lock()
	t, now := b.team, b.now
	b.mu.Unlock()
	if t.looked++; !watched && t.looked%teamRarely != 0 {
		b.mu.Lock()
		b.team.looked = t.looked
		b.mu.Unlock()
		return
	}
	a := b.repl.app
	board, live, ok := a.pageBoard(ctx)
	line, agents := t.line, []ui.PageAgent(nil)
	var listed []byte
	if ok {
		line = board.Line()
		t.keepBoard(board)
		b.host.Feed.SetBoard(board)
	} else if line == "" && !t.asked {
		t.asked = true // that of the process before
		if raw, last := boardOf(b.store.Dir(b.id)); raw != nil {
			line = last
			b.host.Feed.SetBoard(raw)
		}
	}
	if live {
		listed, _ = json.Marshal(board.PageTeam) // numbers and words have no error
	} else if all, atWork := a.activity.PageAgents(); atWork > 0 {
		agents = all
	}
	changed := line != t.line || !slices.Equal(agents, t.agents)
	t.line, t.agents = line, agents
	if string(listed) != string(t.listed) {
		b.keepFile(teamFile, listed)
		t.listed = listed
	}
	if !live && !t.kept && t.board != nil {
		t.kept = true
		b.keepFile(boardFile, t.board)
	}
	b.mu.Lock()
	b.team = t
	b.mu.Unlock()
	if changed {
		b.showStatus(now)
	}
}

func (t *teamShown) keepBoard(board ui.PageBoard) {
	if raw, err := json.Marshal(board); err == nil && string(raw) != string(t.board) {
		t.board, t.kept = raw, false
	}
}

// leaveTeam keeps what the board has said last, as the process of the session ends.
func (b *bgSession) leaveTeam() {
	b.mu.Lock()
	t := b.team
	b.mu.Unlock()
	if t.board != nil && !t.kept {
		b.keepFile(boardFile, t.board)
	}
	b.keepFile(teamFile, nil)
}

// keepFile writes a file of the session, or removes it for no content.
func (b *bgSession) keepFile(name string, content []byte) {
	path := filepath.Join(b.store.Dir(b.id), name)
	err := os.Remove(path)
	if content != nil {
		err = config.AtomicWriteFile(path, content, 0o600)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		b.log("keep "+name, err)
	}
}

// boardOf reads how the team of a session stood when its process ended, nil when it had none.
func boardOf(dir string) (raw json.RawMessage, line string) {
	raw, err := config.ReadRegularFileMax(filepath.Join(dir, boardFile), maxTeamFile)
	var board ui.PageBoard
	if err != nil || json.Unmarshal(raw, &board) != nil || board.Kind == "" {
		return nil, ""
	}
	return raw, board.Line()
}

// teamOf reads how the team of a session stands that is at work, nil without one.
func teamOf(dir string) *ui.PageTeam {
	raw, err := config.ReadRegularFileMax(filepath.Join(dir, teamFile), maxTeamFile)
	var team ui.PageTeam
	if err != nil || json.Unmarshal(raw, &team) != nil || team.Kind == "" {
		return nil
	}
	return &team
}
