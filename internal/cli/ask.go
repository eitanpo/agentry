package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/eitanpo/agentry/internal/ask"
	"github.com/eitanpo/agentry/internal/jsonl"
	"github.com/eitanpo/agentry/internal/list"
	"github.com/eitanpo/agentry/internal/locate"
	"github.com/eitanpo/agentry/internal/model"
	"github.com/eitanpo/agentry/internal/parse"
	"github.com/eitanpo/agentry/internal/render"
	"github.com/eitanpo/agentry/internal/search"
	"github.com/eitanpo/agentry/internal/theme"
)

// sysexits codes only `ask` reaches: it is the one verb that talks to a
// service.
const (
	exUnavailable = 69 // the provider could not be reached
	exTempFail    = 75 // the provider stayed busy through every retry
	// exInterrupted is the shell's code for a process ended by SIGINT, 128+2,
	// kept although the run now ends itself so a caller's script reads it alike.
	exInterrupted = 130
)

// newAskProvider builds the provider a run sends through. Tests replace it with
// a replay, so a whole run is driven without a network.
var newAskProvider = func(key string) ask.Provider { return ask.NewClient(key) }

// stdoutIsTerminal decides whether the closing count and the nothing-found line
// print: a reader at a terminal is told, and a pipe gets only rows. Tests replace
// it, having no terminal to offer.
var stdoutIsTerminal = func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }

// stderrIsTerminal decides whether the progress line draws: it is for a reader
// watching, and a log file or pipe would only collect its redraws. Tests replace
// it, having no terminal to offer.
var stderrIsTerminal = func() bool { return term.IsTerminal(int(os.Stderr.Fd())) }

// askSessionFlags are the flags only `ask session` takes. Each is a usage error
// on another form, naming the form it belongs to, rather than silently ignored.
var askSessionFlags = []string{"window", "all-windows", "whole"}

func newAskCmd(noColor *bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ask [turn|session] <question> [session-id]",
		Short: "put a plain-words question to turns and say where it is yes (sends them to TypeSafe)",
		Long: "Put a plain-words question to a session's turns and say where the answer is yes.\n\n" +
			"With no unit, asks every turn of the session `view` would render, or the one whose\n" +
			"id you name, and prints the turns likely yes, most likely first. `ask turn` does\n" +
			"the same across the sessions the selectors choose. `ask session` answers yes or no\n" +
			"per session from windows of turns, stopping at the first yes, and ends by printing\n" +
			"the commands to go next. A first positional naming a unit is that unit; ask about\n" +
			"the word itself with `agentry ask -- turn`.\n\n" +
			"The question may be a question or a statement. It is sent inside a fixed frame\n" +
			"asking whether it is true of the turns shown. A returned number ranks turns; it\n" +
			"is not a frequency.\n\n" +
			"This is the one verb that sends session content off the machine: to TypeSafe,\n" +
			"whose Jev model answers, with the key read from " + ask.KeyVariable + ". A turn\n" +
			"goes alone, as its prompt, its reply, and each tool call's name and one-line\n" +
			"argument summary; --context adds the exchanges before it. The assistant's\n" +
			"reasoning is not sent unless you pass\n" +
			"--state all, which also sends every tool's output and subagent streams — file\n" +
			"contents and command output included.",
		Args:              cobra.RangeArgs(1, 3),
		ValidArgsFunction: completeAskArgs,
		Example: "  agentry ask \"the user corrected the assistant\"\n" +
			"  agentry ask \"the user corrected the assistant\" <uuid>\n" +
			"  agentry ask session \"the user corrected the assistant\" --since 30d\n" +
			"  agentry ask turn \"the user corrected the assistant\" --since 30d\n" +
			"  agentry ask \"what was the assistant mainly doing\" --choices edit,investigate,answer\n" +
			"  agentry ask session \"the session drifted from its first request\" --whole\n" +
			"  agentry ask turn \"the user corrected the assistant\" --all-projects --dry-run",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAsk(cmd, args, noColor)
		},
	}
	addFormatFlag(cmd)
	// The listing's selectors, from the table `search` registers them from, and
	// uncapped for search's reason: a cap on which sessions are asked hides
	// answers the question asked for.
	addSelectionFlags(cmd, "all")
	f := cmd.Flags()
	f.String("session", "", "only these sessions, by id or prefix (comma-separated)")
	f.String("choices", "", "pick one of these options (comma-separated) instead of answering yes or no")
	f.String("scale", "", "rate on these ordered levels (comma-separated, lowest first) instead of yes or no")
	f.String("state", string(ask.Calls), "what each turn sends: prose (prompt and reply), calls (adds each call's name and argument summary), all (adds reasoning, tool output and subagent streams — file contents and command output included)")
	_ = cmd.RegisterFlagCompletionFunc("state", fixedComp(ask.Tiers))
	f.Int("context", 0, "exchanges before each turn sent with it, for a prompt that needs the reply before it; not on ask session, whose windows hold them")
	f.Int("window", 8, "ask session: turns per window, each starting N/2 turns after the last")
	f.Bool("all-windows", false, "ask session: ask every window rather than stopping at the first yes")
	f.Bool("whole", false, "ask session: send each session as one request, for a question about the run as a whole")
	f.Float64("min", 0.5, "the probability from which an answer counts as yes")
	f.Bool("all", false, "print every turn with its answer, not only the likely yes")
	f.String("provider-model", ask.DefaultModel, "the model that answers, pinned rather than following jev-latest")
	f.Int("jobs", 4, "requests in flight at once, and sessions held in memory at once")
	f.Bool("dry-run", false, "print what would be asked and its estimated cost, and send nothing")
	f.Bool("no-cache", false, "ask again rather than reuse cached answers")
	return cmd
}

