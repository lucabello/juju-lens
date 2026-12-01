package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lucabello/juju-lens/internal/index"
	"github.com/lucabello/juju-lens/internal/inspect"
	"github.com/lucabello/juju-lens/internal/narrative"
	"github.com/lucabello/juju-lens/internal/query"
	"github.com/lucabello/juju-lens/internal/recording"

	"github.com/spf13/cobra"
)

// newInspectCmd is `juju-lens inspect`: questions about a recording, answered
// as bounded text or JSON. It reads the same index as `view` and `export`,
// and builds it first when the recording has none.
func newInspectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "inspect",
		Short: "Ask a recording questions: events, one event in full, profiles",
		Long: `inspect answers questions about a recording as short text, or as JSON with
--json, so that an agent (or a person at a shell) can ask for what it needs.
Every list is bounded, says how much it left out, and ends with the command to
go on with. Costs, profiles, traces and memory come from hooks recorded with
--attach unit, the default.

  juju-lens inspect summary <recording>             start here: outcomes, units, slowest and costliest hooks
  juju-lens inspect events <recording>              list, filter and rank events
  juju-lens inspect event <recording> <span-id>     one event in full
  juju-lens inspect costs <recording>               what observers, events, units or apps cost, summed over hooks
  juju-lens inspect profile <recording> [view]      the functions the charm's time and memory went to
  juju-lens inspect trace <recording> <span-id>     what a hook did along time
  juju-lens inspect memory <recording> <span-id>    memory around a hook, and the code that took it
  juju-lens inspect logs <recording>                log lines, by unit, level, text, time or event
  juju-lens inspect status <recording>              workload status of each unit and application over time, in full
  juju-lens inspect timeline <recording>            hooks, status changes and warnings in one time order, for what happened before a failure
  juju-lens inspect diff <recording> [<recording>]  which functions cost more or less between hooks or recordings

A recording without an index.db, or with one from an older juju-lens, is
indexed first.`,
	}
	cmd.AddCommand(newInspectEventsCmd(), newInspectEventCmd(), newInspectProfileCmd(), newInspectMemoryCmd(), newInspectTraceCmd(), newInspectLogsCmd(), newInspectSummaryCmd(), newInspectDiffCmd(), newInspectCostsCmd(), newInspectStatusCmd(), newInspectTimelineCmd())
	return cmd
}

// scopeFlags are the flags that pick events, shared by the inspect commands.
type scopeFlags struct {
	model string
	units []string
	names []string
	fail  []string
	since string
	until string
}

func (f *scopeFlags) add(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.StringVar(&f.model, "model", "", "the model to read (required if the recording has more than one)")
	fl.StringArrayVar(&f.units, "unit", nil, "only this unit or application (repeatable)")
	fl.StringArrayVar(&f.names, "name", nil, "only events whose name contains this, such as config-changed (repeatable)")
	fl.StringArrayVar(&f.fail, "fail", nil, "only events that ended this way: problem (any but none), errored, retried, interrupted or none, also written clean (repeatable)")
	fl.StringVar(&f.since, "since", "", "RFC3339 or time of day (11:08:38[.000] UTC) lower time bound")
	fl.StringVar(&f.until, "until", "", "RFC3339 or time of day (11:08:38[.000] UTC) upper time bound")
}

func joinValues(v []string) string {
	s := ""
	for i, x := range v {
		if i > 0 {
			s += ", "
		}
		s += x
	}
	return s
}

// scope is the scope the flags pick in the recording at rec, whose date a
// time of day without one is on.
func (f *scopeFlags) scope(rec string) (inspect.Scope, error) {
	sc := inspect.Scope{Units: f.units, Names: f.names, Fail: f.fail}
	var err error
	if sc.Since, err = parseWhen("since", f.since, rec, false); err != nil {
		return sc, err
	}
	if sc.Until, err = parseWhen("until", f.until, rec, true); err != nil {
		return sc, err
	}
	return sc, sc.Validate()
}

