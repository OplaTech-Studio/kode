package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func main() {
	if len(os.Args) > 1 {
		runHelper(os.Args[1], os.Args[2:])
	}
	// First, before anything reads the environment, starts a goroutine or
	// touches the terminal: this may re-execute kode.
	secretEnv := scrubSecretEnv()
	os.Exit(runCLI(os.Args[1:], secretEnv, os.Stdin, os.Stdout, os.Stderr))
}

// runHelper ends the process when kode was started as one of its own helpers.
func runHelper(name string, args []string) {
	code, err := 0, error(nil)
	switch {
	case name == sandbox.HelperSubcommand:
		code, err = sandbox.RunHelper(args)
	case name == codeindex.OutlineSubcommand && len(args) == 1:
		err = codeindex.RunOutlineHelper(context.Background(), args[0], os.Stdin, os.Stdout)
	default:
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "kode: %s\n", termSafe(err.Error()))
		code = max(code, 1)
	}
	os.Exit(code)
}

func runCLI(args []string, secretEnv *config.SecretEnvStatus, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, isFleet, err := parseFleetCommand(args)
	if !isFleet {
		opts, opts.Web.given, err = parseWebCommand(args)
	}
	if !isFleet && !opts.Web.given {
		opts, err = parseFlags(args)
	}
	if len(args) == 0 && opensAgents(stdin, stdout) {
		opts.Fleet.command, isFleet = "agents", true
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "kode: %s\n", termSafe(scrubSecretsOnly(err.Error())))
		return 2
	}
	opts.SecretEnv = secretEnv

	run := runApp
	switch {
	case isFleet || opts.Fleet.start:
		run = runFleet
	case opts.Web.given:
		run = runWeb
	}
	if opts.PrintPrompt != "" || opts.ShowVersion || isFleet || opts.Fleet.start || opts.Web.given {
		ctx, stop := signal.NotifyContext(context.Background(), append([]os.Signal{os.Interrupt}, endSignals...)...)
		defer stop()

		if err := run(ctx, opts, stdin, stdout, stderr); err != nil {
			if opts.PrintPrompt != "" && errors.Is(err, context.Canceled) {
				err = errors.New("stopped before the answer was complete")
			}
			what := ui.FormatError(err.Error())
			if opts.PrintPrompt != "" {
				what = withoutInputBox.Replace(what)
			}
			_, _ = fmt.Fprintf(stderr, "kode: %s\n", termSafe(scrubSecretsOnly(what)))
			if hint := modelErrorHint(err); hint != "" {
				_, _ = fmt.Fprintf(stderr, "kode: %s\n", termSafe(scrubSecretsOnly(withoutInputBox.Replace(hint))))
			}
			return 1
		}
		return 0
	}

	ctx, stopTerm := signal.NotifyContext(context.Background(), endSignals...)
	defer stopTerm()

	sigIntCh := make(chan os.Signal, 1)
	signal.Notify(sigIntCh, os.Interrupt)
	defer signal.Stop(sigIntCh)
	opts.InterruptCh = sigIntCh
	opts.Interrupt = func() {
		select {
		case sigIntCh <- os.Interrupt:
		default: // one waits already
		}
	}
	opts.DialogQuiet = dialogQuiet

	opts.after = &afterwards{}
	stdin = ui.NewInput(stdin) // the list of sessions may follow
	if err = runApp(ctx, opts, stdin, stdout, stderr); err == nil {
		err = goAfterwards(ctx, opts, stdin, stdout)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kode: %s\n", termSafe(scrubSecretsOnly(err.Error())))
		return 1
	}
	return 0
}

// dialogQuiet is long enough to notice a dialog, and short enough not to wait for
// it.
const dialogQuiet = 500 * time.Millisecond

// endSignals end kode the way Ctrl+D does: the session is saved and the
// terminal put back. SIGHUP comes when the terminal itself goes away.
var endSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP}