// askForm is which question the invocation asks: of one session's turns, of
// the turns across sessions, or of sessions.
type askForm string

const (
	formOne     askForm = "one"
	formTurn    askForm = "turn"
	formSession askForm = "session"
)

// askArgs is what the positionals said.
type askArgs struct {
	noun     string
	question string
	id       string
}

// parseAskArgs splits the positionals by `search`'s rule: a first positional
// naming a unit is the unit, unless it sits behind `--`.
func parseAskArgs(cmd *cobra.Command, args []string) (askArgs, error) {
	literalFirst := cmd.ArgsLenAtDash() == 0
	var out askArgs
	if noun, named := searchNouns[args[0]]; named && !literalFirst {
		if len(args) < 2 {
			return askArgs{}, usageErr("agentry ask %s: no question given — write `agentry ask %s \"<question>\"`, or `agentry ask -- %s` to ask about that word", args[0], args[0], args[0])
		}
		out = askArgs{noun: noun, question: args[1]}
		if len(args) == 3 {
			out.id = args[2]
		}
	} else {
		if len(args) == 3 {
			return askArgs{}, usageErr("agentry ask takes a question and at most one session id; %q is a third", args[2])
		}
		out = askArgs{question: args[0]}
		if len(args) == 2 {
			out.id = args[1]
		}
	}
	if strings.TrimSpace(out.question) == "" {
		return askArgs{}, usageErr("the question is empty")
	}
	return out, nil
}

// askOptions is everything a run reads off its flags, validated before any
// session is read or any request sent.
type askOptions struct {
	form        askForm
	args        askArgs
	question    ask.Question
	tier        ask.Tier
	context     int
	window      int
	allWindows  bool
	whole       bool
	min         float64
	minChanged  bool
	all         bool
	model       string
	jobs        int
	dryRun      bool
	noCache     bool
	format      string
	sessionIDs  []string
	stopAtFirst bool
}

