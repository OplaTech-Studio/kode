package ui

import (
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// minTalkRows is the height of the page from which it has room for what is said.
const minTalkRows = 16

// askLocked keeps the message in the box, which goes to kode, for the rows over the box.
func (b *teamBoard) askLocked(s *editSession) {
	if text := strings.TrimSpace(strings.Join(s.clusters, "")); text != "" && !s.bash && !textutil.IsCommand(text) && !s.continuesLocked() {
		b.asked = oneLine(text)
		_, b.answers = s.editor.activity.lastAnswer()
	}
}

// talk is what the user said to kode from the board and what came of it: both are in the
// conversation, which the board hides. Unasked, the last answer has one row.
func (f boardFrame) talk(act *Activity) []string {
	said, answers := act.lastAnswer()
	name := f.data.Lead
	if name == "" {
		name = "kode"
	}
	switch {
	case f.height < minTalkRows, f.asked == "" && (said == "" || f.turn != ""):
		return nil
	case f.asked == "":
		const more = " · esc shows all of it"
		return []string{"", "  " + f.st.Dim(name+": "+ellipsize(gist(said), max(10, f.width-len(name)-len(more)-4))+more)}
	}
	rows := []string{"", "  " + f.st.Dim("> ") + ellipsize(f.asked, f.width-4)}
	if answers == f.answers {
		return append(rows, "  "+f.st.Dim(name+" has it, and the answer comes here"))
	}
	noImages := 0
	body := markdownRows(f.st, said, f.width-4, &noImages)
	if most := max(3, f.height/3); len(body) > most {
		body = append(body[:most-1:most-1], f.st.Dim(fmt.Sprintf("… %d more lines · esc shows all of it", len(body)-most+1)))
	}
	for i, row := range body {
		lead := "    "
		if i == 0 {
			lead = "  " + f.st.Accent("⏺") + " "
		}
		rows = append(rows, clipStyled(lead+row, f.width))
	}
	return rows
}
