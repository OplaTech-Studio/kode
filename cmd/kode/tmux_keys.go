package main

import (
	"context"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// tmuxGap says when the tmux that kode runs in gives it Shift+Enter as Enter, as tmux
// does unless it is told otherwise.
func tmuxGap(ctx context.Context) string {
	socket := config.TmuxSocket()
	if socket == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	res, err := procgroup.Run(ctx, procgroup.Spec{Path: "tmux", Args: []string{"-S", socket, "show-options", "-sv", "extended-keys"}, Env: config.MinimalChildEnv()})
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "off" {
		return ""
	}
	return "tmux sends shift+enter as enter, which sends the message; ctrl+j makes a new line, or add \"set -s extended-keys on\" to ~/.tmux.conf"
}