// parseWhen reads the value of a time flag: RFC 3339, or a time of day as the
// listings print it, HH:MM:SS[.mmm] UTC, which is on the date the recording at
// rec started, or the day after if that would be before it started (a
// recording that crosses midnight). An empty v is the zero time. An upper
// bound (end) given as a time of day reaches the end of the second or
// fraction of a second it names, so that --until includes the row the listing
// printed with that time.
func parseWhen(flag, v, rec string, end bool) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	tod, err := time.Parse("15:04:05", v)
	if err != nil {
		return time.Time{}, fmt.Errorf("--%s: %q: want RFC3339 (2026-10-22T11:08:38Z) or a time of day as printed in listings, 11:08:38[.000] UTC", flag, v)
	}
	if isPackedRecording(rec) {
		return time.Time{}, errPacked(rec)
	}
	m, err := recording.Load(rec)
	if err != nil {
		return time.Time{}, fmt.Errorf("--%s: %q is a time of day, which needs the recording's start date: %w", flag, v, err)
	}
	started := m.Started.UTC()
	day := started.Truncate(24 * time.Hour)
	t := day.Add(time.Duration(tod.Hour())*time.Hour + time.Duration(tod.Minute())*time.Minute +
		time.Duration(tod.Second())*time.Second + time.Duration(tod.Nanosecond()))
	if t.Before(started.Truncate(time.Second)) {
		t = t.Add(24 * time.Hour)
	}
	if end {
		unit := time.Second
		if i := strings.IndexAny(v, ".,"); i >= 0 {
			for range len(v) - i - 1 {
				unit /= 10
			}
		}
		t = t.Add(unit - 1)
	}
	return t, nil
}

// openInspect indexes the recording at dir if it needs it, and opens it.
func openInspect(dir, model string, notice io.Writer) (*query.Source, error) {
	if err := ensureIndex(dir, notice); err != nil {
		return nil, err
	}
	return query.OpenSource(dir, model)
}

// isPackedRecording reports whether path is a file `juju-lens export` could
// have written, which inspect and view don't read in place.
func isPackedRecording(path string) bool {
	if !strings.HasSuffix(path, ".tar.gz") && !strings.HasSuffix(path, ".tgz") {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// errPacked says how to unpack the packed recording at path.
func errPacked(path string) error {
	return fmt.Errorf("%q is a packed recording; extract it with `tar -xzf %s` and run this on the directory it makes", path, filepath.Base(path))
}

// ensureIndex builds the index of the recording at dir when it has none or
// has one of an older schema, which the other commands would stumble over. A
// recording a recorder is writing keeps the index the recorder maintains.
func ensureIndex(dir string, notice io.Writer) error {
	if isPackedRecording(dir) {
		return errPacked(dir)
	}
	layout := recording.NewLayout(dir)
	ok, err := layout.Exists()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no manifest.json under %q; is this a juju-lens recording?", dir)
	}
	v, have := index.StoredSchemaVersion(layout.IndexDB())
	if have && v == index.SchemaVersion {
		return nil
	}
	if _, statErr := os.Stat(layout.IndexDB()); statErr == nil {
		if pid, err := recording.ReadPidFile(layout.PidFile()); err == nil && recording.PidAlive(pid) {
			return nil
		}
	}
	why := "has no index"
	if have {
		why = fmt.Sprintf("has an index of schema %d, and this juju-lens reads %d", v, index.SchemaVersion)
	}
	if f, err := os.CreateTemp(dir, ".juju-lens-write-*"); err != nil {
		msg := fmt.Sprintf("%s %s, and juju-lens can't write there to index it: %v\nrun `juju-lens index %s` as the user that owns the recording, or copy the recording somewhere you can write", dir, why, err, dir)
		if hint := recording.OwnerHint(dir); hint != "" {
			msg += "\n" + hint
		}
		return errors.New(msg)
	} else {
		f.Close()
		os.Remove(f.Name())
	}
	fmt.Fprintf(notice, "juju-lens: %s %s; indexing it first\n", dir, why)
	return runIndex(dir, nil)
}

// ----- inspect events

func newInspectEventsCmd() *cobra.Command {
	var (
		sf     scopeFlags
		sortBy string
		limit  int
		skip   int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "events <recording>",
		Short: "List events, filtered and ranked",
		Long: `events lists the hooks and other events of a recording, one per line, with
how each ended and, for hooks recorded with --attach unit and profiled, the
CPU and memory the charm's own code used. Filter with --unit, --name,
--fail and the time bounds; rank with --sort. The list shows --limit lines
and says how to see more.`,
		Example: `  juju-lens inspect events ./rec --unit otelcol --name config-changed --sort cpu --limit 5
  juju-lens inspect events ./rec --fail problem`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := sf.scope(args[0])
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], sf.model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			p := inspect.Page{Limit: limit, Skip: skip}
			list, err := inspect.ListEvents(src, inspect.EventsQuery{Scope: sc, Page: p, Sort: sortBy})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), list)
			}
			list.WriteText(cmd.OutOrStdout(), args[0], p)
			return nil
		},
	}
	sf.add(cmd)
	cmd.Flags().StringVar(&sortBy, "sort", "time", "order: time (oldest first), duration, cpu or mem (largest first)")
	cmd.Flags().IntVar(&limit, "limit", 20, "show at most this many events (0 = all)")
	cmd.Flags().IntVar(&skip, "skip", 0, "leave out this many events first")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect event

