package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/rivo/uniseg"
)

// mergeKeys lets a later row for the same keys replace an earlier one in place.
func mergeKeys(keys []HelpKey) []HelpKey {
	out := make([]HelpKey, 0, len(keys))
	for _, k := range keys {
		if i := slices.IndexFunc(out, func(o HelpKey) bool { return o.Keys == k.Keys }); i >= 0 {
			out[i] = k
			continue
		}
		out = append(out, k)
	}
	return out
}

// FormatHelp lays out the /help page: the commands, then a "keys:" list,
// both in one set of columns so the descriptions line up.
func FormatHelp(items []SlashItem, keys []HelpKey, width int) string {
	keys = mergeKeys(keys)
	nameW := slashNameCols(items, SlashItem.label, maxSlashNameCols)
	for _, k := range keys {
		nameW = max(nameW, min(uniseg.StringWidth(k.Keys)+2, maxSlashNameCols))
	}
	var rows []string
	for _, it := range items {
		rows = append(rows, columnRows(it.label(), it.Description, nameW, width)...)
	}
	rows = append(rows, "", "keys:")
	for _, k := range keys {
		rows = append(rows, columnRows(k.Keys, k.Does, nameW, width)...)
	}
	return strings.Join(rows, "\n")
}

// FormatKeyList lays out keys in two columns, each with all that it does. A list
// longer than most rows (0: no limit) ends with how many keys are missing and
// where, which rest says.
func FormatKeyList(keys []HelpKey, width, most int, rest string) string {
	keys = mergeKeys(keys)
	nameW := 0
	for _, k := range keys {
		nameW = max(nameW, uniseg.StringWidth(k.Keys)+2)
	}
	if width > 0 {
		nameW = min(nameW, max(minKeyCols, width/3)) // the few long names have a row of their own
	}
	var rows []string
	ends := make([]int, len(keys)) // the rows down to the end of each key
	for i, k := range keys {
		rows = append(rows, columnRows(k.Keys, k.Does, nameW, width)...)
		ends[i] = len(rows)
	}
	if most <= 0 || len(rows) <= most {
		return strings.Join(rows, "\n")
	}
	shown := 0
	for shown < len(ends) && ends[shown] < most {
		shown++
	}
	kept := 0
	if shown > 0 {
		kept = ends[shown-1]
	}
	more := fitHint(width-2, "", fmt.Sprintf("… %d more", len(keys)-shown), rest)
	return strings.Join(append(rows[:kept:kept], "  "+more), "\n")
}

// columnRows lays out one entry of a two-column list: the label, and beside it what
// it stands for, wrapped in its own column. Under the label it stands when that is
// wider than its column, or in a window too narrow for two. Nothing is cut. A
// width of 0 is unknown, and nothing is wrapped.
func columnRows(label, does string, nameW, width int) []string {
	const indent = "  "
	label, does = TermSafe(label), strings.Join(strings.Fields(TermSafe(does)), " ")
	at := len(indent) + nameW
	pad := max(2, nameW-uniseg.StringWidth(label))
	if width <= 0 {
		return []string{indent + label + strings.Repeat(" ", pad) + does}
	}
	narrow := width-at < minMeaningCols
	if narrow {
		at = 3 * len(indent)
	}
	rows := wrapPlainLine(does, max(1, width-at), 0)
	for i, row := range rows {
		rows[i] = strings.Repeat(" ", at) + row
	}
	if !narrow && uniseg.StringWidth(label)+2 <= nameW {
		rows[0] = indent + label + strings.Repeat(" ", pad) + rows[0][at:]
		return rows
	}
	head := wrapPlainLine(label, max(1, width-len(indent)), len(indent))
	for i, row := range head {
		head[i] = indent + row
	}
	return append(head, rows...)
}

// keyRow styles a row of FormatKeyList: what a key does is dim beside it.
func keyRow(row string, styles Styles) string {
	keys := strings.TrimLeft(row, " ")
	at := strings.Index(keys, "  ")
	if at < 0 || len(row)-len(keys) > 2 {
		return styles.Dim(row)
	}
	at += len(row) - len(keys)
	return row[:at] + styles.Dim(row[at:])
}
