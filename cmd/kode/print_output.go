package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	outputFormatText       = "text"
	outputFormatJSON       = "json"
	outputFormatStreamJSON = "stream-json"

	maxStreamToolResultBytes = 32 << 10
	maxScrubInputBytes       = 4 * maxStreamToolResultBytes
	maxDeltaHoldbackBytes    = 512
	maxPEMHoldbackBytes      = 8 << 10
	maxToolInputDepth        = 32
	truncatedToolOutputNote  = "\n...[truncated]"
	redactedToken            = "[redacted]"
)

type streamSystemInitEvent struct {
	Type           string   `json:"type"`
	Subtype        string   `json:"subtype"`
	SessionID      string   `json:"session_id"`
	Model          string   `json:"model"`
	CWD            string   `json:"cwd"`
	Tools          []string `json:"tools"`
	PermissionMode string   `json:"permission_mode"`
}

type streamAssistantEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
}

type streamToolUseEvent struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Input any    `json:"input"`
}

type streamToolResultEvent struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	IsError bool   `json:"is_error"`
	Content string `json:"content"`
}

type printTokenUsage struct {
	Input  int `json:"input"`
	Cached int `json:"cached"`
	Output int `json:"output"`
}

type printResultEvent struct {
	Type       string          `json:"type"`
	Subtype    string          `json:"subtype"`
	Result     string          `json:"result"`
	SessionID  string          `json:"session_id"`
	Usage      printTokenUsage `json:"usage"`
	CostUSD    float64         `json:"cost_usd"`
	NumTurns   int             `json:"num_turns"`
	IsError    bool            `json:"is_error"`
	DurationMS int64           `json:"duration_ms"`
	// StructuredOutput is Result as JSON, with --json-schema.
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
}

func normalizeOutputFormat(raw string) (string, error) {
	switch raw {
	case "", outputFormatText:
		return outputFormatText, nil
	case outputFormatJSON, outputFormatStreamJSON:
		return raw, nil
	default:
		return "", errInvalidOutputFormat(raw)
	}
}

func errInvalidOutputFormat(raw string) error {
	return errors.New(`--output-format "` + ui.TermSafe(raw) + `": want text, json or stream-json`)
}

type scrubbedError struct {
	msg   string
	inner error
}

func (e scrubbedError) Error() string { return e.msg }
func (e scrubbedError) Unwrap() error { return e.inner }

func wrapScrubbedError(scrubber *eventScrubber, err error) error {
	if err == nil {
		return nil
	}
	var clean string
	if scrubber != nil {
		clean = scrubber.Clean(err.Error())
	} else {
		clean = scrubFreeTextSecrets(err.Error())
	}
	if clean == err.Error() {
		return err
	}
	return scrubbedError{msg: clean, inner: err}
}

// jsonLineWriter serializes values as compact NDJSON lines using encoding/json.
type jsonLineWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

func newJSONLineWriter(w io.Writer) *jsonLineWriter {
	return &jsonLineWriter{w: w}
}

func (j *jsonLineWriter) Write(v any) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.err != nil {
		return j.err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		j.err = err
		return err
	}
	if _, err := j.w.Write(buf.Bytes()); err != nil {
		j.err = err
		return err
	}
	return nil
}

func (j *jsonLineWriter) Err() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.err
}

