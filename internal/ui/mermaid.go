package ui

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Models answer with Mermaid when they are asked for a diagram. kode draws the
// kinds that a grid of characters can show: flowcharts and state diagrams here,
// sequence diagrams in mermaid_sequence.go. All others stay as they were written.
const mermaidLang = "mermaid"

const (
	maxMermaidLines = 400
	maxMermaidBytes = 32 << 10
	maxFlowNodes    = 120
	maxFlowEdges    = 240
)

var errMermaid = errors.New("no diagram that can be drawn")

type flowShape uint8

const (
	flowBox flowShape = iota
	flowRound
	flowChoice // a decision
	flowDot    // the start or the end of a state diagram
)

type flowNode struct {
	id, text string
	shape    flowShape
	group    int // the subgraph, 0 for none

	// The layout: size and place in cells. A bend is a place on the way of an
	// edge over a layer, a label is one with the text of the edge.
	lines       []string
	bend, label bool
	layer, slot int // the slot is its place in the order of the layer
	along, over int // size along the layers, and over them
	at          int // its place along the layer
}

type flowEdge struct {
	from, to   *flowNode
	label      string
	dashed     bool
	head, tail bool // arrows at to, and at from
	back       bool // it goes against the layers
}

type flow struct {
	nodes  []*flowNode
	edges  []*flowEdge
	groups []string
	across bool // from left to right
}

// drawMermaid returns the rows of the diagram, none wider than width.
func drawMermaid(lines []string, st Styles, width int) ([]string, error) {
	if len(lines) > maxMermaidLines {
		return nil, errMermaid
	}
	var body []string
	size := 0
	for _, line := range lines {
		if size += len(line); size > maxMermaidBytes {
			return nil, errMermaid
		}
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "%%") {
			body = append(body, line)
		}
	}
	if len(body) < 2 {
		return nil, errMermaid
	}
	kind, dir, _ := strings.Cut(strings.TrimRight(body[0], "; "), " ")
	switch kind {
	case "flowchart", "graph":
		f, err := parseFlow(body[1:])
		if err != nil {
			return nil, err
		}
		dir = strings.TrimSpace(dir)
		f.across = dir == "LR" || dir == "RL"
		return f.draw(st, width)
	case "stateDiagram", "stateDiagram-v2":
		f, err := parseStates(body[1:])
		if err != nil {
			return nil, err
		}
		return f.draw(st, width)
	case "sequenceDiagram":
		s, err := parseSequence(body[1:])
		if err != nil {
			return nil, err
		}
		return s.draw(st, width)
	case "pie":
		return drawPie(body, st, width)
	}
	return nil, errMermaid
}

var pieSlice = textutil.Lazily(`^"([^"]*)"\s*:\s*([\d.]+)$`)

// drawPie shows a pie as bars, which are easier to compare.
func drawPie(body []string, st Styles, width int) ([]string, error) {
	c := &chart{}
	for i, line := range body {
		if m := pieSlice.Get().FindStringSubmatch(line); m != nil {
			if err := c.addRow(plainLabel(m[1]), m[2]); err != nil {
				return nil, err
			}
		} else if _, title, ok := strings.Cut(line, "title "); ok {
			c.title = plainLabel(title)
		} else if i > 0 {
			return nil, errMermaid
		}
	}
	if len(c.labels) == 0 {
		return nil, errMermaid
	}
	rows := c.barRows(st, width)
	if c.title != "" {
		rows = append([]string{c.title}, rows...)
	}
	return rows, nil
}

func (f *flow) node(id string) *flowNode {
	if i := slices.IndexFunc(f.nodes, func(n *flowNode) bool { return n.id == id }); i >= 0 {
		return f.nodes[i]
	}
	n := &flowNode{id: id, text: id}
	f.nodes = append(f.nodes, n)
	return n
}