// allowedToolsNotice is printed once on stderr when --allowed-tools is passed.
const allowedToolsNotice = "kode: --allowed-tools limits the tools offered to the model here (use --tools instead); in a later version it will approve tools without asking, as in Claude Code"

func printUsage(w io.Writer) {
	_, _ = io.WriteString(w, "Usage: kode [init] [flags] [prompt]\n       kode agents | attach | logs | stop | respawn | rm | web\n\n"+
		"kode starts an interactive session; a prompt given as an argument is sent as\n"+
		"its first message. First-time setup runs automatically if not configured yet;\n"+
		"run `kode init` (or `/setup` inside a session) to reconfigure. kode -p <prompt>\n"+
		"answers once and exits.\n\nFlags:\n"+
		"  -p, --print <prompt>          Answer one prompt without a session and exit\n"+
		"      --output-format <format>  Format -p output as text (default), json or stream-json\n"+
		"      --json-schema <schema>    Make the -p answer one line of JSON that matches this\n"+
		"                                JSON Schema; exit 1 when it still does not after one\n"+
		"                                correction\n"+
		"      --image <file>            Attach a PNG, JPEG, GIF or WebP image to the -p prompt;\n"+
		"                                repeatable, needs a model with vision: true\n"+
		"  -c, --continue                Go on with the latest session here (--resume latest)\n"+
		"      --resume [id|name|latest] Resume a session of this directory; alone, choose one\n"+
		"      --model <name>            Override the main model for this session\n"+
		"      --cwd <dir>               Override the working directory\n"+
		"      --add-dir <dir>           Work in this directory too; repeatable\n"+
		"      --permission-mode <mode>  Start in default, acceptEdits, auto, plan or\n"+
		"                                bypassPermissions mode\n"+
		"      --dangerously-skip-permissions\n"+
		"                                The same as --permission-mode bypassPermissions: run\n"+
		"                                everything with all your rights and ask nobody. Only\n"+
		"                                your deny and ask rules still hold\n"+
		"      --allow <prefix>          Allow commands starting with prefix without asking,\n"+
		"                                e.g. --allow \"go test\"; repeatable, never saved. Each\n"+
		"                                part of a && b is judged by itself; reading needs none\n"+
		"      --tools <names>           Offer the model only these tools, comma-separated:\n"+
		"                                tools (also Claude Code names like Read, Edit, Bash),\n"+
		"                                packs (core, web, browser, terminal, debug, artifacts,\n"+
		"                                desktop), mcp, mcp__<server> or a prefix like \"bash*\"\n"+
		"      --disallowed-tools <names> Take these tools away, named the same way\n"+
		"      --system-prompt <text>    Replace kode's own instructions to the model; rule\n"+
		"                                files, memory and skills still follow\n"+
		"      --append-system-prompt <text> Add text after those instructions (not for sub-agents)\n"+
		"      --pin-memory              With -p, let the model pin facts to MEMORY.md, which every\n"+
		"                                later session in the project starts with\n"+
		"      --max-steps <n>           Cap the steps of one turn (default 1000)\n"+
		"      --max-budget-usd <amount> Stop once this run has cost so much; needs pricing\n"+
		"                                for every chat model, and the last request may go over\n"+
		"      --version                 Print the kode version and exit\n"+
		"\nBackground sessions go on without a terminal; those in a git repository work in\n"+
		"a worktree of their own:\n"+
		"  kode agents [--cwd <dir>]     See, start, answer and open them (← ← in a session\n"+
		"                                and /bg move that session there)\n"+
		"  kode agents --json [--all]    Print those that work or wait, or all of them\n"+
		"  kode --bg \"<prompt>\"         Start one; also takes --name, --max-input-tokens,\n"+
		"                                --max-output-tokens and --max-time\n"+
		"  kode attach|logs|stop|respawn|rm <id or name>\n"+
		"                                Open one, read it, end its process, start that again,\n"+
		"                                take it off the list (its conversation stays).\n"+
		"                                kode attach alone opens the one of this folder, or the\n"+
		"                                list when there are more\n"+
		"  kode web                      Go on with them from the phone or any browser\n"+
		"                                (kode web --help)\n"+
		"\nWith -p nobody can answer approval prompts: each action that needs one is\n"+
		"denied and reported on stderr. Use --allow or --permission-mode to permit it.\n"+
		"Text piped or redirected into kode -p is attached to the prompt as data, up to\n"+
		"256 KiB: git diff | kode -p \"review this\". An open pipe that stays silent for\n"+
		"3 seconds is ignored; end the command with - to wait for slow input instead, and\n"+
		"give kode < /dev/null in a loop that reads its own list from stdin. kode -p -\n"+
		"takes the prompt itself from stdin.\n"+
		"A -p prompt starting with ! goes to the model as text; bash mode (! on an\n"+
		"empty input) is for interactive sessions only.\n"+
		"\nExit codes:\n"+
		"  0  Completed normally\n"+
		"  1  Runtime, model or incomplete -p turn error\n"+
		"  2  Invalid command-line flags\n")
}