var (
	urlUserInfoRe      = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/"'<>@]+)@`)
	urlQuerySecretRe   = regexp.MustCompile(`(?i)([?&](?:[a-z0-9_.-]*(?:key|token|secret|passw(?:or)?d|pwd|auth|credential)[a-z0-9_.-]*)=)([^&#\s"']+)`)
	httpHeaderSecretRe = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|x-api-key|api-key|openai-api-key|anthropic-api-key|x-auth-token|cookie|set-cookie)(\s*:\s*)([^\r\n",}]+)`)
	secretKeyNameRe    = regexp.MustCompile(`(?i)(?:key|token|secret|passw(?:or)?d|pwd|auth|credential)`)
	trailingAuthWordRe = regexp.MustCompile(`(?i)(?:bearer|basic|(?:proxy-)?authorization\s*:|x-api-key\s*:|api-key\s*:|openai-api-key\s*:|anthropic-api-key\s*:|x-auth-token\s*:|cookie\s*:|set-cookie\s*:)\s*$`)
)

// eventScrubber strips terminal escape sequences and redacts configured and
// pattern-matched secrets before strings enter structured JSON output.
type eventScrubber struct {
	literals []string
}

func newEventScrubber(cfg config.Config) *eventScrubber {
	return &eventScrubber{literals: sortedScrubberLiterals(configScrubberSecrets(cfg))}
}

// hideServers has s hide the credentials of all MCP servers: those that only the .mcp.json of
// the project names are known once m has read it. It is to be called before s is in use.
func (s *eventScrubber) hideServers(m *mcp.Manager) *eventScrubber {
	seen := map[string]bool{}
	for _, lit := range s.literals {
		seen[lit] = true
	}
	for _, secret := range m.Secrets() {
		if len(secret.Value()) >= minMCPSecret {
			addScrubberSecret(seen, secret.Value())
		}
	}
	s.literals = sortedScrubberLiterals(seen)
	return s
}

func (a *app) scrubber() *eventScrubber { return newEventScrubber(a.Config).hideServers(a.MCP) }

// minMCPSecret is the least length of a value of an MCP server that is hidden: the shorter
// ones are settings, such as "true", which would leave holes in every text.
const minMCPSecret = 8

func configScrubberSecrets(cfg config.Config) map[string]bool {
	seen := map[string]bool{}
	add := func(val string) {
		addScrubberSecret(seen, val)
	}
	collectURL := func(raw string) {
		collectURLScrubberSecrets(raw, add)
	}

	for _, prov := range cfg.Providers {
		add(prov.APIKey.Value())
		add(prov.AWS.SecretAccessKey.Value())
		add(prov.AWS.SessionToken.Value())
		collectURL(prov.BaseURL)
	}
	add(cfg.Remote.APIKey.Value())
	collectURL(cfg.Remote.URL)
	add(cfg.Web.Search.APIKey.Value())
	collectURL(cfg.Web.Search.URL)
	for _, servers := range []config.MCPConfig{cfg.MCP, cfg.ProjectMCP} {
		for _, srv := range servers.Servers {
			for _, secret := range srv.Secrets() {
				if len(secret.Value()) >= minMCPSecret {
					add(secret.Value())
				}
			}
		}
	}
	// A model name can be a URL with credentials in it.
	for _, m := range append([]config.ModelSpec{cfg.Models.Main, cfg.Models.Fast, cfg.Models.Compact, cfg.Models.Embedding}, cfg.Models.Choices...) {
		collectURL(m.Model)
	}
	return seen
}

func addScrubberSecret(seen map[string]bool, val string) {
	val = strings.TrimSpace(val)
	if len(val) < 4 || seen[val] {
		return
	}
	seen[val] = true
}

func collectURLScrubberSecrets(raw string, add func(string)) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	if u.User != nil {
		if pw, ok := u.User.Password(); ok {
			add(pw)
			add(url.QueryEscape(pw))
		}
		add(u.User.String())
	}
	if u.RawQuery != "" {
		for k, vals := range u.Query() {
			if secretKeyNameRe.MatchString(k) {
				for _, v := range vals {
					add(v)
				}
			}
		}
	}
}