func parseAskOptions(cmd *cobra.Command, args []string) (askOptions, error) {
	var o askOptions
	var err error
	if o.format, err = parseFormat(cmd); err != nil {
		return o, err
	}
	if o.args, err = parseAskArgs(cmd, args); err != nil {
		return o, err
	}
	switch {
	case o.args.noun == "session":
		o.form = formSession
	case o.args.noun == "turn" && o.args.id == "":
		o.form = formTurn
	default:
		// `ask turn` with an id asks that one session's turns, which is the bare
		// form; `ask session` with an id answers for that session alone.
		o.form = formOne
	}

	flags := cmd.Flags()
	if o.form != formSession {
		for _, name := range askSessionFlags {
			if flags.Changed(name) {
				return o, usageErr("--%s belongs to `agentry ask session`, which reads sessions in windows", name)
			}
		}
	}
	if o.form == formSession && flags.Changed("context") {
		return o, usageErr("--context does not apply to `agentry ask session`: its windows already hold the turns before")
	}

	choices, _ := flags.GetString("choices")
	scale, _ := flags.GetString("scale")
	o.question = ask.Question{Kind: ask.YesNo, Text: strings.TrimSpace(o.args.question)}
	switch {
	case flags.Changed("choices") && flags.Changed("scale"):
		return o, usageErr("--choices and --scale cannot be combined: one picks an option, the other rates on levels")
	case flags.Changed("choices"):
		opts, err := askOptionList("choices", choices, 255)
		if err != nil {
			return o, err
		}
		o.question.Kind, o.question.Options = ask.Choice, opts
	case flags.Changed("scale"):
		opts, err := askOptionList("scale", scale, 10)
		if err != nil {
			return o, err
		}
		o.question.Kind, o.question.Options = ask.Scale, opts
	}

	state, _ := flags.GetString("state")
	if err := oneOf(state, ask.Tiers); err != nil {
		return o, usageErr("--state: %v", err)
	}
	o.tier = ask.Tier(state)
	o.context, _ = flags.GetInt("context")
	if err := askContextValue(o.context); err != nil {
		return o, usageErr("--context: %v", err)
	}
	o.window, _ = flags.GetInt("window")
	if err := askWindowValue(o.window); err != nil {
		return o, usageErr("--window: %v", err)
	}
	o.allWindows, _ = flags.GetBool("all-windows")
	o.whole, _ = flags.GetBool("whole")
	if o.whole && (o.allWindows || flags.Changed("window")) {
		return o, usageErr("--whole sends each session as one request, so --window and --all-windows have no windows to act on")
	}
	if o.form == formSession && o.question.Kind != ask.YesNo && !o.whole {
		return o, usageErr("`agentry ask session` answers yes or no from windows; pass --whole to put a choice or a scale to each session, or use `agentry ask turn`")
	}
	o.stopAtFirst = o.form == formSession && !o.allWindows && !o.whole
	o.min, _ = flags.GetFloat64("min")
	if err := askMinValue(o.min); err != nil {
		return o, usageErr("--min: %v", err)
	}
	o.minChanged = flags.Changed("min")
	if o.form == formSession && flags.Changed("all") {
		return o, usageErr("--all prints every turn; `agentry ask session` already prints every session")
	}
	o.all, _ = flags.GetBool("all")
	o.model, _ = flags.GetString("provider-model")
	if strings.TrimSpace(o.model) == "" {
		return o, usageErr("--provider-model is empty")
	}
	o.jobs, _ = flags.GetInt("jobs")
	if err := askJobsValue(o.jobs); err != nil {
		return o, usageErr("--jobs: %v", err)
	}
	o.dryRun, _ = flags.GetBool("dry-run")
	o.noCache, _ = flags.GetBool("no-cache")
	if o.dryRun && machineFormat(o.format) {
		return o, usageErr("--dry-run prints an estimate to read and cannot be combined with --format %s", o.format)
	}

	if o.args.id != "" && flags.Changed("from") {
		return o, usageErr("--from cannot be combined with a session id: %q already names the session to ask", o.args.id)
	}
	if raw, _ := flags.GetString("session"); flags.Changed("session") {
		if o.form == formOne {
			return o, usageErr("--session narrows `agentry ask turn` and `agentry ask session`; to ask one session, name its id after the question")
		}
		if o.args.id != "" {
			return o, usageErr("--session cannot be combined with a session id: %q already names the session to ask", o.args.id)
		}
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				o.sessionIDs = append(o.sessionIDs, id)
			}
		}
		if len(o.sessionIDs) == 0 {
			return o, usageErr("--session names no session")
		}
		if names := selectionFlagsPassed(cmd); len(names) > 0 {
			return o, usageErr("--session names the sessions to ask, so --%s has nothing left to choose among", names[0])
		}
	}
	return o, nil
}

// selectionFlagsPassed lists the listing selectors the caller passed, read off
// the same registration the verb used so a selector added there is covered here.
func selectionFlagsPassed(cmd *cobra.Command) []string {
	probe := &cobra.Command{}
	addSelectionFlags(probe, "all")
	var names []string
	probe.Flags().VisitAll(func(f *pflag.Flag) {
		if cmd.Flags().Changed(f.Name) {
			names = append(names, f.Name)
		}
	})
	return names
}

// askOptionList reads --choices or --scale: at least two options, none empty
// and none repeated, at most the provider's own cap for that type.
func askOptionList(flag, raw string, most int) ([]string, error) {
	var opts []string
	for _, o := range strings.Split(raw, ",") {
		o = strings.TrimSpace(o)
		if o == "" {
			return nil, usageErr("--%s: an option is empty in %q", flag, raw)
		}
		if slices.Contains(opts, o) {
			return nil, usageErr("--%s: %q is listed twice", flag, o)
		}
		opts = append(opts, o)
	}
	if len(opts) < 2 {
		return nil, usageErr("--%s needs at least two options, comma-separated", flag)
	}
	if len(opts) > most {
		return nil, usageErr("--%s takes at most %d options; %d given", flag, most, len(opts))
	}
	return opts, nil
}

// The checks below are shared by the flags and by the settings file, so a
// value means one thing wherever it is written. They name no flag: the caller
// of each puts the flag or the key back.
func askContextValue(n int) error {
	if n < 0 {
		return fmt.Errorf("%d is negative; pass 0 to send each turn alone", n)
	}
	return nil
}

func askWindowValue(n int) error {
	if n < 2 {
		return fmt.Errorf("%d is under 2; a window of one turn cannot overlap the next", n)
	}
	return nil
}

func askJobsValue(n int) error {
	if n < 1 {
		return fmt.Errorf("%d is under 1; at least one request has to be in flight", n)
	}
	return nil
}