// allowList collects repeated --allow values, normalizing inner whitespace.
type allowList []string

func (l *allowList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(*l, ", ")
}

func (l *allowList) Set(v string) error {
	prefix := strings.Join(strings.Fields(v), " ")
	if prefix == "" {
		return errors.New("--allow needs a command prefix")
	}
	*l = append(*l, prefix)
	return nil
}

// toolList collects the names of --tools, --allowed-tools and --disallowed-tools.
type toolList []string

func (l *toolList) String() string {
	return (*allowList)(l).String()
}

func (l *toolList) Set(v string) error {
	names, err := tools.ParseToolNames(v)
	*l = append(*l, names...)
	return err
}

// applyToolFlags validates --tools against deprecated --allowed-tools and
// stores the chosen list on opts.
func applyToolFlags(opts *cliOptions, toolsFlag, allowedFlag []string) error {
	if len(toolsFlag) > 0 && len(allowedFlag) > 0 {
		return errors.New("use either --tools or --allowed-tools, not both")
	}
	if len(allowedFlag) > 0 {
		opts.AllowedTools = allowedFlag
		opts.AllowedToolsDeprecated = true
		return nil
	}
	opts.AllowedTools = toolsFlag
	return nil
}

// textFlag sets dst to the value of a flag that makes no sense empty, as when
// a script passes a variable it never set.
func textFlag(dst *string) func(string) error {
	return func(v string) error {
		if *dst = strings.TrimSpace(v); *dst == "" {
			return errors.New("must not be empty")
		}
		return nil
	}
}

