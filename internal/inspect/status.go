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

// StatusQuery picks the status changes of the units and applications a scope
// names, in the time window it gives. Only Units, Since and Until apply:
// status changes have no event name or outcome.
type StatusQuery struct {
	Scope
	Page
}

// StatusRow is one change of status.
type StatusRow struct {
	TS      time.Time `json:"ts"`
	Entity  string    `json:"entity"`            // the unit, or the application
	Kind    string    `json:"kind"`              // "unit" or "app"
	Status  string    `json:"status"`            // active, blocked, ...
	Message string    `json:"message,omitempty"` // in full
	Source  string    `json:"source"`            // "bootstrap", "status-set" or "rpc"
	Failed  bool      `json:"failed,omitempty"`  // status-set returned rc != 0: Juju did not take it
	RC      int       `json:"rc,omitempty"`
	SpanID  string    `json:"span_id,omitempty"`      // the span that set it
	HookID  string    `json:"hook_span_id,omitempty"` // the hook it was set in, for inspect trace
}

// StatusLast is the status a unit or application ended the window with, and
// how long it held until the recording (or --until) ended.
type StatusLast struct {
	Entity  string    `json:"entity"`
	Kind    string    `json:"kind"`
	Status  string    `json:"status,omitempty"` // empty if every status-set of the entity failed
	Message string    `json:"message,omitempty"`
	Since   time.Time `json:"since,omitempty"`
	HeldMS  int64     `json:"held_ms,omitempty"`
}

// StatusList is a page of status changes.
type StatusList struct {
	Recording  string       `json:"recording"`
	Model      string       `json:"model"`
	AttachMode string       `json:"attach_mode,omitempty"`
	Source     string       `json:"source"` // what the changes come from
	Caveat     string       `json:"caveat"` // what they cannot show
	Total      int          `json:"total"`  // changes in the window
	Skip       int          `json:"skip,omitempty"`
	Last       []StatusLast `json:"last"`    // per unit and application with a change in the window
	Changes    []StatusRow  `json:"changes"` // by entity, then by time

	modelFlag string
	scope     string
}

// ListStatus runs q against src.
func ListStatus(src *query.Source, q StatusQuery) (StatusList, error) {
	if err := q.Scope.Validate(); err != nil {
		return StatusList{}, err
	}
	all, err := src.StatusChanges()
	if err != nil {
		return StatusList{}, err
	}
	l := StatusList{
		Recording: src.Recording.Dir, Model: src.Model.Name, AttachMode: src.Recording.AttachMode,
		Last: []StatusLast{}, Changes: []StatusRow{}, modelFlag: src.ModelFlag(), scope: q.Scope.flags(),
	}
	l.Source, l.Caveat = statusCoverage(src.Recording.AttachMode)
	end := src.RecordingEnd()
	if !q.Until.IsZero() && q.Until.Before(end) {
		end = q.Until
	}
	picked := func(c query.StatusChange) bool {
		if len(q.Units) == 0 {
			return true
		}
		for _, u := range q.Units {
			if u == c.Entity || (!c.App && u == appOfUnit(c.Entity)) {
				return true
			}
		}
		return false
	}
	held := map[string]*StatusLast{} // by entity, kind: from before the window too, so a unit that was blocked all along says so
	var rows []StatusRow
	for _, c := range all {
		if !picked(c) || (!q.Until.IsZero() && c.TS.After(q.Until)) {
			continue
		}
		kind := "unit"
		if c.App {
			kind = "app"
		}
		key := kind + " " + c.Entity
		h := held[key]
		if h == nil {
			h = &StatusLast{Entity: c.Entity, Kind: kind}
			held[key] = h
		}
		if !c.Failed {
			h.Status, h.Message, h.Since = c.Status, c.Message, c.TS
		}
		if c.TS.Before(q.Since) {
			continue
		}
		rows = append(rows, StatusRow{
			TS: c.TS, Entity: c.Entity, Kind: kind, Status: c.Status, Message: c.Message, Source: c.Source,
			Failed: c.Failed, RC: c.RC, SpanID: c.SpanID,
		})
	}
	// By entity (an application before its units), then by time, which the
	// stable sort keeps from the order StatusChanges returned.
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].Entity < rows[j].Entity
	})
	seen := map[string]bool{}
	for _, r := range rows {
		key := r.Kind + " " + r.Entity
		if seen[key] {
			continue
		}
		seen[key] = true
		h := held[key]
		if !h.Since.IsZero() {
			h.HeldMS = max(end.Sub(h.Since), 0).Milliseconds()
		}
		l.Last = append(l.Last, *h)
	}
	lo, hi := q.bounds(len(rows))
	l.Total, l.Skip = len(rows), lo
	if hi > lo {
		l.Changes = rows[lo:hi]
	}
	for i := range l.Changes {
		if r := &l.Changes[i]; r.SpanID != "" {
			if ev, ok := src.SpanEvent(r.SpanID); ok {
				r.HookID = ev.SpanID
			}
		}
	}
	return l, nil
}