func askMinValue(p float64) error {
	if p < 0 || p > 1 {
		return fmt.Errorf("%g is not a probability between 0 and 1", p)
	}
	return nil
}

func intCheck(check func(int) error) func(string) error {
	return func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%q is not a whole number", v)
		}
		return check(n)
	}
}

func probabilityCheck(v string) error {
	p, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fmt.Errorf("%q is not a number", v)
	}
	return askMinValue(p)
}

func nonEmptyCheck(v string) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("the value is empty")
	}
	return nil
}

// askTarget is one session a run asks: where its log is and its row.
type askTarget struct {
	path  string
	match search.Match
}

// askTargets resolves the sessions a run asks, by the same rules `search` uses.
func askTargets(cmd *cobra.Command, o askOptions) ([]askTarget, bool, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, false, noInputErr(err)
	}
	resolveErr := func(err error) error {
		var amb *locate.AmbiguousIDError
		if errors.As(err, &amb) {
			return usageErr("%v:\n  %s", amb, strings.Join(amb.IDs, "\n  "))
		}
		return noInputErr(err)
	}
	one := func(path string) ([]askTarget, error) {
		sum, err := parse.Summarize(path)
		if err != nil {
			return nil, noInputErr(err)
		}
		return []askTarget{{path: path, match: summaryMatch(sum, "")}}, nil
	}
	switch {
	case o.args.id != "":
		path, err := locate.Session(cwd, o.args.id)
		if err != nil {
			return nil, false, resolveErr(err)
		}
		t, err := one(path)
		return t, false, err
	case o.form == formOne:
		from, err := parseFrom(cmd)
		if err != nil {
			return nil, false, err
		}
		path, err := mostRecent(cmd, cwd, from)
		if err != nil {
			return nil, false, resolveErr(err)
		}
		t, err := one(path)
		return t, false, err
	case len(o.sessionIDs) > 0:
		var sums []model.Summary
		paths := map[string]string{}
		for _, id := range o.sessionIDs {
			path, err := locate.Session(cwd, id)
			if err != nil {
				return nil, false, resolveErr(err)
			}
			sum, err := parse.Summarize(path)
			if err != nil {
				return nil, false, noInputErr(err)
			}
			sums = append(sums, sum)
			paths[sum.ID] = path
		}
		labels, keepTail := list.RowLabels(sums, scopeWorktrees(cmd))
		out := make([]askTarget, 0, len(sums))
		for _, s := range sums {
			out = append(out, askTarget{path: paths[s.ID], match: summaryMatch(s, labels[s.Cwd])})
		}
		return out, keepTail, nil
	}
	sel, err := selectSessions(cmd)
	if err != nil {
		return nil, false, err
	}
	out := make([]askTarget, 0, len(sel.sessions))
	for _, s := range sel.sessions {
		if path, ok := sel.paths[s.ID]; ok {
			out = append(out, askTarget{path: path, match: summaryMatch(s, sel.labels[s.Cwd])})
		}
	}
	return out, sel.labelKeepsTail, nil
}

func summaryMatch(s model.Summary, label string) search.Match {
	return search.Match{Session: s.ID, Activity: list.Activity(s.Start, s.End), Project: label, Title: s.Title, Turns: s.NumTurns}
}

// unitResult is one unit and what became of it. A unit absent from a session's
// results was never asked: an earlier window said yes, or the run stopped. Its
// unit carries no state, which the engine lets go once a request is answered.
type unitResult struct {
	unit    ask.Unit
	resp    *ask.Response
	refused bool
	cached  bool
}

func fromEngine(r ask.Result) unitResult {
	return unitResult{unit: r.Unit, resp: r.Resp, refused: r.Refused, cached: r.Cached}
}

// sessionResult is one session at the end of the run, its results in turn
// order. reached is false for a session the run stopped before reading.
type sessionResult struct {
	target    askTarget
	reached   bool
	unitCount int
	results   []unitResult
	loadErr   error
}

// isYes is whether an answer is the one the caller is looking for. A yes-or-no
// answer is yes from --min; a choice or a scale has no yes, so every answer
// counts unless --min was passed, which then cuts on the chosen option.
func (o askOptions) isYes(a ask.Answer) bool {
	if a.Kind == ask.YesNo || o.minChanged {
		return a.Rank() >= o.min
	}
	return true
}

// units builds a session's units for the run's form.
func (o askOptions) units(s *model.Session) []ask.Unit {
	switch {
	case o.form != formSession:
		return ask.TurnUnits(s, o.tier, o.context)
	case o.whole:
		return ask.WholeUnit(s, o.tier)
	}
	return ask.WindowUnits(s, o.tier, o.window)
}