func parseFlags(args []string) (cliOptions, error) {
	var opts cliOptions
	if len(args) > 0 && args[0] == "init" {
		opts.RunInit = true
		args = args[1:]
	}

	fs := flag.NewFlagSet("kode", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&opts.PrintPrompt, "p", "", "execute a one-shot non-interactive prompt and exit")
	fs.StringVar(&opts.PrintPrompt, "print", "", "execute a one-shot non-interactive prompt and exit")
	fs.StringVar(&opts.OutputFormat, "output-format", "", "output format for -p: text, json or stream-json")
	fs.Func("image", "attach an image file to the -p prompt (repeatable)", func(v string) error {
		opts.Images = append(opts.Images, v)
		return nil
	})
	fs.Func("json-schema", "make the -p answer JSON that matches this schema", func(v string) (err error) {
		opts.AnswerSchema, err = parseAnswerSchema(v)
		return err
	})
	fs.StringVar(&opts.ResumeSession, "resume", "", "resume a saved session for cwd")
	latest := func(string) error { opts.ResumeSession = "latest"; return nil }
	fs.BoolFunc("continue", "resume the latest session for cwd", latest)
	fs.BoolFunc("c", "resume the latest session for cwd", latest)
	addSessionFlags(fs, &opts)
	addBackgroundFlags(fs, &opts.Fleet)
	fs.Func("add-dir", "work in this directory too (repeatable)", func(v string) error {
		opts.AddDirs = append(opts.AddDirs, v)
		return nil
	})
	fs.BoolVar(&opts.ShowVersion, "version", false, "print kode version and exit")
	fs.Var((*allowList)(&opts.Allow), "allow", "allow commands starting with this prefix (repeatable)")
	var toolsFlag, allowedFlag toolList
	fs.Var(&toolsFlag, "tools", "offer only these tools or packs (repeatable)")
	fs.Var(&allowedFlag, "allowed-tools", "offer only these tools or packs (repeatable; use --tools)")
	fs.Var((*toolList)(&opts.DisallowedTools), "disallowed-tools", "take these tools or packs away (repeatable)")
	fs.Func("system-prompt", "replace kode's own instructions", textFlag(&opts.SystemPrompt))
	fs.Func("append-system-prompt", "add text after kode's own instructions", textFlag(&opts.AppendSystemPrompt))
	fs.Func("max-budget-usd", "stop model requests once this run has cost so much", func(v string) error {
		usd, err := strconv.ParseFloat(v, 64)
		if err != nil || !(usd > 0) || math.IsInf(usd, 0) {
			return errors.New("want an amount in US dollars above 0")
		}
		opts.MaxBudgetUSD = usd
		return nil
	})
	fs.BoolVar(&opts.PinMemory, "pin-memory", false, "with -p, let the model pin facts to MEMORY.md")
	fs.IntVar(&opts.MaxSteps, "max-steps", 0, "cap the steps of one turn (0 keeps the default)")
	args, promptLast := takeEarlyPrint(fs, normalizeResumeFlagArgs(args))
	if err := fs.Parse(args); err != nil {
		return cliOptions{}, flagError(fs, err)
	}
	words := fs.Args()
	if promptLast {
		var first string // stays empty without a prompt, which is refused below
		if len(words) > 0 {
			first, words = words[0], words[1:]
		}
		_ = fs.Set("p", first)
	}
	if opts.Fleet.start {
		toolsFlag, allowedFlag, opts.DisallowedTools = nil, nil, nil
		var err error
		if words, err = parseAroundPrompt(fs, args); err != nil {
			return cliOptions{}, err
		}
	}
	if err := applyToolFlags(&opts, toolsFlag, allowedFlag); err != nil {
		return cliOptions{}, err
	}
	if opts.MaxSteps < 0 {
		return cliOptions{}, fmt.Errorf("--max-steps %d: want 0 (default) or more", opts.MaxSteps)
	}
	if err := checkMode(opts.PermissionMode); err != nil {
		return cliOptions{}, err
	}
	if err := checkPrintPrompt(fs, opts.PrintPrompt, args); err != nil {
		return cliOptions{}, err
	}
	if opts.RunInit && opts.PrintPrompt != "" {
		return cliOptions{}, errors.New("kode init cannot be combined with -p/--print")
	}
	if len(opts.Images) > 0 && opts.PrintPrompt == "" {
		return cliOptions{}, errors.New("--image needs -p/--print; in a session, paste the image or its path")
	}
	if opts.PinMemory && opts.PrintPrompt == "" {
		return cliOptions{}, errors.New("--pin-memory needs -p/--print; in a session, kode asks you about each line")
	}
	if opts.AnswerSchema != nil && opts.PrintPrompt == "" {
		return cliOptions{}, errors.New("--json-schema needs -p/--print")
	}
	// A plain argument opens the session with it as the first message; after
	// -p the words that follow belong to the one-shot prompt.
	if opts.PrintPrompt != "" {
		opts.PrintPrompt, opts.ReadStdin = printPromptArg(opts.PrintPrompt, words)
	} else {
		opts.InitialPrompt = strings.Join(words, " ")
	}
	if err := opts.Fleet.check(opts, opts.PrintPrompt != ""); err != nil {
		return cliOptions{}, err
	}
	format, err := normalizeOutputFormat(opts.OutputFormat)
	if err != nil {
		return cliOptions{}, err
	}
	if opts.OutputFormat != "" && format != outputFormatText && strings.TrimSpace(opts.PrintPrompt) == "" {
		return cliOptions{}, errors.New("--output-format json and stream-json require -p/--print")
	}
	return opts, nil
}