var (
	flowID = textutil.Lazily(`^\s*([\pL\pN_][\pL\pN_.]*(?:-[\pL\pN_.]+)*)`)
	// A link with its text behind it, and one with its text inside.
	flowLink  = textutil.Lazily(`^\s*(<)?(-{3,}|-{2,}[>ox]|={3,}|={2,}[>ox]|-\.+-[>ox]?)(?:\|([^|]*)\|)?`)
	flowTexed = textutil.Lazily(`^\s*(<)?(--|==|-\.)\s*([^-=.>\s].*?)\s*(-{2,}>|-{3,}|={2,}>|={3,}|\.+->?)`)
	flowClass = textutil.Lazily(`^:::[\w-]+`)
	flowBreak = textutil.Lazily(`(?i)<br\s*/?>|\\n`)
	flowTag   = textutil.Lazily(`</?[a-zA-Z][^<>]*>`)
	// Lines that only change the looks.
	flowLooks = textutil.Lazily(`^(classDef|class|style|linkStyle|click|direction|accTitle|accDescr)\b`)
	flowGroup = textutil.Lazily(`^subgraph\s+(.*)$`)
)

// flowShapes are the brackets around the text of a node, the longer ones first.
var flowShapes = []struct {
	open, shut string
	shape      flowShape
}{
	{"([", "])", flowRound}, {"((", "))", flowRound}, {"[[", "]]", flowBox}, {"[(", ")]", flowRound}, {"{{", "}}", flowChoice},
	{"[/", "/]", flowBox}, {"[\\", "\\]", flowBox}, {"[", "]", flowBox}, {"(", ")", flowRound}, {"{", "}", flowChoice}, {">", "]", flowBox},
}

func parseFlow(lines []string) (*flow, error) {
	f := &flow{}
	var open []int // the subgraphs that the line is in
	for _, line := range lines {
		line = strings.TrimRight(line, "; ")
		switch m := flowGroup.Get().FindStringSubmatch(line); {
		case flowLooks.Get().MatchString(line):
		case m != nil:
			name := m[1]
			if at := strings.IndexByte(name, '['); at >= 0 {
				name = strings.TrimSuffix(name[at+1:], "]")
			}
			f.groups = append(f.groups, plainLabel(name))
			open = append(open, len(f.groups))
		case line == "end" && len(open) > 0:
			open = open[:len(open)-1]
		default:
			group := 0
			if len(open) > 0 {
				group = open[len(open)-1]
			}
			if err := f.statement(line, group); err != nil {
				return nil, err
			}
		}
	}
	return f, f.check()
}

func (f *flow) check() error {
	if len(f.nodes) == 0 || len(f.nodes) > maxFlowNodes || len(f.edges) > maxFlowEdges {
		return errMermaid
	}
	return nil
}

// statement reads nodes and the links between them: A & B --> C -- yes --> D.
func (f *flow) statement(line string, group int) error {
	var before []*flowNode
	var link flowEdge
	for {
		nodes, rest, err := f.nodeList(line, group)
		if err != nil {
			return err
		}
		if len(f.edges)+len(before)*len(nodes) > maxFlowEdges {
			return errMermaid
		}
		for _, a := range before {
			for _, b := range nodes {
				e := link
				e.from, e.to = a, b
				f.edges = append(f.edges, &e)
			}
		}
		if rest = strings.TrimSpace(rest); rest == "" {
			return nil
		}
		if next, ok := strings.CutPrefix(rest, ";"); ok { // more than one in a line
			return f.statement(next, group)
		}
		text, end := "", ""
		m := flowLink.Get().FindStringSubmatch(rest)
		if m != nil {
			text, end = m[3], m[2]
		} else if m = flowTexed.Get().FindStringSubmatch(rest); m != nil {
			text, end = m[3], m[4]
		} else {
			return errMermaid
		}
		link = flowEdge{label: plainLabel(text), tail: m[1] != "", dashed: strings.Contains(m[0], "."), head: strings.HasSuffix(end, ">")}
		if m[3] != "" && !strings.Contains(m[2]+end, ".") {
			link.dashed = false // the dot was in the text
		}
		before, line = nodes, rest[len(m[0]):]
	}
}

func (f *flow) nodeList(line string, group int) (nodes []*flowNode, rest string, err error) {
	for {
		m := flowID.Get().FindStringSubmatch(line)
		if m == nil {
			return nil, "", errMermaid
		}
		n := f.node(m[1])
		if len(f.nodes) > maxFlowNodes {
			return nil, "", errMermaid
		}
		if n.group == 0 {
			n.group = group
		}
		line = line[len(m[0]):]
		for _, s := range flowShapes {
			inner, ok := strings.CutPrefix(line, s.open)
			if !ok {
				continue
			}
			end := textEnd(inner, s.shut)
			if end < 0 {
				return nil, "", errMermaid
			}
			n.text, n.shape = plainLabel(inner[:end]), s.shape
			line = inner[end+len(s.shut):]
			break
		}
		line = strings.TrimPrefix(line, flowClass.Get().FindString(line))
		nodes = append(nodes, n)
		next, ok := strings.CutPrefix(strings.TrimLeft(line, " "), "&")
		if !ok {
			return nodes, line, nil
		}
		line = next
	}
}