func runAsk(cmd *cobra.Command, args []string, noColor *bool) error {
	started := time.Now()
	o, err := parseAskOptions(cmd, args)
	if err != nil {
		return err
	}
	// The key is checked before any session is read, so a run that cannot send
	// says so at once rather than after a sweep.
	key := os.Getenv(ask.KeyVariable)
	if !o.dryRun && key == "" {
		return &exitError{code: exConfig, err: fmt.Errorf("%s is not set: `agentry ask` sends turns to TypeSafe and needs your key there (or pass --dry-run to see what it would send)", ask.KeyVariable)}
	}
	targets, keepTail, err := askTargets(cmd, o)
	if err != nil {
		return err
	}

	// An interrupt cancels the run rather than killing the process, so the
	// answers already paid for still print and the run is still recorded.
	signals, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	sources := make([]ask.Source, len(targets))
	for i, t := range targets {
		sources[i] = ask.Source{Load: func() ([]ask.Unit, error) {
			sess, err := parse.Load(t.path)
			if err != nil {
				return nil, err
			}
			return o.units(sess), nil
		}}
	}
	sessions := make([]sessionResult, len(targets))
	var cache *ask.Cache
	if c, err := ask.OpenCache(); err == nil {
		cache = &c
	}
	var dry dryRunCounts
	// The progress line's own colour test, the one terminal() makes for stdout,
	// since it is drawn on stderr, which may be a terminal when stdout is not.
	progressOn := !o.dryRun && stderrIsTerminal()
	progress := newAskProgress(cmd.ErrOrStderr(), progressOn, progressOn && !*noColor && os.Getenv("NO_COLOR") == "", len(targets))
	stream := newAnswerStream(cmd.OutOrStdout(), o)

	opts := ask.RunOptions{
		Model: o.model, Question: o.question, Jobs: o.jobs,
		StopAtFirst: o.stopAtFirst, IsYes: o.isYes, Cache: cache, NoCache: o.noCache,
		OnAnswer: func(r ask.Result) {
			if stream.enc != nil {
				// A record on a terminal stdout would land after the line's text.
				progress.clear()
				stream.answer(fromEngine(r))
				progress.draw(true)
			}
			progress.answered()
		},
		OnSession: func(d ask.SessionDone) {
			s := sessionResult{target: targets[d.Source], reached: d.Reached, unitCount: len(d.Units), loadErr: d.LoadErr}
			for _, r := range d.Results {
				s.results = append(s.results, fromEngine(r))
			}
			sessions[d.Source] = s
			if o.dryRun {
				if !d.Reached {
					dry.unreached++
				}
				dry.add(o, cache, d.Units)
			}
			progress.sessionDone()
		},
	}
	if !o.dryRun {
		opts.Provider = newAskProvider(key)
	}
	counts, fatal := ask.Run(signals, sources, opts)
	progress.clear()

	exit := 0
	switch {
	case stream.err != nil:
		err = stream.err
	case o.dryRun:
		err = writeDryRun(cmd.OutOrStdout(), o, dry, len(targets))
	default:
		err = writeAnswers(cmd, o, sessions, *noColor, keepTail)
	}
	if err != nil {
		return &exitError{code: 1, err: err}
	}

	var refusals []unitResult
	for _, s := range sessions {
		for _, res := range s.results {
			if res.refused {
				refusals = append(refusals, res)
			}
		}
	}
	var runErr error
	switch {
	case signals.Err() != nil && o.dryRun:
		runErr = &exitError{code: exInterrupted, err: errors.New("interrupted — the estimate above covers only the sessions read before it")}
	case signals.Err() != nil:
		runErr = &exitError{code: exInterrupted, err: errors.New("interrupted — the answers that finished are above, and cached, so a re-run asks only the rest")}
	case fatal != nil:
		runErr = askFailure(fatal)
	case len(refusals) > 0:
		runErr = &exitError{code: 1, err: refusalReport(o, refusals)}
	}
	var ee *exitError
	if errors.As(runErr, &ee) {
		exit = ee.code
	}
	recordAskRun(cmd, o, started, exit, len(targets), sessions, dry, counts)
	return runErr
}

// askFailure maps a run-stopping failure to its exit.
func askFailure(err error) error {
	switch {
	case errors.Is(err, ask.ErrUnauthorized):
		return &exitError{code: exConfig, err: err}
	case errors.Is(err, ask.ErrBusy):
		return &exitError{code: exTempFail, err: fmt.Errorf("%v — the answers that finished are above", err)}
	case errors.Is(err, ask.ErrUnavailable):
		return &exitError{code: exUnavailable, err: err}
	}
	return &exitError{code: 1, err: err}
}