func sortedScrubberLiterals(seen map[string]bool) []string {
	lits := make([]string, 0, len(seen))
	for k := range seen {
		lits = append(lits, k)
	}
	slices.SortFunc(lits, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return lits
}

func scrubSecretsOnly(s string) string {
	if s == "" {
		return ""
	}
	s = memory.ScrubSecrets(s)
	s = urlUserInfoRe.ReplaceAllString(s, "${1}"+redactedToken+"@")
	s = urlQuerySecretRe.ReplaceAllString(s, "${1}"+redactedToken)
	s = httpHeaderSecretRe.ReplaceAllString(s, "${1}${2}"+redactedToken)
	return s
}

func scrubFreeTextSecrets(s string) string {
	if s == "" {
		return ""
	}
	return scrubSecretsOnly(stripANSI(s))
}

func (s *eventScrubber) Clean(text string) string {
	if text == "" {
		return ""
	}
	text = stripANSI(text)
	return s.scrubNoANSI(text)
}

func (s *eventScrubber) scrubNoANSI(text string) string {
	if text == "" {
		return ""
	}
	if s != nil {
		for _, lit := range s.literals {
			text = strings.ReplaceAll(text, lit, redactedToken)
		}
	}
	text = memory.ScrubSecrets(text)
	text = urlUserInfoRe.ReplaceAllString(text, "${1}"+redactedToken+"@")
	text = urlQuerySecretRe.ReplaceAllString(text, "${1}"+redactedToken)
	text = httpHeaderSecretRe.ReplaceAllString(text, "${1}${2}"+redactedToken)
	return text
}

// CleanModelText scrubs text the model wrote (assistant deltas and the final
// result) without changing ordinary prose: it strips terminal escapes and
// redacts the secrets kode holds and well-known token shapes, but not
// header, query or NAME=value look-alikes, so an example such as
// curl -H "Authorization: Bearer $TOKEN" passes through as written.
func (s *eventScrubber) CleanModelText(text string) string {
	return s.scrubModelNoANSI(stripANSI(text))
}

func (s *eventScrubber) scrubModelNoANSI(text string) string {
	if text == "" {
		return ""
	}
	if s != nil {
		for _, lit := range s.literals {
			text = strings.ReplaceAll(text, lit, redactedToken)
		}
	}
	return memory.ScrubSecretTokens(text)
}

func (s *eventScrubber) CleanBoundedToolResult(content string) string {
	if len(content) > maxScrubInputBytes {
		content = textutil.TruncateUTF8(content, maxScrubInputBytes)
	}
	cleaned := s.Clean(content)
	if len(cleaned) <= maxStreamToolResultBytes {
		return cleaned
	}
	limit := max(0, maxStreamToolResultBytes-len(truncatedToolOutputNote))
	return textutil.TruncateUTF8(cleaned, limit) + truncatedToolOutputNote
}

func (s *eventScrubber) ParseAndCleanToolInput(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
			return s.cleanJSONValue(obj, 0)
		}
	}
	return map[string]any{"_raw": s.CleanBoundedToolResult(raw)}
}

func (s *eventScrubber) cleanJSONValue(v any, depth int) any {
	if depth >= maxToolInputDepth {
		return "[truncated-depth]"
	}
	switch val := v.(type) {
	case string:
		return s.Clean(val)
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			out[s.Clean(k)] = s.cleanJSONValue(elem, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = s.cleanJSONValue(elem, depth+1)
		}
		return out
	default:
		return v
	}
}

type vtCleanState uint8

const (
	vtCleanGround vtCleanState = iota
	vtCleanEsc
	vtCleanEscInter
	vtCleanCSI
	vtCleanOSC
	vtCleanString
	vtCleanStringEsc
)

// vtStripper removes terminal escape sequences (CSI, OSC, DCS/SOS/PM/APC,
// 2-byte ESC and C1 control codes), bare carriage returns, C0 controls other
// than newline/tab, and Trojan Source bidi overrides across chunk boundaries.
type vtStripper struct {
	state vtCleanState
}

func isBidiControl(r rune) bool {
	return r == '\u061c' || r == '\u200e' || r == '\u200f' ||
		(r >= '\u202a' && r <= '\u202e') ||
		(r >= '\u2066' && r <= '\u2069')
}

func (v *vtStripper) Push(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		v.feedRune(&b, r)
	}
	return b.String()
}

func (v *vtStripper) feedRune(b *strings.Builder, r rune) {
	switch v.state {
	case vtCleanGround:
		switch {
		case r == 0x1b:
			v.state = vtCleanEsc
		case r == 0x9b:
			v.state = vtCleanCSI
		case r == 0x9d:
			v.state = vtCleanOSC
		case r == 0x90 || r == 0x98 || r == 0x9e || r == 0x9f:
			v.state = vtCleanString
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidiControl(r):
			// Drop raw C0/C1 controls (including bare CR/BEL/BS/NUL) and bidi overrides.
		default:
			b.WriteRune(r)
		}
	case vtCleanEsc:
		switch {
		case r == '[':
			v.state = vtCleanCSI
		case r == ']':
			v.state = vtCleanOSC
		case r == 'P' || r == 'X' || r == '^' || r == '_':
			v.state = vtCleanString
		case r == 0x1b:
		case r >= 0x20 && r <= 0x2f:
			v.state = vtCleanEscInter
		default:
			v.state = vtCleanGround
		}
	case vtCleanEscInter:
		switch {
		case r == 0x1b:
			v.state = vtCleanEsc
		case r >= 0x20 && r <= 0x2f:
		default:
			v.state = vtCleanGround
		}
	case vtCleanCSI:
		switch {
		case r == 0x1b:
			v.state = vtCleanEsc
		case r == 0x18 || r == 0x1a || (r >= 0x40 && r <= 0x7e):
			v.state = vtCleanGround
		}
	case vtCleanOSC, vtCleanString:
		switch {
		case r == 0x07 && v.state == vtCleanOSC:
			v.state = vtCleanGround
		case r == 0x9c || r == 0x18 || r == 0x1a:
			v.state = vtCleanGround
		case r == 0x1b:
			v.state = vtCleanStringEsc
		}
	case vtCleanStringEsc:
		v.state = vtCleanGround
		if r != '\\' {
			v.state = vtCleanEsc
			v.feedRune(b, r)
		}
	}
}

