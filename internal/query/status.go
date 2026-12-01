package query

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lucabello/juju-lens/internal/index"
	"github.com/lucabello/juju-lens/internal/recording"
)

// Where a StatusChange was read from.
const (
	StatusBootstrap = "bootstrap"  // the `juju status` taken when the recording started
	StatusSet       = "status-set" // a status-set the charm called (a tap span, --attach unit)
	StatusRPC       = "rpc"        // a status RPC from the unit agent to the controller (--attach host)
)

// StatusChange is one workload status a unit or an application took.
type StatusChange struct {
	TS      time.Time
	Entity  string // the unit ("grafana/0") or, with App, the application ("grafana")
	App     bool
	Status  string // "active", "blocked", ...
	Message string // in full
	Source  string // StatusBootstrap, StatusSet or StatusRPC
	// Failed is a status-set whose tool returned a non-zero RC: Juju did not
	// take the status, so it is on the list but does not change the status
	// the entity held.
	Failed bool
	RC     int
	SpanID string // the span that set it; empty for StatusBootstrap
}

// StatusChanges returns the workload status of every unit and application of
// the model in time order: the start from the bootstrap snapshot, then each
// status-set the charm called and each status RPC the recording caught, with a
// status that repeats the one before it left out. What it holds depends on
// what was recorded: the Juju-set states, such as error, only on a recording
// with --attach host, and nothing at all for a charm without ops.
func (s *Source) StatusChanges() ([]StatusChange, error) {
	var all []StatusChange
	for _, kind := range []index.SnapshotKind{index.KindAppStatus, index.KindUnitStatus} {
		rows, err := s.db.SnapshotsOfKind(s.Model.ID, string(kind))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var body struct{ Value, Message string }
			if json.Unmarshal([]byte(r.Body), &body) != nil || body.Value == "" {
				continue
			}
			c := StatusChange{
				TS: r.Ts, Entity: strings.TrimPrefix(r.Scope, string(kind)+":"), App: kind == index.KindAppStatus,
				Status: body.Value, Message: body.Message, Source: StatusRPC, SpanID: r.SpanID,
			}
			if r.Origin == "bootstrap" {
				c.Source = StatusBootstrap
			}
			all = append(all, c)
		}
	}
	for _, sp := range s.spans {
		if sp.Service != recording.ServiceOps || sp.Name != "status-set" || sp.Attrs["kind"] != recording.OpsTool || sp.Attrs["status"] == "" {
			continue
		}
		c := StatusChange{
			TS: sp.Start, Entity: sp.Unit, Status: sp.Attrs["status"], Message: sp.Attrs["message"],
			Source: StatusSet, SpanID: sp.SpanID,
		}
		if sp.Attrs["app"] == "true" {
			c.Entity, c.App = strings.Split(sp.Unit, "/")[0], true // the index keeps the unit, not the app
		}
		if rc, err := strconv.Atoi(sp.Attrs["rc"]); err == nil && rc != 0 {
			c.Failed, c.RC = true, rc
		}
		if c.Entity != "" {
			all = append(all, c)
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].TS.Before(all[j].TS) })
	held := map[string]StatusChange{} // by app-ness and entity: the status each holds
	out := all[:0]
	for _, c := range all {
		key := strconv.FormatBool(c.App) + c.Entity
		if prev, ok := held[key]; ok && !c.Failed && prev.Status == c.Status && prev.Message == c.Message {
			continue
		}
		if !c.Failed {
			held[key] = c
		}
		out = append(out, c)
	}
	return out, nil
}

// RecordingEnd is when the recording ended, or the last moment it caught while
// it is still being written: what the last status of a unit held until.
func (s *Source) RecordingEnd() time.Time {
	if !s.Recording.Ended.IsZero() {
		return s.Recording.Ended
	}
	end := s.Recording.Started
	for _, sp := range s.spans {
		if sp.End.After(end) {
			end = sp.End
		}
		if sp.Start.After(end) {
			end = sp.Start
		}
	}
	return end
}
