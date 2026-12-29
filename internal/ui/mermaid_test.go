package ui

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func mermaid(t *testing.T, src string, width int) string {
	t.Helper()
	rows, err := drawMermaid(strings.Split(strings.TrimSpace(src), "\n"), NewStyles(true), width)
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	for _, row := range rows {
		if w := uniseg.StringWidth(row); w > width {
			t.Errorf("a row is %d wide, %d are to be had: %q", w, width, row)
		}
	}
	return "\n" + strings.Join(rows, "\n")
}

func TestMermaidDrawings(t *testing.T) {
	for _, tt := range []struct{ name, src, want string }{
		{"flowchart", `
flowchart TD
    A[Start] --> B{Is it ok?}
    B -- Yes --> C[Ship it]
    B -->|No| D[Repair<br/>it]
    C --> E([Done])
    classDef x fill:#fff
    D -.-> E;`, `
        ┌───────┐
        │ Start │
        └───┬───┘
            │
            ▼
      ╔═══════════╗
      ║ Is it ok? ║
      ╚═════╤═════╝
         ╭──┴──╮
         │     │
        Yes    No
         │     │
         ▼     ▼
┌─────────┐   ┌────────┐
│ Ship it │   │ Repair │
└────┬────┘   │   it   │
     │        └───┬────┘
     ╰────╮ ╭┄┄┄┄┄╯
          ▼ ▼
        ╭──────╮
        │ Done │
        ╰──────╯`},
		{"from left to right", `
graph LR
    U[User] <--> G(Gateway)
    G --> A & B["Service (b)"]`, `
                        ┌───┐
                      ╭►│ A │
          ╭─────────╮ │ └───┘
┌──────┐  │ Gateway ├─┤
│ User │◄►│         │ │ ┌─────────────┐
└──────┘  ╰─────────╯ ╰►│ Service (b) │
                        └─────────────┘`},
		{"sequence", `
sequenceDiagram
    participant U as User
    U->>+API: GET /me
    API-->>-U: 200 OK
    API->>API: log it
    Note over U,API: over HTTPS`, `
┌──────┐          ┌─────┐
│ User │          │ API │
└───┬──┘          └──┬──┘
    │                │
    ├─── GET /me ───►│
    │                │
    │◄┄┄ 200 OK ┄┄┄┄┄┤
    │                │
    │                ├──╮ log it
    │                ├◄─╯
    │                │
  ╭──────────────────╮
  │    over HTTPS    │
  ╰──────────────────╯
    │                │`},
		{"messages take the room between the two", `
sequenceDiagram
    A->>B: press "Sign in"
    A->>C: a long request that goes past the one in the middle, with all its values
    C-->>B: this one makes the room between the last two`, `
┌───┐                         ┌───┐                         ┌───┐
│ A │                         │ B │                         │ C │
└─┬─┘                         └─┬─┘                         └─┬─┘
  │                             │                             │
  ├────── press "Sign in" ─────►│                             │
  │                             │                             │
  │           a long request that goes past the one           │
  ├─────────── in the middle, with all its values ───────────►│
  │                             │                             │
  │                             │   this one makes the room   │
  │                             │◄┄┄ between the last two ┄┄┄┄┤
  │                             │                             │`},
		{"pie", `
pie showData title Languages
    "Go" : 75
    "SQL" : 25`, `
Languages
 Go ████████████████████████████████████████████████████████████████████████ 75
SQL ████████████████████████ 25`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := mermaid(t, tt.src, 80)
			if got != tt.want {
				t.Errorf("got%s\nwant%s", got, tt.want)
			}
		})
	}
}