func newInspectEventCmd() *cobra.Command {
	var (
		model    string
		sections []string
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "event <recording> <span-id>",
		Short: "Show one event in full",
		Long: `event prints one event: why it failed, the statuses it set, what the charm
did in it (events, observers, hook tool and Pebble calls), what it cost, and
its heaviest stacks. <span-id> is the one in an events line, or the id of a
span inside the hook, such as an observer in a profile.

--section keeps only some parts: ` + joinValues(inspect.EventSections) + `.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			ev, inside, err := inspect.FindEvent(src, args[0], args[1])
			if err != nil {
				return err
			}
			if inside && !asJSON {
				fmt.Fprintf(cmd.OutOrStdout(), "span %s is inside this hook:\n\n", args[1])
			}
			return inspect.WriteEvent(cmd.OutOrStdout(), src, ev, args[0], sections, asJSON)
		},
	}
	cmd.Flags().StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	cmd.Flags().StringSliceVar(&sections, "section", nil, "only these parts: "+joinValues(inspect.EventSections))
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the event's details as JSON")
	return cmd
}

// ----- inspect profile

func newInspectProfileCmd() *cobra.Command {
	var (
		sf     scopeFlags
		span   string
		metric string
		detail string
		order  string
		limit  int
		folded bool
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "profile <recording> [top|peek|tree|stacks] [function]",
		Short: "Where the charm's time and memory went",
		Long: `profile reads the stacks that hooks recorded with --attach unit sampled
every 10 ms, and shows them as pprof does:

  top      functions by the time in their own code, with what they called
  peek     one function: what called it and what it called (give part of its name)
  tree     the call tree, outermost function first, without the small branches
  stacks   the heaviest stacks, outermost frame first, as folded stacks

Scope it to one hook or one observer with --span (an id from events or from a
profile), or to many hooks with --unit, --name and --fail. --metric
chooses wall time, cpu time, or memory taken. --detail chooses how much code
shows: the charm's own code and what it calls directly (callee, the default),
only the charm (charm), the charm and ops (ops), or all of it.`,
		Example: `  juju-lens inspect profile ./rec --unit otelcol --name config-changed
  juju-lens inspect profile ./rec --span 7bfdb120d1995d97 --metric mem
  juju-lens inspect profile ./rec --span 7bfdb120d1995d97 peek _reconcile`,
		Args: cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := inspect.ProfileQuery{Span: span, Order: order, Limit: limit}
			if len(args) > 1 {
				q.View = args[1]
			}
			if len(args) > 2 {
				q.Function = args[2]
			}
			var err error
			if q.Scope, err = sf.scope(args[0]); err != nil {
				return err
			}
			if q.Metric, err = inspect.ParseMetric(metric); err != nil {
				return err
			}
			if q.Detail, err = inspect.ParseDetail(detail); err != nil {
				return err
			}
			if folded {
				if q.View != inspect.ViewStacks {
					return fmt.Errorf("--folded needs the stacks view: juju-lens inspect profile <recording> stacks --folded")
				}
				if asJSON {
					return fmt.Errorf("--folded and --json can't be combined")
				}
				if !cmd.Flags().Changed("detail") {
					q.Detail = narrative.DetailAll
				}
			}
			src, err := openInspect(args[0], sf.model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			if folded {
				return inspect.WriteFolded(cmd.OutOrStdout(), src, q)
			}
			v, err := inspect.OpenProfile(src, args[0], q)
			if err != nil {
				return err
			}
			if asJSON {
				return v.WriteJSON(cmd.OutOrStdout())
			}
			return v.WriteText(cmd.OutOrStdout())
		},
	}
	sf.add(cmd)
	cmd.Flags().StringVar(&span, "span", "", "one hook or one span in it, by span id; replaces --unit, --name and the other filters")
	cmd.Flags().StringVar(&metric, "metric", "wall", "what to weigh by: wall, cpu or mem (memory taken)")
	cmd.Flags().StringVar(&detail, "detail", "callee", "how much code to show: charm, callee, ops or all")
	cmd.Flags().StringVar(&order, "order", "self", "for top: order by self or total (what the function called counts)")
	cmd.Flags().IntVar(&limit, "limit", 0, "show at most this many rows (the tree: lines); 0 picks a size for the view")
	cmd.Flags().BoolVar(&folded, "folded", false, "with the stacks view: print every stack as folded stacks, for flame graph tools and grep: unit;event;span;frame;...;frame value, in microseconds (wall, cpu) or bytes (mem); all frames unless --detail is given; --limit 0 prints all")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect memory

func newInspectMemoryCmd() *cobra.Command {
	var (
		model  string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "memory <recording> <span-id>",
		Short: "Memory around a hook, and the code that took it",
		Long: `memory says what happened to memory around one hook of a recording made with
--attach unit: how the hook's process, the charm container and the workload
containers moved, the biggest jumps with the observer and the code running at
each, and the Pebble change a workload's jump followed. <span-id> is the one in
an events line, or the id of a span inside the hook.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			ev, _, err := inspect.FindEvent(src, args[0], args[1])
			if err != nil {
				return err
			}
			rep, err := inspect.MemoryOf(src, args[0], ev)
			if err != nil {
				return err
			}
			if asJSON {
				return rep.WriteJSON(cmd.OutOrStdout())
			}
			rep.WriteText(cmd.OutOrStdout())
			return nil
		},
	}
	cmd.Flags().StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect trace