func stripANSI(s string) string {
	var st vtStripper
	return st.Push(s)
}

// assistantDeltaStream strips split ANSI sequences and holds back only the
// active trailing word (or auth-header prefix) so secrets split across SSE
// delta chunks are scrubbed before emission.
type assistantDeltaStream struct {
	mu       sync.Mutex
	vt       vtStripper
	scrubber *eventScrubber
	pending  string
	inKey    bool // a private key longer than the holdback goes on
}

func newAssistantDeltaStream(scrubber *eventScrubber) *assistantDeltaStream {
	return &assistantDeltaStream{scrubber: scrubber}
}

func (d *assistantDeltaStream) Push(delta string) string {
	d.mu.Lock()
	defer d.mu.Unlock()

	clean := d.vt.Push(delta)
	if clean == "" {
		return ""
	}
	d.pending += clean
	if d.inKey && !d.leaveKey() {
		return ""
	}

	if strings.Contains(d.pending, "-----BEGIN ") && !strings.Contains(d.pending, "-----END ") {
		if len(d.pending) < maxPEMHoldbackBytes {
			return ""
		}
		if d.inKey = opensPrivateKey(d.pending); d.inKey {
			emit := d.scrubber.scrubModelNoANSI(d.pending)
			d.pending = ""
			return emit
		}
	}

	cut := safeDeltaCut(d.pending)
	if cut <= 0 {
		return ""
	}
	emit := d.scrubber.scrubModelNoANSI(d.pending[:cut])
	d.pending = d.pending[cut:]
	return emit
}

func (d *assistantDeltaStream) Flush() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == "" || d.inKey {
		return ""
	}
	emit := d.scrubber.scrubModelNoANSI(d.pending)
	d.pending = ""
	return emit
}

// Drop forgets what is held back of an answer that broke off.
func (d *assistantDeltaStream) Drop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.vt, d.pending, d.inKey = vtStripper{}, "", false
}

// opensPrivateKey reports whether the last block that s begins is a private key.
func opensPrivateKey(s string) bool {
	line, _, _ := strings.Cut(s[strings.LastIndex(s, "-----BEGIN "):], "\n")
	return strings.Contains(line, "PRIVATE KEY")
}

// leaveKey drops what is pending of a private key and reports whether its END
// line has come.
func (d *assistantDeltaStream) leaveKey() bool {
	const end = "-----END "
	at := strings.Index(d.pending, end)
	if at < 0 {
		d.pending = d.pending[max(0, len(d.pending)-len(end)):] // it may be cut in two
		return false
	}
	_, rest, whole := strings.Cut(d.pending[at+len(end):], "-----")
	if whole {
		d.pending, d.inKey = rest, false
	}
	return whole
}

func safeDeltaCut(s string) int {
	lastWS := strings.LastIndexAny(s, " \n\t")
	if lastWS < 0 {
		if len(s) <= maxDeltaHoldbackBytes {
			return 0
		}
		return len(textutil.TruncateUTF8(s, len(s)-maxDeltaHoldbackBytes))
	}
	cut := lastWS + 1
	// Keep multi-token auth headers ("Bearer <tok>", "Authorization: <tok>")
	// together when the chunk ended right after the header keyword.
	prefix := s[:cut]
	if loc := trailingAuthWordRe.FindStringIndex(prefix); loc != nil {
		if len(s)-loc[0] <= maxDeltaHoldbackBytes {
			return loc[0]
		}
	}
	return cut
}

