package inspect

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/lucabello/juju-lens/internal/query"
)

// The kinds of row a timeline has.
const (
	TimelineHook   = "hook"
	TimelineStatus = "status"
	TimelineLog    = "log"
)

// DefaultTimelineLevels are the log levels a timeline lists unless it is asked
// for others.
var DefaultTimelineLevels = []string{"WARNING", "ERROR", "CRITICAL"}

// timelineWidth is how many characters of a row's text the text output shows.
const timelineWidth = 200

// TimelineQuery asks for the hooks, workload status changes and log lines of
// a scope's units and time window, in one list. Only the scope's Units, Since
// and Until apply.
type TimelineQuery struct {
	Scope
	Page
	// Levels are the log levels listed, and only those, as for inspect logs;
	// case doesn't matter. Empty is DefaultTimelineLevels. Lines without a
	// level (those of k8s containers) are never listed: inspect logs has them
	// when it is not given levels.
	Levels []string
}

// TimelineRow is one thing that happened.
type TimelineRow struct {
	TS    time.Time `json:"ts"`
	Kind  string    `json:"kind"`            // TimelineHook, TimelineStatus or TimelineLog
	Unit  string    `json:"unit,omitempty"`  // the unit; the application for an application's status; the entity (machine-0) for a machine's log line
	Text  string    `json:"text"`            // the hook and how it ended, the status and its message, or the log line
	Level string    `json:"level,omitempty"` // of a log line
	// SpanID is the hook for a hook row, the hook that set the status for a
	// status row (empty if no hook did), and the span the index tied a log
	// line to, if any.
	SpanID string `json:"span_id,omitempty"`
}

// TimelineCounts is how many rows of each kind the query matched in all.
type TimelineCounts struct {
	Hooks  int `json:"hooks"`
	Status int `json:"status_changes"`
	Logs   int `json:"log_lines"`
}

// Timeline is a page of the timeline.
type Timeline struct {
	Recording string         `json:"recording"`
	Model     string         `json:"model"`
	Levels    []string       `json:"levels"` // the log levels listed
	Total     int            `json:"total"`
	Skip      int            `json:"skip,omitempty"`
	Counts    TimelineCounts `json:"counts"`
	// NoLevel is how many log lines in the scope have no level, those of k8s
	// containers, which the timeline does not list.
	NoLevel int           `json:"log_lines_without_level"`
	Rows    []TimelineRow `json:"rows"`

	modelFlag string
	scope     string
}

// ListTimeline runs q against src, on top of the events, status and logs
// queries, so that a row says what those commands say.
func ListTimeline(src *query.Source, q TimelineQuery) (Timeline, error) {
	if err := checkLevels(q.Levels); err != nil {
		return Timeline{}, err
	}
	levels := DefaultTimelineLevels
	if len(q.Levels) > 0 {
		levels = nil
		for _, l := range logLevels {
			if containsEq(l, q.Levels) {
				levels = append(levels, l)
			}
		}
	}
	sc := Scope{Units: q.Units, Since: q.Since, Until: q.Until}
	events, err := sc.Events(src)
	if err != nil {
		return Timeline{}, err
	}
	status, err := ListStatus(src, StatusQuery{Scope: sc})
	if err != nil {
		return Timeline{}, err
	}
	all, err := ListLogs(src, LogsQuery{Units: q.Units, Since: q.Since, Until: q.Until})
	if err != nil {
		return Timeline{}, err
	}
	var logs []LogRow
	noLevel := 0
	for _, l := range all.Logs {
		switch {
		case l.Level == "":
			noLevel++
		case containsEq(l.Level, levels):
			logs = append(logs, l)
		}
	}

	t := Timeline{
		Recording: src.Recording.Dir, Model: src.Model.Name, Levels: levels, NoLevel: noLevel,
		Counts: TimelineCounts{Hooks: len(events), Status: len(status.Changes), Logs: len(logs)},
		Rows:   []TimelineRow{}, modelFlag: src.ModelFlag(), scope: sc.flags(),
	}
	var rows []TimelineRow
	for _, ev := range events {
		text := fmt.Sprintf("%s (%s", ev.Summary, outcomeLabel(ev.Fail.String()))
		if d := durMS(float64(ev.Dur.Milliseconds())); d != "-" {
			text += ", " + d
		}
		rows = append(rows, TimelineRow{TS: ev.TS, Kind: TimelineHook, Unit: ev.Unit, Text: text + ")", SpanID: ev.SpanID})
	}
	for _, c := range status.Changes {
		text := c.Status
		if c.Kind == "app" {
			text = "application " + text
		}
		if c.Failed {
			text += fmt.Sprintf(" FAILED (status-set returned %d, Juju did not take it)", c.RC)
		}
		if c.Message != "" {
			text += ": " + c.Message
		}
		rows = append(rows, TimelineRow{TS: c.TS, Kind: TimelineStatus, Unit: c.Entity, Text: text, SpanID: c.HookID})
	}
	for _, l := range logs {
		who := l.Unit
		if who == "" {
			who = l.Entity
		}
		rows = append(rows, TimelineRow{TS: l.TS, Kind: TimelineLog, Unit: who, Text: strings.TrimRight(l.Body, "\n"), Level: l.Level, SpanID: l.SpanID})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].TS.Before(rows[j].TS) })

	lo, hi := q.bounds(len(rows))
	t.Total, t.Skip = len(rows), lo
	t.Rows = append(t.Rows, rows[lo:hi]...)
	return t, nil
}