// textEnd is where the text of a node ends: at its bracket, but not at one within quotes.
func textEnd(s, shut string) int {
	from := 0
	if strings.HasPrefix(s, `"`) {
		q := strings.IndexByte(s[1:], '"')
		if q < 0 {
			return -1
		}
		from = q + 2
	}
	at := strings.Index(s[from:], shut)
	if at < 0 {
		return -1
	}
	return from + at
}

// plainLabel is a label without its quotes and tags, a line break for each <br>.
func plainLabel(s string) string {
	s = strings.TrimSpace(s)
	if in, ok := strings.CutPrefix(s, `"`); ok && strings.Count(s, `"`) == 2 {
		s = strings.TrimSuffix(in, `"`) // both signs belong to the label, one at its end is of its text
	}
	s = flowTag.Get().ReplaceAllString(flowBreak.Get().ReplaceAllString(s, "\n"), "")
	s = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&", "&quot;", `"`, "#quot;", `"`, "**", "", "`", "").Replace(s)
	var out []string
	for part := range strings.SplitSeq(s, "\n") {
		out = append(out, TermSafe(strings.TrimSpace(part)))
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

var (
	stateLink = textutil.Lazily(`^(\[\*\]|[\pL\pN_.-]+?)\s*-->\s*(\[\*\]|[\pL\pN_.-]+)\s*(?::\s*(.*))?$`)
	stateName = textutil.Lazily(`^state\s+"([^"]*)"\s+as\s+([\pL\pN_.-]+)$`)
	stateKind = textutil.Lazily(`^state\s+([\pL\pN_.-]+)\s+<<(choice|fork|join)>>$`)
	stateText = textutil.Lazily(`^([\pL\pN_.-]+)\s*:\s*(.+)$`)
	stateOpen = textutil.Lazily(`^state\s+(?:"([^"]*)"\s+as\s+)?([\pL\pN_.-]+)\s*\{$`)
)

func parseStates(lines []string) (*flow, error) {
	f := &flow{}
	var open []int
	state := func(id, end string) *flowNode {
		group := 0
		if len(open) > 0 {
			group = open[len(open)-1]
		}
		if id == "[*]" { // each composite state has a start and an end of its own
			n := f.node(end + string(rune('0'+group)))
			n.text, n.shape, n.group = "●", flowDot, group
			return n
		}
		n := f.node(id)
		if n.shape == flowBox { // a new one
			n.shape, n.text = flowRound, strings.ReplaceAll(id, "_", " ")
		}
		if n.group == 0 {
			n.group = group
		}
		return n
	}
	for _, line := range lines {
		line = strings.TrimRight(line, "; ")
		if m := stateLink.Get().FindStringSubmatch(line); m != nil {
			f.edges = append(f.edges, &flowEdge{from: state(m[1], "start"), to: state(m[2], "end"), label: plainLabel(m[3]), head: true})
		} else if m := stateName.Get().FindStringSubmatch(line); m != nil {
			state(m[2], "").text = plainLabel(m[1])
		} else if m := stateKind.Get().FindStringSubmatch(line); m != nil {
			state(m[1], "").shape = flowChoice
		} else if m := stateOpen.Get().FindStringSubmatch(line); m != nil {
			f.groups = append(f.groups, plainLabel(cmp.Or(m[1], m[2])))
			open = append(open, len(f.groups))
		} else if m := stateText.Get().FindStringSubmatch(line); m != nil {
			state(m[1], "").text = plainLabel(m[2])
		} else if line == "}" && len(open) > 0 {
			open = open[:len(open)-1]
		} else if !flowLooks.Get().MatchString(line) && !strings.HasPrefix(line, "note ") && line != "end note" && line != "--" {
			return nil, errMermaid
		}
	}
	return f, f.check()
}