// streamToolOrderer emits tool_use and tool_result NDJSON lines in call-index
// order within each step, even when parallel read-only tools finish out of order.
type streamToolOrderer struct {
	mu        sync.Mutex
	enc       *jsonLineWriter
	scrubber  *eventScrubber
	step      int
	hasStep   bool
	nextStart int
	nextDone  int
	starts    map[int]streamToolUseEvent
	dones     map[int]streamToolResultEvent
}

func newStreamToolOrderer(enc *jsonLineWriter, scrubber *eventScrubber) *streamToolOrderer {
	return &streamToolOrderer{
		enc:      enc,
		scrubber: scrubber,
		starts:   map[int]streamToolUseEvent{},
		dones:    map[int]streamToolResultEvent{},
	}
}

func (o *streamToolOrderer) OnStart(ev agent.ToolEvent) {
	useEv := streamToolUseEvent{
		Type:  "tool_use",
		ID:    o.scrubber.Clean(ev.CallID),
		Name:  o.scrubber.Clean(ev.ToolName),
		Input: o.scrubber.ParseAndCleanToolInput(ev.Arguments),
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	o.advanceStepLocked(ev.Step)
	o.starts[ev.Index] = useEv
	o.drainLocked()
}

func (o *streamToolOrderer) OnDone(ev agent.ToolEvent, res agent.ToolResult) {
	content := res.Content
	if res.UserRejected && strings.TrimSpace(content) == "" {
		content = "declined"
	}
	resEv := streamToolResultEvent{
		Type:    "tool_result",
		ID:      o.scrubber.Clean(ev.CallID),
		IsError: res.IsError || res.UserRejected,
		Content: o.scrubber.CleanBoundedToolResult(content),
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	o.advanceStepLocked(ev.Step)
	o.dones[ev.Index] = resEv
	o.drainLocked()
}

func (o *streamToolOrderer) Flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.flushAllLocked()
}

func (o *streamToolOrderer) advanceStepLocked(step int) {
	if !o.hasStep {
		o.step = step
		o.hasStep = true
		return
	}
	if step != o.step {
		o.flushAllLocked()
		o.step = step
		o.nextStart = 0
		o.nextDone = 0
	}
}

func (o *streamToolOrderer) drainLocked() {
	for {
		ev, ok := o.starts[o.nextStart]
		if !ok {
			break
		}
		delete(o.starts, o.nextStart)
		o.nextStart++
		_ = o.enc.Write(ev)
	}
	for o.nextDone < o.nextStart {
		ev, ok := o.dones[o.nextDone]
		if !ok {
			break
		}
		delete(o.dones, o.nextDone)
		o.nextDone++
		_ = o.enc.Write(ev)
	}
}

func (o *streamToolOrderer) flushAllLocked() {
	startIdx := make([]int, 0, len(o.starts))
	for idx := range o.starts {
		startIdx = append(startIdx, idx)
	}
	slices.Sort(startIdx)
	for _, idx := range startIdx {
		_ = o.enc.Write(o.starts[idx])
		delete(o.starts, idx)
	}

	doneIdx := make([]int, 0, len(o.dones))
	for idx := range o.dones {
		doneIdx = append(doneIdx, idx)
	}
	slices.Sort(doneIdx)
	for _, idx := range doneIdx {
		_ = o.enc.Write(o.dones[idx])
		delete(o.dones, idx)
	}
}

// resultSubtypeForError names a failed run. A deadline is no interrupt: only a
// signal ends a print run early, and that cancels.
func resultSubtypeForError(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, ui.ErrInputInterrupted) {
		return "error_interrupted"
	}
	if errors.Is(err, llm.ErrSpendCap) {
		return "error_max_budget_usd"
	}
	return "error_during_execution"
}

func resultSubtypeForIncomplete(outcome agent.TurnOutcome) string {
	switch {
	case outcome.StoppedByUser:
		return "error_declined"
	case strings.HasPrefix(outcome.Notice, schemaMismatchNote):
		return "error_max_structured_output_retries"
	case strings.Contains(outcome.Notice, "maximum") && strings.Contains(outcome.Notice, "steps"):
		return "error_max_turns"
	default:
		return "error_incomplete"
	}
}