// statusCoverage says where the statuses of a recording made with attach come
// from, and which it cannot hold.
func statusCoverage(attach string) (source, caveat string) {
	host := strings.Contains(attach, "host")
	unit := strings.Contains(attach, "unit")
	switch {
	case host && unit:
		source = "the status at the start of the recording, then every status the unit agent reported to the controller and every status-set the charm called"
		caveat = "a charm without ops makes no status-set, but its statuses still arrive as reports"
	case host:
		source = "the status at the start of the recording, then every status the unit agent reported to the controller, those Juju set included"
		caveat = "none known beyond what the capture missed"
	case unit:
		source = "the status at the start of the recording, then every status-set the charm called (the tap's status-set spans)"
		caveat = "statuses Juju sets, such as error, are not here (record with --attach host to catch them), and a charm without ops makes no status-set"
	default:
		source = "the status at the start of the recording"
		caveat = "no later status: the recording has no status-set spans (--attach unit) or status reports (--attach host)"
	}
	return source, caveat
}

// heldFor says how long a status lasted: "2m5s", or "250ms" if under a second.
func heldFor(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d >= time.Second {
		d = d.Round(time.Second)
	}
	return d.String()
}

// WriteText prints the changes by unit and application, each block led by the
// status it ended with, and the commands to go on with.
func (l StatusList) WriteText(w io.Writer, rec string, p Page) {
	fmt.Fprintf(w, "workload status in %s, model %s", rec, l.Model)
	if l.AttachMode != "" {
		fmt.Fprintf(w, ", recorded with --attach %s", l.AttachMode)
	}
	fmt.Fprintf(w, "\nshows: %s\ncannot show: %s\n", l.Source, l.Caveat)
	if l.scope != "" {
		fmt.Fprintf(w, "scope:%s\n", l.scope)
	}
	last := map[string]StatusLast{}
	for _, s := range l.Last {
		last[s.Kind+" "+s.Entity] = s
	}
	prev := ""
	var tw *tabwriter.Writer
	flush := func() {
		if tw != nil {
			tw.Flush()
		}
	}
	for _, r := range l.Changes {
		if key := r.Kind + " " + r.Entity; key != prev {
			flush()
			prev = key
			fmt.Fprintf(w, "\n%s (%s)", r.Entity, r.Kind)
			if s := last[key]; s.Status != "" {
				fmt.Fprintf(w, "  last: %s", s.Status)
				if s.Message != "" {
					fmt.Fprintf(w, " %q", s.Message)
				}
				fmt.Fprintf(w, ", held %s since %s\n", heldFor(s.HeldMS), s.Since.UTC().Format("15:04:05.000"))
			} else {
				fmt.Fprintln(w, "  no status taken")
			}
			tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "  TIME\tSOURCE\tSTATUS\tHOOK\tMESSAGE")
		}
		status, msg := r.Status, r.Message
		if r.Failed {
			status += " FAILED"
			msg = fmt.Sprintf("(status-set returned %d, Juju did not take it) %s", r.RC, msg)
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", r.TS.UTC().Format("15:04:05.000"), r.Source, status, dash(r.HookID), msg)
	}
	flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, p.more(len(l.Changes), l.Total, "status changes"))
	for _, r := range l.Changes {
		if r.HookID != "" {
			fmt.Fprintf(w, "next: juju-lens inspect trace %s%s %s\n", rec, l.modelFlag, r.HookID)
			fmt.Fprintf(w, "      juju-lens inspect events %s%s --unit %s --fail problem\n", rec, l.modelFlag, r.Entity)
			return
		}
	}
	if len(l.Changes) > 0 {
		fmt.Fprintf(w, "next: juju-lens inspect events %s%s --unit %s --fail problem\n", rec, l.modelFlag, l.Changes[0].Entity)
	}
}

// WriteJSON prints the changes as JSON.
func (l StatusList) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(l)
}