// WriteText prints the rows as a table, how much of the timeline that is, and
// the commands to go on with.
func (t Timeline) WriteText(w io.Writer, rec string, p Page) {
	fmt.Fprintf(w, "timeline of %s, model %s\nshows: hooks, workload status changes, and log lines at %s\n", rec, t.Model, strings.Join(t.Levels, ", "))
	if t.scope != "" {
		fmt.Fprintf(w, "scope:%s\n", t.scope)
	}
	if t.NoLevel > 0 {
		fmt.Fprintf(w, "%d log lines without a level not shown; inspect logs lists them (without --level)\n", t.NoLevel)
	}
	fmt.Fprintln(w)
	cut := 0
	if len(t.Rows) > 0 {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TIME (UTC)\tKIND\tUNIT\tTEXT")
		for _, r := range t.Rows {
			text := strings.ReplaceAll(r.Text, "\n", " ⏎ ")
			if r.Level != "" {
				text = r.Level + " " + text
			}
			if rs := []rune(text); len(rs) > timelineWidth {
				text = string(rs[:timelineWidth]) + "…"
				cut++
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.TS.UTC().Format("15:04:05.000"), r.Kind, dash(r.Unit), text)
		}
		tw.Flush()
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, p.more(len(t.Rows), t.Total, "timeline rows"))
	if t.Total > 0 {
		fmt.Fprintf(w, "in all: %d hooks, %d status changes, %d log lines\n", t.Counts.Hooks, t.Counts.Status, t.Counts.Logs)
	}
	if cut > 0 {
		fmt.Fprintf(w, "%d long rows cut at %d characters (--json, or inspect status and inspect logs, for all of it)\n", cut, timelineWidth)
	}

	// One command into each kind of row on the page. A status row's hook is
	// the better thing to trace when there is one, as it is where the status
	// was set.
	var hook, setIn, status, log *TimelineRow
	for i := range t.Rows {
		r := &t.Rows[i]
		switch {
		case r.Kind == TimelineHook && hook == nil:
			hook = r
		case r.Kind == TimelineStatus && status == nil:
			status = r
		case r.Kind == TimelineLog && log == nil:
			log = r
		}
		if r.Kind == TimelineStatus && r.SpanID != "" && setIn == nil {
			setIn = r
		}
	}
	lead := "next:"
	next := func(format string, a ...any) {
		fmt.Fprintf(w, "%s %s\n", lead, fmt.Sprintf(format, a...))
		lead = "     "
	}
	if hook != nil {
		next("juju-lens inspect event %s%s %s", rec, t.modelFlag, hook.SpanID)
	}
	switch {
	case setIn != nil:
		next("juju-lens inspect trace %s%s %s", rec, t.modelFlag, setIn.SpanID)
	case hook != nil:
		next("juju-lens inspect trace %s%s %s", rec, t.modelFlag, hook.SpanID)
	}
	if log != nil {
		unit := ""
		if log.Unit != "" {
			unit = " --unit " + log.Unit
		}
		next("juju-lens inspect logs %s%s%s --around %s", rec, t.modelFlag, unit, log.TS.UTC().Format("15:04:05.000"))
	}
	if status != nil {
		next("juju-lens inspect status %s%s --unit %s", rec, t.modelFlag, status.Unit)
	}
}

// WriteJSON prints the timeline as JSON.
func (t Timeline) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(t)
}