func writeStartupErrorJSON(stdout io.Writer, startedAt time.Time, nowFn func() time.Time, err error) {
	enc := newJSONLineWriter(stdout)
	_ = enc.Write(printResultEvent{
		Type:       "result",
		Subtype:    resultSubtypeForError(err),
		Result:     scrubFreeTextSecrets(err.Error()),
		SessionID:  "",
		Usage:      printTokenUsage{},
		CostUSD:    0,
		NumTurns:   0,
		IsError:    true,
		DurationMS: max(0, nowFn().Sub(startedAt).Milliseconds()),
	})
}

// oneShotReporter writes the result event of a structured print run.
type oneShotReporter struct {
	instance   *app
	schema     *answerSchema
	scrubber   *eventScrubber
	enc        *jsonLineWriter
	activeSess *activeSession
	startedAt  time.Time
	nowFn      func() time.Time
}

// writeFinal reports the turn's result. Model text keeps its wording
// (CleanModelText); an error string also gets the header, query and
// NAME=value heuristics, since it may echo an upstream request.
func (r *oneShotReporter) writeFinal(subtype, resultText string, steps int, isErr bool) error {
	clean := r.scrubber.Clean(resultText)
	if !isErr {
		clean = r.scrubber.CleanModelText(resultText)
	}
	var sum llm.UsageSummary
	if r.instance.LLMRouter != nil {
		sum = r.instance.LLMRouter.Summary()
	}
	clean, structured := r.schema.output(clean, resultText, isErr)
	return r.enc.Write(printResultEvent{
		Type:      "result",
		Subtype:   subtype,
		Result:    clean,
		SessionID: r.activeSess.currentID(),
		Usage: printTokenUsage{
			Input:  sum.InputTokens,
			Cached: sum.CachedInputTokens,
			Output: sum.OutputTokens,
		},
		CostUSD:    sum.TotalCostUSD,
		NumTurns:   steps,
		IsError:    isErr,
		DurationMS: max(0, r.nowFn().Sub(r.startedAt).Milliseconds()),

		StructuredOutput: structured,
	})
}

func (r *oneShotReporter) fail(subtype, msg string, steps int, origErr error) error {
	_ = r.writeFinal(subtype, msg, steps, true)
	return wrapScrubbedError(r.scrubber, origErr)
}

// failStart ends a run that failed before the turn began.
func (r *oneShotReporter) failStart(err error) error {
	return r.fail(resultSubtypeForError(err), err.Error(), 0, err)
}

// enableStructuredStream installs the stream-json hooks that report the init
// event, assistant text deltas and ordered tool events. It returns nil streams
// for any other output format.
func enableStructuredStream(
	format string,
	run oneShotRun,
	sess *agent.Session,
	activeSess *activeSession,
	scrubber *eventScrubber,
	enc *jsonLineWriter,
	hooks *agent.TurnHooks,
) (*assistantDeltaStream, *streamToolOrderer, error) {
	if format != outputFormatStreamJSON {
		return nil, nil, nil
	}
	prefix := sess.Prefix()
	toolNames := make([]string, len(prefix.Tools))
	for i, sp := range prefix.Tools {
		toolNames[i] = scrubber.Clean(sp.Name)
	}
	slices.Sort(toolNames)
	initEv := streamSystemInitEvent{
		Type:           "system",
		Subtype:        "init",
		SessionID:      activeSess.currentID(),
		Model:          scrubber.Clean(run.instance.LLMRouter.ModelsSnapshot().Main.Model),
		CWD:            scrubber.Clean(run.instance.Workspace.CWD),
		Tools:          toolNames,
		PermissionMode: scrubber.Clean(string(run.instance.Authorizer.Mode())),
	}
	if err := enc.Write(initEv); err != nil {
		return nil, nil, err
	}

	deltas := newAssistantDeltaStream(scrubber)
	orderer := newStreamToolOrderer(enc, scrubber)
	baseStart, baseDone := hooks.OnToolStart, hooks.OnToolDone

	hooks.OnStepStart = func(_ int) {
		deltas.Drop() // of a model that stopped in the middle, whose place another one takes
		orderer.Flush()
	}
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if ev.TextDelta == "" {
			return nil
		}
		chunk := deltas.Push(ev.TextDelta)
		if chunk == "" {
			return nil
		}
		return enc.Write(streamAssistantEvent{Type: "assistant", Delta: chunk})
	}
	hooks.OnStepComplete = func(_ int, _ bool) error {
		if rest := deltas.Flush(); rest != "" {
			return enc.Write(streamAssistantEvent{Type: "assistant", Delta: rest})
		}
		return nil
	}
	hooks.OnToolStart = func(ev agent.ToolEvent) {
		if baseStart != nil {
			baseStart(ev)
		}
		orderer.OnStart(ev)
	}
	hooks.OnToolDone = func(ev agent.ToolEvent, res agent.ToolResult) {
		if baseDone != nil {
			baseDone(ev, res)
		}
		orderer.OnDone(ev, res)
	}
	return deltas, orderer, nil
}

