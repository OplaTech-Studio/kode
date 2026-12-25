package ui

import (
	"fmt"
	"maps"
	"sync"
	"time"
)

// look is how one agent is drawn on the board of a team: the small axolotl in
// colors of its own, and its name in one that reads on a dark and on a light
// terminal. All but the last are colors that axolotls really have.
type look struct {
	body, gills, cap rgb
	eyes             rgb
	name             rgb
}

var looks = []look{
	{body: rgb{0xF7, 0xD7, 0x74}, gills: rgb{0xF2, 0x8C, 0x5A}, cap: rgb{0xD9, 0x8A, 0x2B}, eyes: rgb{0x2D, 0x31, 0x42}, name: rgb{0xD9, 0xA4, 0x2B}}, // golden
	{body: rgb{0x9D, 0xAF, 0x6B}, gills: rgb{0xC9, 0x5F, 0x6B}, cap: rgb{0x5F, 0x74, 0x3C}, eyes: rgb{0x2D, 0x31, 0x42}, name: rgb{0x8B, 0xA0, 0x50}}, // wild
	{body: rgb{0x6C, 0x75, 0x96}, gills: rgb{0xA9, 0xB2, 0xD0}, cap: rgb{0x43, 0x4A, 0x66}, eyes: rgb{0xFF, 0xFF, 0xFF}, name: rgb{0x8A, 0x94, 0xB8}}, // melanoid
	{body: rgb{0xDD, 0x9F, 0x74}, gills: rgb{0xB8, 0x4F, 0x5E}, cap: rgb{0x96, 0x5C, 0x3C}, eyes: rgb{0x2D, 0x31, 0x42}, name: rgb{0xCC, 0x84, 0x55}}, // copper
	{body: rgb{0xA9, 0xEC, 0x6E}, gills: rgb{0x3E, 0xB2, 0x91}, cap: rgb{0x2F, 0x9E, 0x44}, eyes: rgb{0x2D, 0x31, 0x42}, name: rgb{0x5C, 0xB8, 0x4A}}, // glowing
	{body: rgb{0xC3, 0xB1, 0xE1}, gills: rgb{0x7F, 0xB7, 0xE8}, cap: rgb{0x7A, 0x5F, 0xC0}, eyes: rgb{0x2D, 0x31, 0x42}, name: rgb{0x9F, 0x86, 0xD6}}, // lavender
	{body: rgb{0xFF, 0xF1, 0xF2}, gills: rgb{0xFF, 0x5C, 0x6C}, cap: rgb{0xFF, 0xB3, 0xC1}, eyes: rgb{0xE0, 0x4F, 0x5F}, name: rgb{0xE8, 0x6A, 0x78}}, // albino
	{body: rgb{0x8E, 0xC9, 0xF0}, gills: rgb{0xF7, 0x8F, 0xB3}, cap: rgb{0x3F, 0x7F, 0xC4}, eyes: rgb{0x2D, 0x31, 0x42}, name: rgb{0x4B, 0x9A, 0xDB}}, // blue
}

// kodeLook is kode itself: the pink axolotl of the banner.
const kodeLook = -1

// mood is what an agent is doing, as its axolotl shows it.
type mood string

const (
	moodThinks mood = "thinking"
	moodTypes  mood = "typing"
	moodSleeps mood = "sleeping"
	moodStuck  mood = "stuck"
	moodFailed mood = "error"
	moodIdle   mood = "idle"
)

type drawnLook struct {
	look  int
	frame string
}

var drawnLooks sync.Map // drawnLook to []string

// avatar draws the axolotl of look in m, or nil when the terminal has no colors.
func avatar(st Styles, l int, m mood, now time.Time) []string {
	pack, err := axolotlPack()
	if st.noColor || err != nil || len(pack.mini) == 0 {
		return nil
	}
	frame := string(m)
	if pack.mini[frame+"_a"] != nil {
		frame += []string{"_a", "_b"}[now.UnixMilli()/petTypingStep.Milliseconds()%2]
	}
	if pack.mini[frame] == nil {
		frame = "idle"
	}
	key := drawnLook{l, frame}
	if rows, ok := drawnLooks.Load(key); ok {
		return rows.([]string)
	}
	palette := pack.palette
	if l != kodeLook {
		is := looks[l%len(looks)]
		palette = maps.Clone(palette)
		palette['P'], palette['G'], palette['D'], palette['E'] = is.body, is.gills, is.cap, is.eyes
	}
	rows := renderHalfBlocks(trimBlankRows(pack.mini[frame]), palette)
	drawnLooks.Store(key, rows)
	return rows
}

// agentName writes the name of an agent in its color.
func agentName(st Styles, l int, name string) string {
	safe := TermSafe(name)
	if st.noColor || safe == "" {
		return safe
	}
	if l == kodeLook {
		return st.Bold(name)
	}
	c := looks[l%len(looks)].name
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm%s%s", c.r, c.g, c.b, safe, sgrReset)
}
