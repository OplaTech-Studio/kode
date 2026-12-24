package config

import "errors"

// TeamConfig limits what a team of agents (/swarm, /teamwork) may use. 0 is no
// limit, but for the number of members. It comes only from the global config: a
// project .kode.yaml cannot set it.
type TeamConfig struct {
	MaxMembers int `yaml:"max_members"`
	// MaxMessages caps what the members may write to each other and the lead.
	MaxMessages    int     `yaml:"max_messages"`
	MaxInputTokens int     `yaml:"max_input_tokens"`
	MaxCostUSD     float64 `yaml:"max_cost_usd"`
	// MaxMinutes counts while a kode process has the team at work.
	MaxMinutes int `yaml:"max_minutes"`
}

func defaultTeamConfig() TeamConfig {
	return TeamConfig{MaxMembers: 5, MaxMessages: 200, MaxInputTokens: 10_000_000, MaxMinutes: 240}
}

func (t TeamConfig) validate() error {
	if t.MaxMembers < 1 || t.MaxMembers > 20 {
		return errors.New("team.max_members must be between 1 and 20")
	}
	if t.MaxMessages < 0 || t.MaxInputTokens < 0 || !(t.MaxCostUSD >= 0) || t.MaxMinutes < 0 {
		return errors.New("the limits of team must be 0 (none) or more")
	}
	return nil
}