// flushStructuredStream writes what the delta stream still holds and what the
// tool orderer is waiting to report.
func flushStructuredStream(enc *jsonLineWriter, deltas *assistantDeltaStream, orderer *streamToolOrderer) {
	if deltas != nil {
		if rest := deltas.Flush(); rest != "" {
			_ = enc.Write(streamAssistantEvent{Type: "assistant", Delta: rest})
		}
	}
	if orderer != nil {
		orderer.Flush()
	}
}

// finishStructuredTurn reports a failed run, or the turn's final answer.
func finishStructuredTurn(
	enc *jsonLineWriter,
	report *oneShotReporter,
	activity *ui.Activity,
	outcome agent.TurnOutcome,
	runErr error,
) error {
	if runErr != nil {
		if errors.Is(runErr, enc.Err()) && enc.Err() != nil {
			return runErr
		}
		return report.fail(resultSubtypeForError(runErr), runErr.Error(), outcome.Steps, runErr)
	}
	if wErr := enc.Err(); wErr != nil {
		return wErr
	}

	notice, resErr := oneShotResult(outcome)
	if notice != "" {
		activity.Info(notice)
	}
	if resErr != nil {
		errText := resErr.Error()
		if body := strings.TrimSpace(outcome.FinalMessage.Content); body != "" && body != strings.TrimSpace(outcome.Notice) {
			errText = body + "\n" + errText
		}
		return report.fail(resultSubtypeForIncomplete(outcome), errText, outcome.Steps, resErr)
	}
	return report.writeFinal("success", outcome.FinalMessage.Content, outcome.Steps, false)
}

func runStructuredOneShotPrint(
	ctx context.Context,
	run oneShotRun,
	stdout io.Writer,
	format string,
	startedAt time.Time,
	nowFn func() time.Time,
) error {
	scrubber := run.instance.scrubber()
	run.in.schema.redactWith(scrubber.CleanModelText)
	enc := newJSONLineWriter(stdout)
	activeSess := newActiveSession()
	report := &oneShotReporter{
		instance:   run.instance,
		schema:     run.in.schema,
		scrubber:   scrubber,
		enc:        enc,
		activeSess: activeSess,
		startedAt:  startedAt,
		nowFn:      nowFn,
	}

	if err := run.instance.attachTools(ctx, run.approver, run.activity); err != nil {
		return report.failStart(err)
	}
	scrubber.hideServers(run.instance.MCP)
	sess, loop, err := openPrintSession(ctx, run.instance, run.approver, run.activity, activeSess, run.resume)
	if err != nil {
		return report.failStart(err)
	}
	resolvedPrompt, err := run.in.expand(ctx, run.instance, run.status, run.activity)
	if err != nil {
		return report.failStart(err)
	}

	hooks := activityHooks(run.activity, nil)
	deltas, orderer, err := enableStructuredStream(format, run, sess, activeSess, scrubber, enc, &hooks)
	if err != nil {
		return err
	}

	ctx = llm.WithQuotaWait(ctx, run.instance.autoMode)
	hooks.BeforeStep = activeSess.whileWorking(ctx, run.instance, sess)
	endTurn := activeSess.beginTurn(run.instance, sess, false)
	outcome, runErr := run.in.run(ctx, loop, resolvedPrompt, hooks)
	endTurn()
	run.activity.Finish()
	flushStructuredStream(enc, deltas, orderer)
	activeSess.saveBestEffort(ctx, run.instance, sess)

	return finishStructuredTurn(enc, report, run.activity, outcome, runErr)
}