// Whatever the links are, each line ends at something, each arrow points at a box and
// each text is there.
func TestFlowchartsOfAllShapesHold(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 4))
	for range 400 {
		var b strings.Builder
		b.WriteString([]string{"flowchart TD", "graph LR"}[rnd.IntN(2)] + "\n")
		n := 2 + rnd.IntN(9)
		name := func(i int) string { return "node" + string(rune('A'+i)) }
		for i := range n {
			b.WriteString(name(i) + []string{"[box %]", "{choice %}", "(round %)"}[rnd.IntN(3)] + "\n")
		}
		for range 1 + rnd.IntN(n+3) {
			from, to := rnd.IntN(n), rnd.IntN(n)
			if from == to {
				continue
			}
			b.WriteString(name(from) + []string{" --> ", " -.-> ", " -->|text| ", " --- "}[rnd.IntN(4)] + name(to) + "\n")
		}
		rows, err := drawMermaid(strings.Split(b.String(), "\n"), NewStyles(true), 400)
		if err != nil {
			t.Fatalf("%v\n%s", err, b.String())
		}
		d := drawing{settled: make([]int, len(rows))}
		for _, row := range rows {
			if strings.HasPrefix(b.String(), "flowchart TD") {
				row = strings.ReplaceAll(row, "text", " │  ") // a label stands on its line
			}
			d.rows = append(d.rows, glyphsOf(row))
		}
		if loose := d.looseEnds(); loose > 0 {
			t.Fatalf("%d lines end in nothing\n%s\n%s", loose, b.String(), strings.Join(rows, "\n"))
		}
		all := strings.Join(rows, "\n")
		if got := strings.Count(all, "box %") + strings.Count(all, "choice %") + strings.Count(all, "round %"); got != n {
			t.Fatalf("%d of %d boxes\n%s\n%s", got, n, b.String(), all)
		}
	}
}

func TestMermaidThatStaysText(t *testing.T) {
	for _, src := range []string{
		"", "flowchart TD", "gantt\ntitle x\nsection y", "classDiagram\nA <|-- B", "flowchart TD\nA[open --> B", "flowchart TD\n--> B", "flowchart TD\nA ~~ B",
		"sequenceDiagram\nhello", "sequenceDiagram\nparticipant A", "stateDiagram-v2\n[*] -> A", "pie\n\"a\" : x",
		"flowchart TD\nS --> A[" + strings.Repeat("x", 20) + "] & B[" + strings.Repeat("y", 20) + "] & C[" + strings.Repeat("z", 20) + "] & D & E & F",
	} {
		if rows, err := drawMermaid(strings.Split(src, "\n"), NewStyles(true), 60); err == nil {
			t.Errorf("%q was drawn:\n%s", src, strings.Join(rows, "\n"))
		}
	}
	const source = "flowchart LR\nC{A long question?} -->|yes| D[A long answer]\nC -->|no| E[Another long answer]"
	if got := showBlock(t, "mermaid", source, false, 24); !strings.Contains(strings.Join(strings.Fields(got), " "), "-->|no| E[Another long answer]") {
		t.Errorf("a diagram without room for it is not shown as it was written:\n%s", got)
	}
	got := showBlock(t, "mermaid", "gantt\n    title Plan", false, 60)
	if !strings.Contains(got, "title Plan") {
		t.Errorf("a kind that is not drawn: %q", got)
	}
	if got := showBlock(t, "mermaid", "graph TD\nA --> B", false, 60); !strings.Contains(got, "│ A │") || strings.Contains(got, "-->") {
		t.Errorf("a flowchart in an answer: %q", got)
	}
}

// The subgraphs of a neural network are its layers.
func TestNodesOfAGroupStandSideBySide(t *testing.T) {
	got := showBlock(t, "mermaid", `flowchart LR
  subgraph IN[in]
    x1["x1"]; x2["x2"]
  end
  subgraph HID[hidden]
    h1((h1)); h2((h2))
  end
  x1 -->|"w11"| h1; x2 --> h1
  x1 --> h2`, true, 100)
	column := func(s string) int {
		for row := range strings.SplitSeq(got, "\n") {
			if at := strings.Index(row, s); at >= 0 {
				return len([]rune(row[:at]))
			}
		}
		return -1
	}
	if a, b := column("h1"), column("h2"); a < 0 || a != b {
		t.Errorf("h1 is in column %d, h2 in %d:\n%s", a, b, got)
	}
	// Groups that lead to each other cannot, and are still drawn.
	got = showBlock(t, "mermaid", "flowchart TD\nsubgraph A\na1; a2\nend\nsubgraph B\nb1\nend\na1 --> b1\nb1 --> a2", true, 100)
	if !strings.Contains(got, "a2") || strings.Contains(got, "subgraph") {
		t.Errorf("not drawn:\n%s", got)
	}
}