func newInspectTraceCmd() *cobra.Command {
	var (
		model   string
		attempt int
		detail  string
		all     bool
		depth   int
		minDur  time.Duration
		limit   int
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "trace <recording> <span-id>",
		Short: "What a hook did along time",
		Long: `trace lays one process of a hook, recorded with --attach unit, out along
time: charm init, the events it emitted, the observers they reached, the hook
tool and Pebble calls that took long, and under each the functions of the
charm's code that ran, from the stack samples. Each row has when it started
(from the start of the process), how long it took, the CPU and the memory it
took. A hook that was retried ran in more than one process; --attempt picks one.
Short rows are left out unless --all.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := inspect.ParseDetail(detail)
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			ev, _, err := inspect.FindEvent(src, args[0], args[1])
			if err != nil {
				return err
			}
			rep, err := inspect.TraceOf(src, args[0], ev, inspect.TraceQuery{Attempt: attempt, Detail: d, All: all, Depth: depth, MinDuration: minDur, Limit: limit})
			if err != nil {
				return err
			}
			if asJSON {
				return rep.WriteJSON(cmd.OutOrStdout())
			}
			rep.WriteText(cmd.OutOrStdout())
			return nil
		},
	}
	cmd.Flags().StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	cmd.Flags().IntVar(&attempt, "attempt", 1, "which process of the hook, from 1")
	cmd.Flags().StringVar(&detail, "detail", "callee", "how much code the function rows show: charm, callee, ops or all")
	cmd.Flags().BoolVar(&all, "all", false, "list every span, call and function, however short")
	cmd.Flags().IntVar(&depth, "depth", 0, "only this many levels below the process (0 = all)")
	cmd.Flags().DurationVar(&minDur, "min-duration", 0, "leave out rows shorter than this, such as 50ms")
	cmd.Flags().IntVar(&limit, "limit", 80, "show at most this many rows (0 = all)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect logs

func newInspectLogsCmd() *cobra.Command {
	var (
		model  string
		units  []string
		levels []string
		grep   []string
		grepRe []string
		source string
		since  string
		until  string
		around string
		window time.Duration
		span   string
		width  int
		limit  int
		skip   int
		last   int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "logs <recording>",
		Short: "Log lines, by unit, level, text, time or event",
		Long: `logs lists the log lines of a recording: 'juju debug-log', the workload
containers' logs and the machines' journals, in time order. Filter by --unit,
--level, --grep (text, ignoring case) or --grep-regex (a regular expression,
ignoring case) and --source, and by time with --since and
--until, or --around a time with --window. --span an event id lists the lines
the index tied to that event by its span id, marked *, and the same unit's lines
within --window of the hook (2s by default). --last N lists the final N lines
instead of the first --limit, for what happened last.`,
		Example: `  juju-lens inspect logs ./rec --unit otelcol/0 --level error,warning
  juju-lens inspect logs ./rec --unit otelcol/0 --last 20
  juju-lens inspect logs ./rec --span 7bfdb120d1995d97 --window 5s`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if last < 0 {
				return fmt.Errorf("--last must be positive, got %d", last)
			}
			if last > 0 && skip != 0 {
				return fmt.Errorf("--last and --skip can't be combined: --last counts from the end, --skip from the start")
			}
			if len(grep) > 0 && len(grepRe) > 0 {
				return fmt.Errorf("--grep and --grep-regex can't be combined: --grep matches text, --grep-regex a regular expression")
			}
			q := inspect.LogsQuery{Page: inspect.Page{Limit: limit, Skip: skip, Last: last}, Units: units, Levels: levels, Grep: grep, GrepRegex: grepRe,
				Source: source, Span: span, Window: window, Width: width}
			var err error
			parse := func(flag, v string, end bool) (t time.Time) {
				if err == nil {
					t, err = parseWhen(flag, v, args[0], end)
				}
				return
			}
			q.Since, q.Until = parse("since", since, false), parse("until", until, true)
			if around != "" && span != "" {
				return fmt.Errorf("--around and --span can't be combined: --span is the hook's own time, with --window around it")
			}
			if window != 0 && around == "" && span == "" {
				return fmt.Errorf("--window needs --around or --span")
			}
			if around != "" {
				at := parse("around", around, false)
				w := window
				if w == 0 {
					w = 5 * time.Second
				}
				if span == "" {
					q.Since, q.Until = at.Add(-w), at.Add(w)
				}
			}
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			list, err := inspect.ListLogs(src, q)
			if err != nil {
				return err
			}
			if asJSON {
				return list.WriteJSON(cmd.OutOrStdout())
			}
			list.WriteText(cmd.OutOrStdout(), args[0], q.Page)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	f.StringArrayVar(&units, "unit", nil, "only this unit, application, or entity such as machine-0 (repeatable)")
	f.StringSliceVar(&levels, "level", nil, "only these levels, such as error,warning (DEBUG, INFO, WARNING, ERROR, ...)")
	f.StringArrayVar(&grep, "grep", nil, "only lines containing this text, ignoring case: a substring match, not a regular expression (repeatable)")
	f.StringArrayVar(&grepRe, "grep-regex", nil, "only lines matching this regular expression, ignoring case, such as 'revision|store|snap'; can't be combined with --grep (repeatable)")
	f.StringVar(&source, "source", "", "only this source: debug-log, k8s or journal")
	f.StringVar(&since, "since", "", "RFC3339 or time of day (11:08:38[.000] UTC) lower time bound")
	f.StringVar(&until, "until", "", "RFC3339 or time of day (11:08:38[.000] UTC) upper time bound")
	f.StringVar(&around, "around", "", "RFC3339 or time of day (11:08:38[.000] UTC): the lines within --window of it (5s by default)")
	f.DurationVar(&window, "window", 0, "with --around, how far either side; with --span, how far around the hook (2s by default)")
	f.StringVar(&span, "span", "", "the lines about this event, by span id")
	f.IntVar(&width, "width", 0, "cut each line's text at this many characters (240 by default)")
	f.IntVar(&limit, "limit", 40, "show at most this many lines (0 = all)")
	f.IntVar(&skip, "skip", 0, "leave out this many lines first")
	f.IntVar(&last, "last", 0, "show the final this many lines instead of the first --limit (not with --skip)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect summary

func newInspectSummaryCmd() *cobra.Command {
	var (
		model  string
		units  []string
		since  string
		until  string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "summary <recording>",
		Short: "The shape of a recording, or of part of it: where to look first",
		Long: `summary is the first thing to run on a recording: when it was taken and what
it captured, how many events each unit ran and how they ended, the last
workload status each unit held, the slowest events, and for hooks recorded with
--attach unit the ones that used the most CPU. Narrow it with --unit, --since
and --until; the status shown is the one held at --until, or at the end.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sf := scopeFlags{units: units, since: since, until: until}
			sc, err := sf.scope(args[0])
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			sum, err := inspect.Summarize(src, args[0], sc)
			if err != nil {
				return err
			}
			if asJSON {
				return sum.WriteJSON(cmd.OutOrStdout())
			}
			sum.WriteText(cmd.OutOrStdout())
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	f.StringArrayVar(&units, "unit", nil, "only this unit or application (repeatable)")
	f.StringVar(&since, "since", "", "RFC3339 or time of day (11:08:38[.000] UTC) lower time bound")
	f.StringVar(&until, "until", "", "RFC3339 or time of day (11:08:38[.000] UTC) upper time bound")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect diff

func newInspectDiffCmd() *cobra.Command {
	var (
		sf     scopeFlags
		spanA  string
		spanB  string
		metric string
		detail string
		order  string
		limit  int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "diff <recording-a> [<recording-b>]",
		Short: "Which functions cost more or less between two hooks or recordings",
		Long: `diff compares the stack samples of two sides and lists the functions whose
cost changed the most, per hook so that sides with different numbers of hooks
compare. A side is one hook (--span-a, --span-b) or the hooks a scope picks
(--unit, --name, --fail, --since, --until, applied to both sides). With
one recording, the sides are two hooks of it (--span-a and --span-b); with two,
each side is taken from its own recording: the same hook before and after a
change to the charm, for example.

Functions are matched by name and file, not by line, which moves when a charm
changes. --metric, --detail and --order are as for 'inspect profile'.`,
		Example: `  juju-lens inspect diff ./before ./after --unit otelcol --name config-changed
  juju-lens inspect diff ./rec --span-a 7bfdb120d1995d97 --span-b 5ea2a76a77e2a8be`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			scA, err := sf.scope(args[0])
			if err != nil {
				return err
			}
			scB, err := sf.scope(args[len(args)-1])
			if err != nil {
				return err
			}
			q := inspect.DiffQuery{Order: order, Limit: limit}
			if q.Metric, err = inspect.ParseMetric(metric); err != nil {
				return err
			}
			if q.Detail, err = inspect.ParseDetail(detail); err != nil {
				return err
			}
			a, b := inspect.Side{Label: args[0], Scope: scA, Span: spanA}, inspect.Side{Label: args[len(args)-1], Scope: scB, Span: spanB}
			if len(args) == 1 && (spanA == "" || spanB == "") {
				return fmt.Errorf("with one recording, diff needs --span-a and --span-b: the two hooks to compare")
			}
			if a.Src, err = openInspect(args[0], sf.model, cmd.ErrOrStderr()); err != nil {
				return err
			}
			defer a.Src.Close()
			b.Src = a.Src
			if len(args) == 2 {
				if b.Src, err = openInspect(args[1], sf.model, cmd.ErrOrStderr()); err != nil {
					return err
				}
				defer b.Src.Close()
			}
			d, err := inspect.Compare(a, b, q)
			if err != nil {
				return err
			}
			if asJSON {
				return d.WriteJSON(cmd.OutOrStdout())
			}
			d.WriteText(cmd.OutOrStdout())
			return nil
		},
	}
	sf.add(cmd)
	f := cmd.Flags()
	f.StringVar(&spanA, "span-a", "", "side a is this hook or span of the first recording")
	f.StringVar(&spanB, "span-b", "", "side b is this hook or span of the second recording (or of the first, with one recording)")
	f.StringVar(&metric, "metric", "wall", "what to weigh by: wall, cpu or mem (memory taken)")
	f.StringVar(&detail, "detail", "callee", "how much code to compare: charm, callee, ops or all")
	f.StringVar(&order, "order", "self", "compare each function's self value or its total (what it called counts)")
	f.IntVar(&limit, "limit", 15, "show at most this many functions (0 = 15)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect costs

func newInspectCostsCmd() *cobra.Command {
	var (
		sf     scopeFlags
		by     string
		sortBy string
		limit  int
		skip   int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "costs <recording>",
		Short: "What each observer, event, unit or application cost, summed over hooks",
		Long: `costs adds up what charm init and the observers cost over the hooks a scope picks
(recorded with --attach unit), and groups it by observer (the default), by event
name, by unit or by application: the CPU and wall time, the memory their stacks
saw taken, how many hooks and calls. Time importing Python modules before ops
starts isn't counted. Sort by cpu, mem or duration.`,
		Example: `  juju-lens inspect costs ./rec --sort mem --limit 5
  juju-lens inspect costs ./rec --by app
  juju-lens inspect costs ./rec --unit grafana --name relation-changed`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := sf.scope(args[0])
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], sf.model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			p := inspect.Page{Limit: limit, Skip: skip}
			l, err := inspect.SumCosts(src, inspect.CostsQuery{Scope: sc, Page: p, By: by, Sort: sortBy})
			if err != nil {
				return err
			}
			if asJSON {
				return l.WriteJSON(cmd.OutOrStdout())
			}
			l.WriteText(cmd.OutOrStdout(), args[0], p)
			return nil
		},
	}
	sf.add(cmd)
	f := cmd.Flags()
	f.StringVar(&by, "by", "observer", "group by observer, event, unit or app")
	f.StringVar(&sortBy, "sort", "cpu", "order: cpu, mem or duration (largest first)")
	f.IntVar(&limit, "limit", 20, "show at most this many groups (0 = all)")
	f.IntVar(&skip, "skip", 0, "leave out this many groups first")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect status

func newInspectStatusCmd() *cobra.Command {
	var (
		model  string
		units  []string
		since  string
		until  string
		limit  int
		skip   int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "status <recording>",
		Short: "Workload status of each unit and application over time, with full messages",
		Long: `status lists, per unit and application, the workload status changes in time
order with the whole message, repeats left out, and leads each block with the
status the unit ended with and how long it held. It starts from the status at
the start of the recording, then adds each status-set the charm called
(--attach unit) and each status the unit agent reported (--attach host). A
status-set whose tool returned a non-zero code is marked FAILED: Juju did not
take it.

It cannot show statuses Juju sets, such as error, in a recording made without
--attach host, and shows nothing after the start for a charm without ops. Use
it for a unit that is blocked or waiting, which no hook failure points to.`,
		Example: `  juju-lens inspect status ./rec
  juju-lens inspect status ./rec --unit grafana --since 11:08:38`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sf := scopeFlags{units: units, since: since, until: until}
			sc, err := sf.scope(args[0])
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			p := inspect.Page{Limit: limit, Skip: skip}
			l, err := inspect.ListStatus(src, inspect.StatusQuery{Scope: sc, Page: p})
			if err != nil {
				return err
			}
			if asJSON {
				return l.WriteJSON(cmd.OutOrStdout())
			}
			l.WriteText(cmd.OutOrStdout(), args[0], p)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	f.StringArrayVar(&units, "unit", nil, "only this unit or application (repeatable)")
	f.StringVar(&since, "since", "", "RFC3339 or time of day (11:08:38[.000] UTC) lower time bound")
	f.StringVar(&until, "until", "", "RFC3339 or time of day (11:08:38[.000] UTC) upper time bound")
	f.IntVar(&limit, "limit", 40, "show at most this many changes (0 = all)")
	f.IntVar(&skip, "skip", 0, "leave out this many changes first")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// ----- inspect timeline

func newInspectTimelineCmd() *cobra.Command {
	var (
		model  string
		units  []string
		levels []string
		since  string
		until  string
		limit  int
		skip   int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "timeline <recording>",
		Short: "Hooks, workload status changes and warning logs in one time order",
		Long: `timeline merges what the events, status and logs commands list into one list
in time order, to answer what happened before a test timed out or a unit went
wrong. Each row is a time, a kind, a unit and a text:

  hook    a hook, with how it ended and how long it took
  status  a workload status a unit or application took (inspect status says
          more, and which it cannot show)
  log     a log line at a --level, WARNING, ERROR and CRITICAL by default

The times print as 11:08:38.123 UTC, which --since and --until take. --level
sets the log levels listed, as for logs: --level info,warning lists those two
and no others. Lines without a level, those of k8s containers, are not
listed; the output counts them, and inspect logs without --level lists them.
Rows are cut to one line each; --json has them whole.`,
		Example: `  juju-lens inspect timeline ./rec --unit grafana --until 11:08:38
  juju-lens inspect timeline ./rec --level info,warning --since 11:08:30 --limit 100`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sf := scopeFlags{units: units, since: since, until: until}
			sc, err := sf.scope(args[0])
			if err != nil {
				return err
			}
			src, err := openInspect(args[0], model, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer src.Close()
			p := inspect.Page{Limit: limit, Skip: skip}
			t, err := inspect.ListTimeline(src, inspect.TimelineQuery{Scope: sc, Page: p, Levels: levels})
			if err != nil {
				return err
			}
			if asJSON {
				return t.WriteJSON(cmd.OutOrStdout())
			}
			t.WriteText(cmd.OutOrStdout(), args[0], p)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&model, "model", "", "the model to read (required if the recording has more than one)")
	f.StringArrayVar(&units, "unit", nil, "only this unit or application (repeatable)")
	f.StringSliceVar(&levels, "level", nil, "only log lines at these levels, such as info,warning (DEBUG, INFO, WARNING, ERROR, ...; WARNING,ERROR,CRITICAL by default)")
	f.StringVar(&since, "since", "", "RFC3339 or time of day (11:08:38[.000] UTC) lower time bound")
	f.StringVar(&until, "until", "", "RFC3339 or time of day (11:08:38[.000] UTC) upper time bound")
	f.IntVar(&limit, "limit", 40, "show at most this many rows (0 = all)")
	f.IntVar(&skip, "skip", 0, "leave out this many rows first")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