// refusalReport lists every refused request at the end of the run, because a
// refusal scrolled past reads as a no.
func refusalReport(o askOptions, refusals []unitResult) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s refused by TypeSafe as over its size ceiling:", plural(len(refusals), "request"))
	for _, r := range refusals {
		fmt.Fprintf(&b, "\n  %s  %s", r.unit.Session, r.unit.Span())
	}
	switch {
	case o.form == formSession && o.whole:
		b.WriteString("\nask in windows instead: drop --whole")
	case o.form == formSession:
		b.WriteString("\nask again with a smaller --window")
	default:
		var smaller []string
		if o.context > 0 {
			smaller = append(smaller, "a smaller --context")
		}
		if o.tier != ask.Prose {
			smaller = append(smaller, "--state prose")
		}
		if len(smaller) > 0 {
			b.WriteString("\nask again with " + strings.Join(smaller, ", or "))
		}
	}
	return errors.New(b.String())
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// writeAnswers writes the run's answers in the format asked for.
func writeAnswers(cmd *cobra.Command, o askOptions, sessions []sessionResult, noColor, keepTail bool) error {
	out := cmd.OutOrStdout()
	if o.format == "jsonl" {
		return nil // written as each answer arrived, by answerStream
	}
	if o.format == "json" {
		records := []ask.Record{}
		for _, s := range sessions {
			for _, res := range s.results {
				records = append(records, answerRecord(o, res))
			}
		}
		b, err := json.MarshalIndent(records, "", "  ")
		if err != nil {
			return err
		}
		_, err = out.Write(append(b, '\n'))
		return err
	}
	color, width := terminal(noColor)
	if o.form == formSession {
		return writeSessionAnswers(out, o, sessions, color, width, keepTail)
	}
	return writeTurnAnswers(out, o, sessions, color, width, keepTail)
}

// answerStream writes --format jsonl's records as their answers arrive, in the
// order answered; every other format collects and writes at the end. Its first
// write error is kept and stops further writes, since a reader that went away
// will not come back for the next record.
type answerStream struct {
	enc *jsonl.Encoder
	o   askOptions
	err error
}

func newAnswerStream(w io.Writer, o askOptions) *answerStream {
	s := &answerStream{o: o}
	if o.format == "jsonl" {
		s.enc = jsonl.New(w)
	}
	return s
}

func (s *answerStream) answer(res unitResult) {
	if s.enc == nil || s.err != nil {
		return
	}
	rec := answerRecord(s.o, res)
	s.err = s.enc.Emit("answer", rec.Session, time.Time{}, rec)
}

// askProgress is the one stderr line a run shows at a terminal while it works:
// answers in and sessions done. It counts only what it has, since sessions are
// read as the run reaches them and their turns are not known ahead. It draws
// once at the start, so a slow first request does not look like a hang, and
// then at most every progressEvery, since cached answers can arrive by the
// hundred in a second and each redraw is read out again by a screen reader.
// clear erases it before anything else is printed, so it never ends up inside
// a row.
type askProgress struct {
	w                 io.Writer
	on, color         bool
	sessions          int
	answers, finished int
	drawn             bool
	last              time.Time
}

// progressEvery is a pick, not a measurement: four redraws a second reads as
// moving without the flood the accessibility guidance warns against.
const progressEvery = 250 * time.Millisecond

func newAskProgress(w io.Writer, on, color bool, sessions int) *askProgress {
	p := &askProgress{w: w, on: on, color: color, sessions: sessions}
	p.draw(true)
	return p
}

func (p *askProgress) answered() { p.answers++; p.draw(false) }

func (p *askProgress) sessionDone() { p.finished++; p.draw(false) }

// draw redraws the line, unless the last draw was too recent and force is off.
// force is for the first draw and for restoring the line after clear.
func (p *askProgress) draw(force bool) {
	if !p.on || (!force && time.Since(p.last) < progressEvery) {
		return
	}
	line := fmt.Sprintf("asking: %s in, %d of %s done", plural(p.answers, "answer"), p.finished, plural(p.sessions, "session"))
	if p.color {
		line = theme.Dim().Render(line)
	}
	fmt.Fprintf(p.w, "\r\x1b[K%s", line)
	p.drawn, p.last = true, time.Now()
}

func (p *askProgress) clear() {
	if p.drawn {
		fmt.Fprint(p.w, "\r\x1b[K")
		p.drawn = false
	}
}

func answerRecord(o askOptions, res unitResult) ask.Record {
	rec := ask.Record{
		Session: res.unit.Session, Turns: [2]int{res.unit.First, res.unit.Last},
		Question: o.question.Text, CrossesCompaction: res.unit.CrossesCompaction,
	}
	if res.refused {
		rec.Refused = "over size"
	} else if res.resp != nil {
		a := res.resp.Answer
		rec.Answer = &a
	}
	return rec
}

// answerText is the answer column: a turn's probability of yes, or the chosen
// option and its probability.
func answerText(a ask.Answer) string {
	if a.Kind == ask.YesNo {
		return fmt.Sprintf("%.2f", a.Rank())
	}
	return fmt.Sprintf("%s %.2f", a.Choice, a.Probability)
}