// takeEarlyPrint takes a -p out of args that is followed by another flag and not
// by the prompt, as in kode -p --output-format json "...", where flag would take
// that flag for the prompt. The prompt then is what is left after all flags.
func takeEarlyPrint(fs *flag.FlagSet, args []string) (rest []string, taken bool) {
	i := slices.IndexFunc(args, func(a string) bool { return a == "-p" || a == "--print" || a == "--" })
	if i < 0 || i+1 >= len(args) || args[i] == "--" {
		return args, false
	}
	name, isFlag := strings.CutPrefix(args[i+1], "-")
	name, _, _ = strings.Cut(strings.TrimPrefix(name, "-"), "=")
	if !isFlag || fs.Lookup(name) == nil {
		return args, false
	}
	return slices.Concat(args[:i], args[i+1:]), true
}

var errNoPrintPrompt = errors.New("-p/--print needs a prompt; -p - reads it from standard input")

// flagError puts what package flag says about the command line into the words of kode.
func flagError(fs *flag.FlagSet, err error) error {
	dashed := func(name string) string {
		if len(name) == 1 {
			return "-" + name
		}
		return "--" + name
	}
	text := err.Error()
	if name, missing := strings.CutPrefix(text, "flag needs an argument: -"); missing {
		if name == "p" || name == "print" {
			return errNoPrintPrompt
		}
		return fmt.Errorf("%s needs a value; %s --help tells which", dashed(name), fs.Name())
	}
	if name, unknown := strings.CutPrefix(text, "flag provided but not defined: -"); unknown {
		names := []string{"help"}
		fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
		hint := fs.Name() + " --help lists them"
		if meant := config.Nearest(name, names); len(name) > 1 && meant != "" {
			hint = "did you mean " + dashed(meant) + "?"
		}
		return fmt.Errorf("there is no option %s; %s", dashed(name), hint)
	}
	if value, rest, wrong := strings.Cut(text, " for flag -"); wrong {
		name, why, _ := strings.Cut(rest, ": ")
		return fmt.Errorf("%s for %s: %s", value, dashed(name), strings.Replace(why, "parse error", "want a number", 1))
	}
	return err
}

// checkPrintPrompt refuses an empty -p, as from a variable a script never set:
// without a prompt kode would open a session and take what is piped to it for
// one message a line. It also refuses a flag among the words of the prompt,
// where it would be read to the model instead of applied.
func checkPrintPrompt(fs *flag.FlagSet, prompt string, args []string) error {
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "p" || f.Name == "print" })
	if !given {
		return nil
	}
	if strings.TrimSpace(prompt) == "" {
		return errNoPrintPrompt
	}
	if slices.Contains(args, "--") {
		return nil
	}
	for _, word := range fs.Args() {
		name, isFlag := strings.CutPrefix(word, "--")
		name, _, _ = strings.Cut(name, "=")
		if isFlag && fs.Lookup(name) != nil {
			return fmt.Errorf("--%s stands after the prompt, which would make it part of the prompt; put it before -p, or quote the prompt", name)
		}
	}
	return nil
}

// resumeByChoice is --resume without a session: the list of them opens, as with /resume,
// and where nobody can choose it is the latest one.
const resumeByChoice = "?"

// resumeUnasked is the session of --resume where nobody can choose one.
func (o cliOptions) resumeUnasked() string {
	if o.ResumeSession == resumeByChoice {
		return "latest"
	}
	return o.ResumeSession
}

func normalizeResumeFlagArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if arg == "--resume" || arg == "-resume" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				out = append(out, "--resume="+resumeByChoice)
				continue
			}
		}
		out = append(out, arg)
	}
	return out
}

func termSafe(s string) string {
	return ui.TermSafe(s)
}
