package slash

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

type modelsSetUp struct {
	ModelController
	models config.ModelsConfig
}

func (m modelsSetUp) ModelsSnapshot() config.ModelsConfig { return m.models }

// byModelRouter has a main model in the middle of the prices, a name for the settings that matter,
// and a session whose limits only the word "more" loosens.
func byModelRouter() *Router {
	price := func(name string, in, out float64) config.ModelSpec {
		return config.ModelSpec{Model: name, Pricing: config.ModelPricing{InputPer1M: in, OutputPer1M: out}}
	}
	models := config.ModelsConfig{
		Main: price("middle", 1, 5),
		// What is not priced in full, or costs more for what comes from the cache, is not cheaper.
		Choices: []config.ModelSpec{price("cheap", 0.1, 0.5), price("dear", 1, 6), price("half", 0.1, 0), price("uncached", 1, 5), {Model: "unknown"}},
	}
	models.Main.Pricing.CachedPer1M = 0.1
	onOff := []SettingChoice{{Value: "on", Does: "is there"}, {Value: "off", Does: "is not"}}
	set := func(context.Context, string) (string, error) { return "set", nil }
	return NewRouter(Options{
		Models: modelsSetUp{models: models}, Config: config.Config{Models: models},
		Settings: []Setting{
			{Key: "permissions.default_mode", Label: "Mode at the start", Choices: onOff, Set: set, Grant: OnlyUser},
			{Key: "ui.bell", Label: "Bell", Choices: onOff, Set: set, Grant: Free},
			{Key: "tools.desktop", Label: "Work in your apps", Choices: onOff, Set: set},
		},
		Conversation: ConversationCommands{LoosensLimits: func(args string) bool { return strings.Contains(args, "more") }},
	})
}