func spanText(u ask.Unit) string {
	if u.CrossesCompaction {
		return u.Span() + ", crosses compaction"
	}
	return u.Span()
}

// writeTurnAnswers prints the bare form's and `ask turn`'s rows: the turns
// likely yes, most likely first, then a line counting how many were asked.
func writeTurnAnswers(w io.Writer, o askOptions, sessions []sessionResult, color bool, width int, keepTail bool) error {
	type ranked struct {
		res   unitResult
		match search.Match
		order int
	}
	var shown, refused []ranked
	selected, asked, unreached := 0, 0, 0
	for i, s := range sessions {
		match := s.target.match
		if o.form == formOne {
			match = search.Match{}
		}
		if !s.reached {
			unreached++
		}
		selected += s.unitCount
		for _, res := range s.results {
			asked++
			switch {
			case res.refused:
				refused = append(refused, ranked{res, match, i})
			case o.all || o.isYes(res.resp.Answer):
				shown = append(shown, ranked{res, match, i})
			}
		}
	}
	sort.SliceStable(shown, func(i, j int) bool {
		a, b := shown[i].res.resp.Answer.Rank(), shown[j].res.resp.Answer.Rank()
		if a != b {
			return a > b
		}
		if shown[i].order != shown[j].order {
			return shown[i].order < shown[j].order
		}
		return shown[i].res.unit.First < shown[j].res.unit.First
	})
	var rows []render.AnswerRow
	for _, r := range shown {
		rows = append(rows, render.AnswerRow{
			Answer: answerText(r.res.resp.Answer), Span: spanText(r.res.unit),
			Session: r.match, Yes: o.isYes(r.res.resp.Answer),
		})
	}
	for _, r := range refused {
		rows = append(rows, render.AnswerRow{Answer: "refused: over size", Span: spanText(r.res.unit), Session: r.match})
	}
	if err := render.Answers(w, rows, color, width, keepTail); err != nil {
		return err
	}
	if !stdoutIsTerminal() {
		return nil
	}
	// A stopped run asked fewer turns than it selected; the count names the
	// rest, so a turn nobody asked is not read as one that said no.
	count := fmt.Sprintf("%d of %s", len(shown), plural(selected, "turn"))
	if asked < selected {
		count += fmt.Sprintf(", %d not asked", selected-asked)
	}
	// A session the run never read has no turns to count, so it is named apart.
	if unreached > 0 {
		count += fmt.Sprintf(", %s not reached", plural(unreached, "session"))
	}
	if len(shown) == 0 && len(refused) == 0 {
		count = "no turn is likely yes (" + count + ")"
	}
	_, err := fmt.Fprintf(w, "%s\n", theme.Dim().Render(count))
	return err
}

// writeSessionAnswers prints one row per selected session, yes or no, then the
// two commands to go next with the ids filled in.
func writeSessionAnswers(w io.Writer, o askOptions, sessions []sessionResult, color bool, width int, keepTail bool) error {
	type yesAt struct {
		id   string
		unit ask.Unit
		p    float64
	}
	var yes []yesAt
	var rows []render.AnswerRow
	// Oldest first, the listing's display order, so the most recent sits at the
	// bottom by the prompt.
	for i := len(sessions) - 1; i >= 0; i-- {
		s := sessions[i]
		row := render.AnswerRow{Session: s.target.match}
		var best *unitResult
		var refused *unitResult
		highest := -1.0
		for k := range s.results {
			res := s.results[k]
			if res.refused {
				if refused == nil {
					refused = &s.results[k]
				}
				continue
			}
			p := res.resp.Answer.Rank()
			if p > highest {
				highest = p
			}
			if o.isYes(res.resp.Answer) && (best == nil || p > best.resp.Answer.Rank()) {
				best = &s.results[k]
			}
		}
		switch {
		case s.loadErr != nil:
			row.Answer = "unreadable log"
		case best != nil && o.question.Kind != ask.YesNo:
			row.Answer, row.Span, row.Yes = answerText(best.resp.Answer), spanText(best.unit), true
		case best != nil:
			row.Answer, row.Span, row.Yes = fmt.Sprintf("yes %.2f", best.resp.Answer.Rank()), spanText(best.unit), true
			yes = append(yes, yesAt{s.target.match.Session, best.unit, best.resp.Answer.Rank()})
		case !s.reached, len(s.results) == 0 && s.unitCount > 0:
			row.Answer = "not asked"
		case len(s.results) < s.unitCount:
			// A run stopped before this session's later windows: the ones asked
			// said no, but the rest were never asked, so it is no finding.
			row.Answer = "not finished"
		case refused != nil:
			row.Answer, row.Span = "refused: over size", spanText(refused.unit)
		case highest >= 0:
			row.Answer = fmt.Sprintf("no %.2f", highest)
		case s.unitCount == 0:
			row.Answer = "no turns"
		}
		rows = append(rows, row)
	}
	if err := render.Answers(w, rows, color, width, keepTail); err != nil {
		return err
	}
	if len(yes) == 0 {
		return nil
	}
	sort.SliceStable(yes, func(i, j int) bool { return yes[i].p > yes[j].p })
	ids := make([]string, len(yes))
	for i, y := range yes {
		ids[i] = y.id
	}
	q := shellWord(o.question.Text)
	every := fmt.Sprintf("agentry ask turn %s --session %s", q, strings.Join(ids, ","))
	if len(yes) == 1 {
		every = fmt.Sprintf("agentry ask %s %s", q, ids[0])
	}
	read := fmt.Sprintf("agentry view %s --turn %s", yes[0].id, yes[0].unit.TurnArg())
	_, err := fmt.Fprintf(w, "\nnext:\n  %s   %s\n  %s   %s\n",
		every, theme.Dim().Render("every turn it holds for"),
		read, theme.Dim().Render("read the span it was found in"))
	return err
}

// shellWord quotes a question so the printed command runs as shown.
func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// writeDryRun prints what a run would send and what it would cost, sending
// nothing. For `ask session` the figures are a ceiling, since where each
// session stops cannot be known ahead.
func writeDryRun(w io.Writer, o askOptions, dry dryRunCounts, sessions int) error {
	if dry.err != nil {
		return dry.err
	}
	bound := ""
	if o.stopAtFirst {
		bound = "up to "
	}
	fmt.Fprintf(w, "would ask %s%s across %s, nothing sent\n", bound, plural(dry.requests, "request"), plural(sessions, "session"))
	if dry.cached > 0 {
		fmt.Fprintf(w, "  %d already answered in the cache, at no cost\n", dry.cached)
	}
	fmt.Fprintf(w, "  ~%s input tokens, ~$%.4f at TypeSafe's price\n", groupThousands(dry.tokens), float64(dry.tokens)*ask.PricePerToken)
	if dry.overCeiling > 0 {
		fmt.Fprintf(w, "  %s likely over TypeSafe's size ceiling, which it would refuse\n", plural(dry.overCeiling, "request"))
	}
	if dry.unreached > 0 {
		fmt.Fprintf(w, "  stopped before reading %s, which these figures leave out\n", plural(dry.unreached, "session"))
	}
	return nil
}

// dryRunCounts sizes a dry run one session at a time, as the engine reports
// each, so a dry run holds no more sessions than a real one.
type dryRunCounts struct {
	requests, cached, overCeiling, tokens int
	// unreached counts sessions a stopped dry run never read, which the figures
	// above it therefore leave out.
	unreached int
	err       error
}

func (d *dryRunCounts) add(o askOptions, cache *ask.Cache, units []ask.Unit) {
	for _, u := range units {
		if d.err != nil {
			return
		}
		_, body, key, err := ask.RequestFor(o.model, o.question, u)
		if err != nil {
			d.err = err
			return
		}
		d.requests++
		if cache != nil && !o.noCache {
			if _, ok := cache.Get(key); ok {
				d.cached++
				continue
			}
		}
		n := ask.EstimateTokens(body)
		d.tokens += n
		if n > ask.CeilingTokens {
			d.overCeiling++
		}
	}
}

func groupThousands(n int) string {
	s := strconv.Itoa(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// recordAskRun appends the run's counts to the run log. A log that cannot be
// written is said on stderr and changes nothing about the run's exit.
func recordAskRun(cmd *cobra.Command, o askOptions, started time.Time, exit, selected int, sessions []sessionResult, dry dryRunCounts, counts ask.Counts) {
	path, err := ask.RunLogPath()
	if err == nil {
		requests := dry.requests
		for _, s := range sessions {
			requests += len(s.results)
		}
		err = ask.AppendRun(path, ask.RunRecord{
			Start: started.UTC(), Seconds: time.Since(started).Seconds(), Form: string(o.form), Exit: exit,
			DryRun: o.dryRun, Sessions: selected, Requests: requests,
			Asked: counts.Asked, Cached: counts.Cached, Refused: counts.Refused,
			Retried: counts.Retried, InputTokens: counts.InputTokens,
		})
	}
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "agentry: the run was not recorded: %v\n", err)
	}
}

// completeAskArgs completes the session id after the question, and nothing in
// the question's place: offering session ids there would put a uuid where the
// caller's own words go.
func completeAskArgs(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	idAt := 1
	if len(args) > 0 {
		if _, noun := searchNouns[args[0]]; noun {
			idAt = 2
		}
	}
	if len(args) != idAt {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return completeSessionIDs(cmd, nil, toComplete)
}