// What the model may give at once, after a yes, or not at all, whatever it is written like.
func TestWhatTheModelMayGive(t *testing.T) {
	t.Parallel()
	r := byModelRouter()
	for line, want := range map[string]struct {
		grant Grant
		clean string
	}{
		"/rename Shop front":                     {Free, "/rename Shop front"},
		"rename  Shop   front ":                  {Free, "/rename Shop front"},
		"/rename":                                {Unsorted, "/rename"},
		"/":                                      {Shows, "/help"},
		"/compact the schema":                    {Free, "/compact the schema"},
		"/mcp reconnect gh":                      {Free, "/mcp reconnect gh"},
		"/mcp enable gh":                         {WithYes, "/mcp enable gh"},
		"/mcp trust gh":                          {OnlyUser, "/mcp trust gh"},
		"/MCP TRUST gh":                          {OnlyUser, "/mcp TRUST gh"},
		"/mcp network gh":                        {OnlyUser, "/mcp network gh"},
		"/mcp frobnicate":                        {Unsorted, "/mcp frobnicate"},
		"/model":                                 {Shows, "/model"},
		"/model cheap":                           {Free, "/model cheap"},
		"/model half":                            {WithYes, "/model half"},
		"/model uncached":                        {WithYes, "/model uncached"},
		"/bashes bg_1":                           {Shows, "/bashes bg_1"},
		"/bashes stop bg_1":                      {OtherTool, "/bashes stop bg_1"},
		"/model middle high":                     {Free, "/model middle high"},
		"/model dear":                            {WithYes, "/model dear"},
		"/model unknown":                         {WithYes, "/model unknown"},
		"/model elsewhere":                       {OnlyUser, "/model elsewhere"},
		"/limits cost=1":                         {Free, "/limits cost=1"},
		"/limits more":                           {WithYes, "/limits more"},
		"/config":                                {Shows, "/config"},
		"/config bell=off":                       {Free, "/config bell=off"},
		"/config Bell = off":                     {Free, "/config Bell = off"},
		"/config bell=loud":                      {Free, "/config bell=loud"},
		"/config desktop=on":                     {WithYes, "/config desktop=on"},
		"/config default_mode=bypassPermissions": {OnlyUser, "/config default_mode=bypassPermissions"},
		"/config Mode at the start=on":           {OnlyUser, "/config Mode at the start=on"},
		"/config providers.x=on":                 {Unsorted, "/config providers.x=on"},
		"/permissions":                           {Shows, "/permissions"},
		"/permission cycle":                      {OnlyUser, "/permissions cycle"},
		"/clear":                                 {OnlyUser, "/clear"},
		"/rewind 2":                              {OnlyUser, "/rewind 2"},
		"/resume search shop":                    {Shows, "/resume search shop"},
		"/resume Delete 1a2b":                    {OnlyUser, "/resume Delete 1a2b"},
		"/resume 1a2b":                           {WithYes, "/resume 1a2b"},
		"/worktrees apply x":                     {WithYes, "/worktrees apply x"},
		"/worktrees REMOVE x":                    {OnlyUser, "/worktrees REMOVE x"},
		"/memory add never test":                 {WithYes, "/memory add never test"},
		"/memory clear":                          {OnlyUser, "/memory clear"},
		"/memory connect https://a.example":      {OnlyUser, "/memory connect https://a.example"},
		"/provider":                              {OnlyUser, "/provider"},
		"/setup":                                 {OnlyUser, "/setup"},
		"/agents trust":                          {OnlyUser, "/agents trust"},
		"/agent create x":                        {OnlyUser, "/agents create x"},
		"/rc":                                    {WithYes, "/remote-control"},
		"/remote-control off":                    {WithYes, "/remote-control off"},
		"/exit":                                  {WithYes, "/quit"},
		"/goal stop":                             {Free, "/goal stop"},
		"/goal all tests pass":                   {OtherTool, "/goal all tests pass"},
		"/loop stop":                             {Free, "/loop stop"},
		"/loop 1m /permissions cycle":            {OtherTool, "/loop 1m /permissions cycle"},
		"/swarm stop":                            {Free, "/swarm stop"},
		"/swarm pause the billing":               {OtherTool, "/swarm pause the billing"},
		"/teamwork board tw-1":                   {OtherTool, "/teamwork board tw-1"},
		"/teamwork pause tw-1":                   {Free, "/teamwork pause tw-1"},
		"/teamwork accept":                       {WithYes, "/teamwork accept"},
		"/nothing":                               {Unsorted, "/nothing"},
		"!rm -rf /":                              {Unsorted, "/!rm -rf /"},
		"/rename x\n/permissions cycle":          {Unsorted, ""},
		"/rename x\r/clear":                      {Unsorted, ""},
		"/rename \x1b[2K/clear":                  {Unsorted, ""},
		"/rename x\u202ereversed":                {Unsorted, ""},
		"/rename x\u2028/clear":                  {Unsorted, ""},
		"/mcp list\u00a0trust":                   {Unsorted, ""},
		"/rename " + strings.Repeat("x", 500):    {Unsorted, ""},
		"/rename " + string([]byte{0xff, 0xfe, 'x'}): {Unsorted, ""},
	} {
		clean, rule := r.RuleFor(t.Context(), line)
		if rule.Grant != want.grant || clean != want.clean {
			t.Errorf("%q is %q with grant %d, want %q with %d", line, clean, rule.Grant, want.clean, want.grant)
		}
		if rule.Grant < Free && rule.Why == "" {
			t.Errorf("%q is held back without a word why", line)
		}
	}
}

// Each word that a command says it takes is in a group, so that a new one has to choose.
func TestEveryWordOfACommandIsSorted(t *testing.T) {
	t.Parallel()
	r := byModelRouter()
	word := regexp.MustCompile(`^[a-z]+$`)
	ofTheUser := []string{"id", "entity", "query", "url", "name", "key"} // what stands for something of theirs
	for name, entry := range r.commands {
		for hint := range strings.FieldsFuncSeq(entry.spec.ArgHint, func(c rune) bool { return strings.ContainsRune("[]|", c) }) {
			verb, _, _ := strings.Cut(strings.TrimSpace(hint), " ")
			if !word.MatchString(verb) || slices.Contains(ofTheUser, verb) {
				continue
			}
			if _, rule := r.RuleFor(t.Context(), "/"+name+" "+verb); rule.Grant == Unsorted {
				t.Errorf("/%s %s is in no group: %s", name, verb, rule.Why)
			}
		}
	}
}
