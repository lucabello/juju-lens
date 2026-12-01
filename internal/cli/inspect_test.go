package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lucabello/juju-lens/internal/index"
	"github.com/lucabello/juju-lens/internal/inspect"
	"github.com/lucabello/juju-lens/internal/query"
	"github.com/lucabello/juju-lens/internal/recording"
	"github.com/lucabello/juju-lens/internal/synth"
)

// opsRecording is the synthetic unit-only recording: six hooks of two otelcol
// units, profiled, one errored and one retried.
func opsRecording(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := runSynth(context.Background(), synth.ScenarioOps, synthFlags{output: dir, model: "default"}); err != nil {
		t.Fatalf("runSynth: %v", err)
	}
	return dir
}

// runInspect runs `juju-lens inspect ...` and returns stdout and stderr.
func runInspect(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	root := newRootCmd(BuildInfo{Version: "test"})
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(append([]string{"inspect"}, args...))
	err = root.Execute()
	return out.String(), errb.String(), err
}

func TestInspectEventsFiltersAndRanks(t *testing.T) {
	dir := opsRecording(t)

	var list inspect.EventList
	out, _, err := runInspect(t, "events", dir, "--json", "--sort", "cpu")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	if list.Total != 6 || len(list.Events) != 6 {
		t.Fatalf("total %d, %d rows; want the 6 hooks", list.Total, len(list.Events))
	}
	for i := 1; i < len(list.Events); i++ {
		if list.Events[i].CPUMS > list.Events[i-1].CPUMS {
			t.Errorf("--sort cpu: row %d has %.0f ms after %.0f ms", i, list.Events[i].CPUMS, list.Events[i-1].CPUMS)
		}
	}
	if !list.Events[0].Profiled || list.Events[0].TopFrame == "" {
		t.Errorf("the costliest hook has no cost: %+v", list.Events[0])
	}

	out, _, err = runInspect(t, "events", dir, "--json", "--fail", "problem", "--unit", "otelcol/0")
	if err != nil {
		t.Fatal(err)
	}
	list = inspect.EventList{}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 || list.Events[0].Fail != "retried" || list.Events[0].Unit != "otelcol/0" {
		t.Errorf("--fail problem --unit otelcol/0: %+v, want the one retried hook", list.Events)
	}
}

// A hook not flagged failed or retried reads "clean" in text, which would
// otherwise show "none" as if the outcome were unknown. JSON and --fail none
// keep their documented value, and --fail clean is the same filter.
func TestInspectCleanOutcome(t *testing.T) {
	dir := opsRecording(t)
	total := func(args ...string) (n int, fails map[string]bool) {
		out, _, err := runInspect(t, append([]string{"events", dir, "--json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var list inspect.EventList
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			t.Fatal(err)
		}
		fails = map[string]bool{}
		for _, e := range list.Events {
			fails[e.Fail] = true
		}
		return list.Total, fails
	}
	nNone, failsNone := total("--fail", "none")
	nClean, failsClean := total("--fail", "clean")
	if nNone == 0 || nNone != nClean || len(failsNone) != 1 || !failsNone["none"] || !failsClean["none"] {
		t.Errorf("--fail none: %d %v, --fail clean: %d %v; want the same hooks, each with fail %q", nNone, failsNone, nClean, failsClean, "none")
	}

	text, _, err := runInspect(t, "events", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, " clean ") || strings.Contains(text, " none ") {
		t.Errorf("events text should say clean, not none:\n%s", text)
	}
	sum, _, err := runInspect(t, "summary", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum, "clean ") || strings.Contains(sum, "none ") {
		t.Errorf("summary text should say clean, not none:\n%s", sum)
	}
}

// A list says how much it left out and how to see the rest, and what to run
// next, so an agent that reads only its output finds the way on.
func TestInspectEventsBoundsItsOutput(t *testing.T) {
	dir := opsRecording(t)
	out, _, err := runInspect(t, "events", dir, "--limit", "2", "--skip", "1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"showing 2-3 of 6 events; --skip 3 for more", "next: juju-lens inspect event " + dir, "inspect profile " + dir + " --span "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "otelcol/"); n != 2 {
		t.Errorf("%d event rows, want 2:\n%s", n, out)
	}
}

func TestInspectRejectsValuesThatMatchNothing(t *testing.T) {
	dir := opsRecording(t)
	for _, tc := range [][]string{
		{"events", dir, "--fail", "broken"},
		{"events", dir, "--sort", "size"},
		{"event", dir, "no-such-span"},
		{"profile", dir, "--metric", "bytes"},
		{"profile", dir, "peek"},
	} {
		if _, _, err := runInspect(t, tc...); err == nil {
			t.Errorf("inspect %v: want an error", tc)
		}
	}
}

func TestInspectEventSectionsAndInnerSpans(t *testing.T) {
	dir := opsRecording(t)
	var list inspect.EventList
	out, _, _ := runInspect(t, "events", dir, "--json", "--sort", "cpu", "--limit", "1")
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	id := list.Events[0].SpanID

	full, _, err := runInspect(t, "event", dir, id)
	if err != nil {
		t.Fatal(err)
	}
	only, _, err := runInspect(t, "event", dir, id, "--section", "statuses")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full, "top stacks by wall time") || strings.Contains(only, "top stacks") {
		t.Errorf("--section statuses should drop the stacks:\nfull:\n%s\nonly:\n%s", full, only)
	}

	// The span id of an observer, as a profile prints it, leads to its hook.
	prof, _, err := runInspect(t, "profile", dir, "--span", id, "stacks", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var pj inspect.ProfileJSON
	if err := json.Unmarshal([]byte(prof), &pj); err != nil {
		t.Fatal(err)
	}
	inner := pj.Stacks[0].SpanID
	if inner == id {
		t.Fatalf("stack span %s is the event itself", inner)
	}
	out, _, err = runInspect(t, "event", dir, inner)
	if err != nil || !strings.Contains(out, "is inside this hook") {
		t.Errorf("inspect event of an inner span: %v\n%s", err, out)
	}
}

func TestInspectProfileViews(t *testing.T) {
	dir := opsRecording(t)

	var top inspect.ProfileJSON
	out, _, err := runInspect(t, "profile", dir, "--json", "--unit", "otelcol/0", "--order", "total")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &top); err != nil {
		t.Fatal(err)
	}
	if len(top.Functions) == 0 || top.Samples == 0 {
		t.Fatalf("empty profile: %+v", top)
	}
	for i := 1; i < len(top.Functions); i++ {
		if top.Functions[i].Total > top.Functions[i-1].Total {
			t.Errorf("--order total: %s (%.0f) after %s (%.0f)", top.Functions[i].Function, top.Functions[i].Total,
				top.Functions[i-1].Function, top.Functions[i-1].Total)
		}
	}

	// peek names what called a function and what it called, and a name that
	// matches several functions is refused with the candidates.
	out, _, err = runInspect(t, "profile", dir, "peek", "_reconcile", "--unit", "otelcol/0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"called by:", "calls:", "__init__"} {
		if !strings.Contains(out, want) {
			t.Errorf("peek lacks %q:\n%s", want, out)
		}
	}
	if _, _, err := runInspect(t, "profile", dir, "peek", "readinto", "--unit", "otelcol/0"); err != nil {
		t.Errorf("peek of a function with one match: %v", err)
	}
	if _, _, err := runInspect(t, "profile", dir, "peek", "_", "--unit", "otelcol/0"); err == nil || !strings.Contains(err.Error(), "matches") {
		t.Errorf("peek of an ambiguous name: %v", err)
	}

	// The memory view says what it counts.
	out, _, err = runInspect(t, "profile", dir, "--metric", "mem", "tree", "--unit", "otelcol/0")
	if err != nil || !strings.Contains(out, "not where it was held") || !strings.Contains(out, "compress") {
		t.Errorf("memory tree: %v\n%s", err, out)
	}
}

// A hook without samples says why there is no profile, rather than printing
// an empty table.
func TestInspectProfileWithoutSamples(t *testing.T) {
	dir := t.TempDir()
	if err := runSynth(context.Background(), synth.ScenarioTrivial, synthFlags{output: dir, model: "default"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := runInspect(t, "profile", dir)
	if err == nil || !strings.Contains(err.Error(), "--attach unit") {
		t.Fatalf("want an error pointing at --attach unit, got %v", err)
	}
}

// inspect reads recordings the other commands would refuse: with no index,
// or an index from an older juju-lens. It builds the index and says so.
func TestInspectIndexesWhenNeeded(t *testing.T) {
	dir := opsRecording(t)
	layout := recording.NewLayout(dir)

	if err := os.Remove(layout.IndexDB()); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := runInspect(t, "events", dir, "--limit", "1")
	if err != nil {
		t.Fatalf("no index: %v", err)
	}
	if !strings.Contains(errOut, "has no index") || !strings.Contains(out, "otelcol/") {
		t.Errorf("no index: notice %q, output %q", errOut, out)
	}
	if v, ok := index.StoredSchemaVersion(layout.IndexDB()); !ok || v != index.SchemaVersion {
		t.Errorf("after indexing: schema %d, ok=%v", v, ok)
	}

	_, errOut, _ = runInspect(t, "events", dir, "--limit", "1")
	if strings.Contains(errOut, "indexing") {
		t.Errorf("a current index was rebuilt: %q", errOut)
	}

	db, err := index.Open(layout.IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`UPDATE meta SET value = '3' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, errOut, err = runInspect(t, "events", dir, "--limit", "1"); err != nil || !strings.Contains(errOut, "index of schema 3") {
		t.Errorf("old schema: err %v, notice %q", err, errOut)
	}
}

func TestInspectLeavesALiveRecordersIndexAlone(t *testing.T) {
	dir := opsRecording(t)
	layout := recording.NewLayout(dir)
	db, err := index.Open(layout.IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.SQL().Exec(`UPDATE meta SET value = '3' WHERE key = 'schema_version'`)
	db.Close()
	if err := recording.WritePidFile(layout.PidFile(), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	defer recording.RemovePidFile(layout.PidFile())
	// The index is of an old schema, but a recorder is writing it: leave it.
	if _, errOut, _ := runInspect(t, "events", dir, "--limit", "1"); strings.Contains(errOut, "indexing") {
		t.Errorf("rebuilt the index of a recording that is being written: %q", errOut)
	}
}

// A recording the user can't write to, with no index, can't be indexed in
// place; the error says what to do instead of a bare permission error.
func TestInspectExplainsAnUnwritableRecording(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir := opsRecording(t)
	if err := os.Remove(recording.NewLayout(dir).IndexDB()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	_, _, err := runInspect(t, "events", dir)
	if err == nil || !strings.Contains(err.Error(), "can't write there to index it") || !strings.Contains(err.Error(), "juju-lens index") {
		t.Fatalf("want an explanation, got %v", err)
	}
}

// A packed recording is not read in place; the error says how to unpack it,
// and other paths that are not recordings keep the plain message.
func TestInspectHintsAtTarForAPackedRecording(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"rec.tar.gz", "rec.tgz"} {
		path := filepath.Join(tmp, name)
		if err := os.WriteFile(path, []byte("not read"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := runInspect(t, "summary", path)
		if err == nil || !strings.Contains(err.Error(), "tar -xzf "+name) {
			t.Errorf("%s: want the tar -xzf hint, got %v", name, err)
		}
	}
	// A time of day needs the manifest of the recording, which a packed one
	// has none to read; the hint wins over the manifest error.
	packed := filepath.Join(tmp, "rec.tar.gz")
	for _, args := range [][]string{
		{"events", packed, "--since", "11:08:38"},
		{"status", packed, "--until", "11:08:38"},
		{"logs", packed, "--around", "11:08:38"},
	} {
		_, _, err := runInspect(t, args...)
		if err == nil || !strings.Contains(err.Error(), "tar -xzf rec.tar.gz") || strings.Contains(err.Error(), "needs the recording's start date") {
			t.Errorf("%v: want the tar -xzf hint, got %v", args, err)
		}
	}
	for _, path := range []string{tmp, filepath.Join(tmp, "missing.tar.gz")} {
		_, _, err := runInspect(t, "summary", path)
		if err == nil || !strings.Contains(err.Error(), "is this a juju-lens recording") || strings.Contains(err.Error(), "tar -xzf") {
			t.Errorf("%s: want the plain message, got %v", path, err)
		}
	}
}

// fixtureRecording copies a lab recording of the tap's records, which has no
// manifest, and gives it one.
func fixtureRecording(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "recording", "testdata", "ops", name))); err != nil {
		t.Fatal(err)
	}
	man := recording.New("juju-lens", "test", "", name)
	man.Finalize(recording.EndReasonSynth)
	if err := man.Save(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The memory of a hook says how the process and the containers moved, and
// names the observer and the code running at the biggest jump.
func TestInspectMemoryNamesTheCodeThatTookIt(t *testing.T) {
	dir := fixtureRecording(t, "cost-k8s")
	var list inspect.EventList
	out, _, err := runInspect(t, "events", dir, "--json", "--name", "config-changed")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Events) == 0 {
		t.Fatalf("events: %v %s", err, out)
	}
	out, _, err = runInspect(t, "memory", dir, list.Events[0].SpanID, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rep inspect.MemoryReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	rows := map[string]inspect.MemoryRow{}
	for _, r := range rep.Rows {
		rows[r.Name] = r
	}
	if hp := rows["hook process"]; hp.HighestBytes < hp.BeforeBytes+50<<20 {
		t.Errorf("hook process %+v: the lab hook grew by about 70 MB", hp)
	}
	if _, ok := rows["charm container"]; !ok {
		t.Errorf("no charm container row: %+v", rep.Rows)
	}
	found := false
	for _, j := range rep.Jumps {
		if j.Series == "hook process" && strings.Contains(j.During, "observer") && strings.Contains(strings.Join(j.Code, " "), "compress") {
			found = true
		}
	}
	if !found {
		t.Errorf("no hook process jump in an observer, in compress: %+v", rep.Jumps)
	}
	text, _, _ := runInspect(t, "memory", dir, list.Events[0].SpanID)
	if !strings.Contains(text, "code: compress") || !strings.Contains(text, "next: juju-lens inspect profile") {
		t.Errorf("text lacks the code or the next step:\n%s", text)
	}
}

// A recording of the host side only has no memory readings; the error says
// where they come from.
func TestInspectMemoryWithoutUnitCapture(t *testing.T) {
	dir := t.TempDir()
	if err := runSynth(context.Background(), synth.ScenarioTrivial, synthFlags{output: dir, model: "default"}); err != nil {
		t.Fatal(err)
	}
	out, _, _ := runInspect(t, "events", dir, "--json", "--limit", "1")
	var list inspect.EventList
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Events) == 0 {
		t.Fatalf("events: %v", err)
	}
	if _, _, err := runInspect(t, "memory", dir, list.Events[0].SpanID); err == nil || !strings.Contains(err.Error(), "--attach unit") {
		t.Errorf("want an error pointing at --attach unit, got %v", err)
	}
}

// The trace of a hook nests its spans and functions, leaves short rows out
// unless asked, and says which process of a retried hook it shows.
func TestInspectTrace(t *testing.T) {
	dir := fixtureRecording(t, "cost-k8s")
	var list inspect.EventList
	out, _, _ := runInspect(t, "events", dir, "--json", "--name", "config-changed")
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Events) == 0 {
		t.Fatalf("events: %v", err)
	}
	id := list.Events[0].SpanID

	var compact, full inspect.TraceReport
	for _, tc := range []struct {
		args []string
		into *inspect.TraceReport
	}{{[]string{"trace", dir, id, "--json", "--limit", "1000"}, &compact}, {[]string{"trace", dir, id, "--json", "--all", "--limit", "1000"}, &full}} {
		out, _, err := runInspect(t, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(out), tc.into); err != nil {
			t.Fatal(err)
		}
	}
	if len(compact.Rows) == 0 || len(full.Rows) <= len(compact.Rows) {
		t.Errorf("%d rows compact, %d with --all: --all should show more", len(compact.Rows), len(full.Rows))
	}
	var init, reconcile int
	for i, r := range compact.Rows {
		if r.Kind == "init" || strings.Contains(r.Label, "__init__") {
			init = i + 1
		}
		if strings.Contains(r.Label, "_reconcile") {
			reconcile = i + 1
			if r.Depth <= compact.Rows[max(init-1, 0)].Depth {
				t.Errorf("_reconcile at depth %d isn't under init at depth %d", r.Depth, compact.Rows[max(init-1, 0)].Depth)
			}
		}
	}
	if init == 0 || reconcile <= init {
		t.Errorf("want init, then _reconcile under it; got rows %+v", compact.Rows[:min(6, len(compact.Rows))])
	}

	out, _, _ = runInspect(t, "trace", dir, id, "--depth", "1", "--limit", "5")
	if !strings.Contains(out, "next: juju-lens inspect memory") {
		t.Errorf("no next step:\n%s", out)
	}
	if _, _, err := runInspect(t, "trace", dir, id, "--attempt", "2"); err == nil || !strings.Contains(err.Error(), "ran in 1 process") {
		t.Errorf("--attempt 2 of a one-process hook: %v", err)
	}
}

func TestInspectLogsFiltersAndCorrelates(t *testing.T) {
	dir := t.TempDir()
	if err := runSynth(context.Background(), synth.ScenarioTrivial, synthFlags{output: dir, model: "default"}); err != nil {
		t.Fatal(err)
	}
	logs := func(args ...string) inspect.LogList {
		t.Helper()
		out, _, err := runInspect(t, append([]string{"logs", dir, "--json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var l inspect.LogList
		if err := json.Unmarshal([]byte(out), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}

	all := logs()
	if all.Total != 13 {
		t.Fatalf("total %d, want the synthetic recording's 13 lines", all.Total)
	}
	for i := 1; i < len(all.Logs); i++ {
		if all.Logs[i].TS.Before(all.Logs[i-1].TS) {
			t.Fatalf("line %d is before line %d", i, i-1)
		}
	}
	if g := logs("--unit", "grafana"); g.Total == 0 || g.Total >= all.Total {
		t.Errorf("--unit grafana: %d of %d lines", g.Total, all.Total)
	} else {
		for _, r := range g.Logs {
			if !strings.HasPrefix(r.Unit, "grafana/") {
				t.Errorf("--unit grafana returned a line of %q", r.Unit)
			}
		}
	}
	if d := logs("--level", "debug"); d.Total == 0 || d.Logs[0].Level != "DEBUG" {
		t.Errorf("--level debug: %+v", d.Logs)
	}
	if r := logs("--grep", "RECONCILING"); r.Total == 0 || !strings.Contains(r.Logs[0].Body, "Reconciling") {
		t.Errorf("--grep ignoring case: %+v", r.Logs)
	}
	// --grep is text: `|` and `.*` are literal characters there.
	if r := logs("--grep", "install|start"); r.Total != 0 {
		t.Errorf("--grep install|start matched as a regex: %+v", r.Logs)
	}
	if r := logs("--grep-regex", "INSTALL|start"); r.Total != 3 {
		t.Errorf("--grep-regex INSTALL|start: %d lines, want the two install hooks and the start hook: %+v", r.Total, r.Logs)
	}
	if r := logs("--grep", "ran.*hook"); r.Total != 0 {
		t.Errorf("--grep ran.*hook matched as a regex: %+v", r.Logs)
	}
	if r := logs("--grep-regex", "ran.*hook"); r.Total == 0 {
		t.Errorf("--grep-regex ran.*hook found nothing")
	}
	if _, _, err := runInspect(t, "logs", dir, "--grep", "a", "--grep-regex", "b"); err == nil || !strings.Contains(err.Error(), "--grep and --grep-regex") {
		t.Errorf("--grep with --grep-regex: %v", err)
	}
	if _, _, err := runInspect(t, "logs", dir, "--grep-regex", "(unclosed"); err == nil || !strings.Contains(err.Error(), "--grep-regex") || !strings.Contains(err.Error(), "missing closing )") {
		t.Errorf("invalid --grep-regex: %v", err)
	}
	if p := logs("--limit", "2", "--skip", "1"); len(p.Logs) != 2 || p.Skip != 1 || p.Logs[0].TS != all.Logs[1].TS {
		t.Errorf("--limit 2 --skip 1: %+v", p)
	}
	if l := logs("--last", "3"); len(l.Logs) != 3 || l.Skip != all.Total-3 || l.Logs[0].TS != all.Logs[all.Total-3].TS || l.Logs[2].TS != all.Logs[all.Total-1].TS {
		t.Errorf("--last 3: %+v", l)
	}
	if l := logs("--last", "100"); len(l.Logs) != all.Total || l.Skip != 0 {
		t.Errorf("--last 100 of %d lines: %+v", all.Total, l)
	}
	if g := logs("--unit", "grafana", "--last", "2"); len(g.Logs) != 2 || !strings.HasPrefix(g.Logs[1].Unit, "grafana/") {
		t.Errorf("--unit grafana --last 2: %+v", g.Logs)
	}
	if out, _, _ := runInspect(t, "logs", dir, "--last", "3"); !strings.Contains(out, "showing 11-13 of 13 log lines; the first 10 left out, --limit 10 shows them") {
		t.Errorf("--last footer:\n%s", out)
	}
	if _, _, err := runInspect(t, "logs", dir, "--last", "3", "--skip", "1"); err == nil || !strings.Contains(err.Error(), "--last and --skip") {
		t.Errorf("--last with --skip: %v", err)
	}

	// The lines about an event are those near its hook, from its unit.
	var ev inspect.EventList
	out, _, _ := runInspect(t, "events", dir, "--json", "--unit", "grafana/0", "--name", "install")
	if err := json.Unmarshal([]byte(out), &ev); err != nil || len(ev.Events) == 0 {
		t.Fatalf("events: %v", err)
	}
	about := logs("--span", ev.Events[0].SpanID)
	if about.Total == 0 || about.Event != "grafana/0 install" {
		t.Fatalf("--span: %+v", about)
	}
	for _, r := range about.Logs {
		if r.Unit != "grafana/0" || r.Matched == "" {
			t.Errorf("--span returned %+v", r)
		}
	}
	for _, bad := range [][]string{{"--source", "syslog"}, {"--since", "yesterday"}, {"--span", "nope"}} {
		if _, _, err := runInspect(t, append([]string{"logs", dir}, bad...)...); err == nil {
			t.Errorf("inspect logs %v: want an error", bad)
		}
	}
}

func TestInspectDiffNamesTheFunctionsThatChanged(t *testing.T) {
	dir := opsRecording(t)
	diff := func(args ...string) inspect.Diff {
		t.Helper()
		out, _, err := runInspect(t, append([]string{"diff", "--json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var d inspect.Diff
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	// Two hooks of one recording: the retried config-changed took about
	// three times the time of the first, in the same functions.
	d := diff(dir, "--span-a", "7bfdb120d1995d97", "--span-b", "5ea2a76a77e2a8be")
	if d.A.Hooks != 1 || d.B.Hooks != 1 || len(d.Functions) == 0 {
		t.Fatalf("diff: %+v", d)
	}
	top := d.Functions[0]
	if top.Delta <= 0 || top.B <= top.A {
		t.Errorf("biggest change %+v: the second hook is the slower", top)
	}
	for i := 1; i < len(d.Functions); i++ {
		if abs(d.Functions[i].Delta) > abs(d.Functions[i-1].Delta) {
			t.Errorf("row %d changed more than row %d", i, i-1)
		}
	}

	// A recording against itself changes nothing, per hook, whatever the
	// scope's size.
	same := diff(dir, dir, "--unit", "otelcol/0", "--name", "config-changed")
	if same.Total != 0 || same.A.Hooks != 2 {
		t.Errorf("a recording against itself: %d functions differ, %d hooks", same.Total, same.A.Hooks)
	}
	if _, _, err := runInspect(t, "diff", dir); err == nil || !strings.Contains(err.Error(), "--span-a") {
		t.Errorf("one recording needs two spans: %v", err)
	}
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func TestInspectSummaryScopes(t *testing.T) {
	dir := opsRecording(t)
	all, _, err := runInspect(t, "summary", dir)
	if err != nil {
		t.Fatal(err)
	}
	one, _, err := runInspect(t, "summary", dir, "--unit", "otelcol/1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(all, "6 events") || !strings.Contains(one, "2 events,") || strings.Contains(one, "otelcol/0") {
		t.Errorf("--unit otelcol/1 should summarize its 2 events only:\n%s", one)
	}
	for _, want := range []string{"errored 1, retried 1", "slowest events:", "most CPU in the charm's code", "next: juju-lens inspect events"} {
		if !strings.Contains(all, want) {
			t.Errorf("summary lacks %q:\n%s", want, all)
		}
	}
	// A unit-only recording has no settle markers; it must not claim its
	// units never reached idle.
	if strings.Contains(strings.ToLower(all), "idle") {
		t.Errorf("summary talks about idleness:\n%s", all)
	}
	var js inspect.Summary
	jout, _, err := runInspect(t, "summary", dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(jout), &js); err != nil || js.Events != 6 || len(js.Units) != 2 || js.Outcomes["retried"] != 1 {
		t.Errorf("summary --json: %v %+v", err, js)
	}
}

// Flags that can't be used together, or that mean nothing alone, are
// refused instead of being ignored.
func TestInspectRefusesFlagsThatWouldBeIgnored(t *testing.T) {
	dir := opsRecording(t)
	var list inspect.EventList
	out, _, _ := runInspect(t, "events", dir, "--json", "--limit", "1")
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	id := list.Events[0].SpanID
	for _, tc := range [][]string{
		{"logs", dir, "--window", "5s"},
		{"logs", dir, "--span", id, "--around", "2026-07-03T14:30:20Z"},
		{"logs", dir, "--level", "loud"},
		{"trace", dir, id, "--attempt", "0"},
	} {
		if _, _, err := runInspect(t, tc...); err == nil {
			t.Errorf("inspect %v: want an error", tc)
		}
	}
	// --limit 0 shows every row of a trace.
	var tr inspect.TraceReport
	out, _, err := runInspect(t, "trace", dir, id, "--json", "--all", "--limit", "0")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &tr); err != nil || len(tr.Rows) != tr.Total {
		t.Errorf("--limit 0: %d rows of %d (%v)", len(tr.Rows), tr.Total, err)
	}
}

// costs adds up what the details files of the events say, grouped as asked.
func TestInspectCostsSumTheHooks(t *testing.T) {
	dir := opsRecording(t)
	src, err := query.OpenSource(dir, "default")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var want, wantMem float64
	obs := map[string]float64{}
	for _, ev := range src.Events(query.Options{}) {
		for _, c := range src.Detail(ev).Costs {
			want += c.CPUMS
			wantMem += float64(c.StackMemGrowthBytes)
			obs[c.Name] += c.CPUMS
		}
	}
	costs := func(args ...string) inspect.CostList {
		t.Helper()
		out, _, err := runInspect(t, append([]string{"costs", dir, "--json", "--limit", "0"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var l inspect.CostList
		if err := json.Unmarshal([]byte(out), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	sum := func(l inspect.CostList) (cpu, mem float64) {
		for _, r := range l.Costs {
			cpu += r.CPUMS
			mem += float64(r.MemTaken)
		}
		return
	}
	for _, by := range []string{"observer", "event", "unit", "app"} {
		l := costs("--by", by)
		if cpu, mem := sum(l); abs(cpu-want) > 0.01 || abs(mem-wantMem) > 1 {
			t.Errorf("--by %s adds up to %.1f ms and %.0f bytes, the details files to %.1f and %.0f", by, cpu, mem, want, wantMem)
		}
	}
	l := costs("--by", "observer")
	for _, r := range l.Costs {
		if r.Kind != "init" && abs(r.CPUMS-obs[r.Name]) > 0.01 {
			t.Errorf("observer %s: %.1f ms, details say %.1f", r.Name, r.CPUMS, obs[r.Name])
		}
	}
	for i := 1; i < len(l.Costs); i++ {
		if l.Costs[i].CPUMS > l.Costs[i-1].CPUMS {
			t.Errorf("row %d has more CPU than row %d", i, i-1)
		}
	}
	if a := costs("--by", "app"); len(a.Costs) != 1 || a.Costs[0].Name != "otelcol" {
		t.Errorf("--by app: %+v", a.Costs)
	}
	if _, _, err := runInspect(t, "costs", dir, "--by", "span"); err == nil {
		t.Error("an unknown --by should fail")
	}
}

// The folded stacks hold every sampled stack, outermost frame first, with a
// value that adds up to the profile's total for the metric, largest first.
func TestInspectFoldedStacks(t *testing.T) {
	dir := opsRecording(t)
	var pj inspect.ProfileJSON
	pout, _, err := runInspect(t, "profile", dir, "--json", "--detail", "all", "--limit", "100000", "--metric", "cpu")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(pout), &pj); err != nil {
		t.Fatal(err)
	}
	var self float64
	for _, f := range pj.Functions {
		self += f.Self
	}

	out, _, err := runInspect(t, "profile", dir, "stacks", "--folded", "--metric", "cpu", "--limit", "0")
	if err != nil {
		t.Fatal(err)
	}
	var total, prev int64 = 0, 1 << 62
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i, l := range lines {
		at := strings.LastIndexByte(l, ' ')
		n, err := strconv.ParseInt(l[at+1:], 10, 64)
		if at < 0 || err != nil {
			t.Fatalf("line %d isn't 'stack value': %q", i+1, l)
		}
		if frames := strings.Split(l[:at], ";"); len(frames) < 4 || !strings.HasPrefix(frames[0], "otelcol/") {
			t.Errorf("line %d: want unit;event;span;frames, got %q", i+1, l)
		}
		if n > prev {
			t.Errorf("line %d has %d after %d: not largest first", i+1, n, prev)
		}
		prev, total = n, total+n
	}
	if d := float64(total)*1000 - self; d > 1000*float64(len(lines)) || d < -1000*float64(len(lines)) {
		t.Errorf("folded values add up to %d µs, the profile's self CPU to %.0f ns", total, self)
	}

	// The stack that took the most memory is the dashboard compression.
	mem, _, err := runInspect(t, "profile", dir, "stacks", "--folded", "--metric", "mem", "--limit", "1")
	if err != nil || !strings.Contains(mem, "LZMABase64.compress") {
		t.Errorf("the heaviest memory stack: %v\n%s", err, mem)
	}
	// One hook, by span id, and the flag's conditions.
	var ev inspect.EventList
	eout, _, _ := runInspect(t, "events", dir, "--json", "--sort", "cpu", "--limit", "1")
	_ = json.Unmarshal([]byte(eout), &ev)
	one, _, err := runInspect(t, "profile", dir, "--span", ev.Events[0].SpanID, "stacks", "--folded")
	if err != nil || len(one) == 0 || len(strings.Split(strings.TrimSpace(one), "\n")) >= len(lines)*2 {
		t.Errorf("--span with --folded: %v", err)
	}
	for _, bad := range [][]string{{"profile", dir, "--folded"}, {"profile", dir, "top", "--folded"}, {"profile", dir, "stacks", "--folded", "--json"}} {
		if _, _, err := runInspect(t, bad...); err == nil {
			t.Errorf("inspect %v: want an error", bad)
		}
	}
}

// An empty scope says so, and the next commands keep the scope; a list with
// nothing in it is empty in JSON, not null.
func TestInspectEmptyScopes(t *testing.T) {
	dir := opsRecording(t)
	out, _, err := runInspect(t, "summary", dir, "--unit", "nosuch")
	if err != nil || !strings.Contains(out, "scope: --unit nosuch") || !strings.Contains(out, "0 events, 0 log lines\n") || strings.Contains(out, "ended:") || !strings.Contains(out, "events "+dir+" --unit nosuch --fail problem") {
		t.Errorf("summary of nothing: %v\n%s", err, out)
	}
	jout, _, err := runInspect(t, "costs", dir, "--unit", "nosuch", "--json")
	if err != nil || !strings.Contains(jout, `"costs": []`) {
		t.Errorf("costs of nothing in JSON: %v\n%s", err, jout)
	}
	stacks, _, err := runInspect(t, "profile", dir, "stacks", "--limit", "2")
	if err != nil || !strings.Contains(stacks, "showing 2 of ") {
		t.Errorf("stacks view doesn't say how many it left out: %v\n%s", err, stacks)
	}
}

// nextLines are the commands a report suggests: the "next:" line and the
// lines that continue it.
func nextLines(out string) []string {
	var cmds []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "juju-lens inspect") && (strings.HasPrefix(l, "next:") || strings.HasPrefix(strings.TrimSpace(l), "juju-lens inspect")) {
			cmds = append(cmds, l)
		}
	}
	return cmds
}

// With several models and no --model, the error lists each one with its span
// and unit counts, so the model under test can be told from the controller's;
// a model with no spans is listed with zeros.
func TestInspectMultiModelErrorListsCounts(t *testing.T) {
	dir := opsRecording(t)
	db, err := index.Open(recording.NewLayout(dir).IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	defaultID, err := db.UpsertModel("default")
	if err != nil {
		t.Fatal(err)
	}
	defaultSpans, err := db.Spans(defaultID)
	if err != nil {
		t.Fatal(err)
	}
	defaultUnits := map[string]bool{}
	for _, sp := range defaultSpans {
		if sp.Unit != "" {
			defaultUnits[sp.Unit] = true
		}
	}
	base := defaultSpans[0].Start
	// Three spans in two units, and one with no unit that counts as a span only.
	for i, unit := range []string{"app/0", "app/0", "app/1", ""} {
		err := db.InsertSpan(recording.SpanRow{
			TraceID: "aa", SpanID: "0" + strconv.Itoa(i+1), Model: "controller",
			Start: base, End: base.Add(1), Name: "rpc", Unit: unit,
			Attrs: map[string]string{},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.UpsertModel("empty"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	_, _, err = runInspect(t, "summary", dir)
	if err == nil {
		t.Fatal("no --model on a multi-model recording succeeded")
	}
	want := "recording has multiple models: " +
		"controller (4 spans, 2 units), " +
		"default (" + strconv.Itoa(len(defaultSpans)) + " spans, " + strconv.Itoa(len(defaultUnits)) + " units), " +
		"empty (0 spans, 0 units); pass --model"
	if err.Error() != want {
		t.Errorf("error = %q\nwant    %q", err, want)
	}
}

// A recording of several models can't be read without --model, so every
// command a report suggests carries the model the report was about; with one
// model the suggestions stay as they were.
func TestInspectNextCommandsCarryTheModel(t *testing.T) {
	dir := fixtureRecording(t, "cost-k8s")
	var list inspect.EventList
	out, _, err := runInspect(t, "events", dir, "--json", "--name", "config-changed")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list.Events) == 0 {
		t.Fatalf("events: %v %s", err, out)
	}
	model, id := list.Model, list.Events[0].SpanID
	someProfiled := ""
	for _, e := range list.Events {
		if e.Profiled {
			someProfiled = e.SpanID
			break
		}
	}
	if someProfiled == "" {
		t.Fatal("the fixture has no profiled hook")
	}

	cmds := map[string][]string{
		"events":  {"events", dir},
		"event":   {"event", dir, someProfiled},
		"costs":   {"costs", dir},
		"memory":  {"memory", dir, id},
		"trace":   {"trace", dir, id},
		"summary": {"summary", dir, "--unit", list.Events[0].Unit, "--since", "2000-01-01T00:00:00Z"},
		"top":     {"profile", dir},
		"span":    {"profile", dir, "--span", someProfiled},
	}
	single := map[string]string{}
	for name, args := range cmds {
		out, _, err := runInspect(t, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(nextLines(out)) == 0 {
			t.Fatalf("%s prints no next: line:\n%s", name, out)
		}
		if strings.Contains(out, "--model") {
			t.Errorf("%s, one model, mentions --model:\n%s", name, out)
		}
		single[name] = out
	}

	db, err := index.Open(recording.NewLayout(dir).IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertModel("other"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, args := range cmds {
		out, _, err := runInspect(t, append(args, "--model", model)...)
		if err != nil {
			t.Fatalf("%s with two models: %v", name, err)
		}
		for _, l := range nextLines(out) {
			if !strings.Contains(l, " --model "+model) {
				t.Errorf("%s: next command lacks --model %s: %s", name, model, l)
			}
		}
		if got, want := len(nextLines(out)), len(nextLines(single[name])); got != want {
			t.Errorf("%s: %d next commands with two models, %d with one", name, got, want)
		}
	}
	// Following a suggestion works as pasted.
	out, _, err = runInspect(t, "summary", dir, "--model", model)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range nextLines(out) {
		args := strings.Fields(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(l, "next:")), "juju-lens inspect"))
		if _, _, err := runInspect(t, args...); err != nil {
			t.Errorf("%q: %v", l, err)
		}
	}
}

// summary's logs suggestion filters like the others, by --unit and the time
// window; --name and --fail are not logs flags and stay out.
func TestInspectSummaryLogsNextCarriesTheScope(t *testing.T) {
	dir := opsRecording(t)
	out, _, err := runInspect(t, "summary", dir, "--unit", "otelcol/1", "--since", "2000-01-01T00:00:00Z", "--until", "2100-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	want := "juju-lens inspect logs " + dir + " --unit otelcol/1 --since 2000-01-01T00:00:00Z --until 2100-01-01T00:00:00Z --level error,warning"
	if !strings.Contains(out, want) {
		t.Errorf("want %q in:\n%s", want, out)
	}
}

// recordingStartedAt is an empty recording directory whose manifest says it
// started at the given time, enough for a time of day to be resolved against.
func recordingStartedAt(t *testing.T, started string) string {
	t.Helper()
	dir := t.TempDir()
	m := recording.New("juju-lens", "test", "", "ctrl")
	var err error
	if m.Started, err = time.Parse(time.RFC3339, started); err != nil {
		t.Fatal(err)
	}
	if err := m.Save(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestParseWhen(t *testing.T) {
	dir := recordingStartedAt(t, "2026-10-22T23:59:58.400Z")
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		v    string
		end  bool
		want time.Time
	}{
		{"2026-10-22T11:08:38Z", false, at("2026-10-22T11:08:38Z")},
		{"2026-10-22T11:08:38Z", true, at("2026-10-22T11:08:38Z")},
		{"", true, time.Time{}},
		{"23:59:59", false, at("2026-10-22T23:59:59Z")},
		{"23:59:58", false, at("2026-10-22T23:59:58Z")},
		// Before the start, so past midnight.
		{"00:00:01.250", false, at("2026-10-23T00:00:01.25Z")},
		{"00:00:00", false, at("2026-10-23T00:00:00Z")},
		{"23:59:57.999", false, at("2026-10-23T23:59:57.999Z")},
		// An upper bound reaches the end of what it names.
		{"23:59:59.250", true, at("2026-10-22T23:59:59.250999999Z")},
		{"23:59:59.5", true, at("2026-10-22T23:59:59.599999999Z")},
		{"23:59:59", true, at("2026-10-22T23:59:59.999999999Z")},
		{"00:00:01.250", true, at("2026-10-23T00:00:01.250999999Z")},
	} {
		got, err := parseWhen("until", c.v, dir, c.end)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("parseWhen(%q, end=%v) = %v, %v; want %v", c.v, c.end, got, err, c.want)
		}
	}
	for _, bad := range []string{"yesterday", "11:08", "25:00:00", "11:08:38 UTC", "2026-10-22"} {
		_, err := parseWhen("since", bad, dir, false)
		if err == nil || !strings.Contains(err.Error(), "--since") || !strings.Contains(err.Error(), "want RFC3339 (2026-10-22T11:08:38Z) or a time of day as printed in listings, 11:08:38[.000] UTC") {
			t.Errorf("parseWhen(%q): %v", bad, err)
		}
	}
}

func TestInspectTimeOfDayBounds(t *testing.T) {
	dir := t.TempDir()
	if err := runSynth(context.Background(), synth.ScenarioTrivial, synthFlags{output: dir, model: "default", startTime: "2026-10-22T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	logs := func(args ...string) inspect.LogList {
		t.Helper()
		out, _, err := runInspect(t, append([]string{"logs", dir, "--json", "--limit", "0"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var l inspect.LogList
		if err := json.Unmarshal([]byte(out), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	all := logs()

	const layout = "15:04:05.000"
	// Each row, copied from a listing as printed, is found again by
	// --since and --until with its own time, even when its time has more
	// than a millisecond in it.
	for _, row := range all.Logs {
		printed := row.TS.UTC().Format(layout)
		got := logs("--since", printed, "--until", printed)
		found := false
		for _, r := range got.Logs {
			if r.TS.UTC().Format(layout) != printed {
				t.Errorf("--since/--until %s returned a line printed %s", printed, r.TS.UTC().Format(layout))
			}
			found = found || r.TS.Equal(row.TS)
		}
		if !found {
			t.Errorf("--until %s lacks the line printed with that time: %+v", printed, got.Logs)
		}
	}
	last := all.Logs[len(all.Logs)-1].TS.UTC()
	if got := logs("--until", last.Format(layout)); got.Total != all.Total {
		t.Errorf("--until the last line's printed time: %d of %d lines", got.Total, all.Total)
	}
	if got := logs("--since", last.Format("15:04:05")); got.Total == 0 || got.Total == all.Total {
		t.Errorf("--since %s: %d of %d lines", last.Format("15:04:05"), got.Total, all.Total)
	}
	if around := logs("--around", last.Format(layout), "--window", "1ms"); around.Total == 0 {
		t.Errorf("--around the last line's printed time found nothing")
	}

	// The summary and events take them too, and a bad value is refused
	// naming the forms.
	if _, _, err := runInspect(t, "summary", dir, "--since", last.Format(layout)); err != nil {
		t.Errorf("summary --since a time of day: %v", err)
	}
	if _, _, err := runInspect(t, "events", dir, "--until", "soon"); err == nil || !strings.Contains(err.Error(), "time of day as printed in listings") {
		t.Errorf("events --until soon: %v", err)
	}
}

// statusRecording is a recording of one model holding the statuses of
// grafana/0 and grafana as the index would: a bootstrap snapshot of each at the
// start, then status-set spans of the charm, at seconds after the start. The
// recording ends a minute in.
func statusRecording(t *testing.T) string {
	t.Helper()
	start := time.Date(2026, 10, 22, 11, 0, 0, 0, time.UTC)
	dir := recordingStartedAt(t, start.Format(time.RFC3339))
	if err := runIndex(dir, nil); err != nil {
		t.Fatal(err)
	}
	m, err := recording.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.Ended, m.AttachMode = start.Add(time.Minute), "unit"
	if err := m.Save(dir); err != nil {
		t.Fatal(err)
	}
	db, err := index.Open(recording.NewLayout(dir).IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	body := func(status, msg string) string {
		b, _ := json.Marshal(map[string]any{"value": status, "message": msg, "since": start})
		return string(b)
	}
	if err := db.InsertBootstrapSnapshot("default", start, "unit-status", "unit-status:grafana/0", body("maintenance", "installing")); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertBootstrapSnapshot("default", start, "app-status", "app-status:grafana", body("active", "")); err != nil {
		t.Fatal(err)
	}
	const long = "Missing relation: ingress. Integrate grafana with an ingress provider, then wait for it to publish its URL"
	for i, s := range []struct {
		at              int
		app             string
		status, msg, rc string
	}{
		{10, "false", "blocked", long, "0"},
		{20, "false", "blocked", long, "0"}, // the same again
		{30, "false", "active", "", "0"},
		{40, "false", "blocked", "never taken", "1"},
		{50, "true", "waiting", "for the ingress", "0"},
	} {
		sp := recording.SpanRow{
			TraceID: "aa", SpanID: "0" + strconv.Itoa(i+1), Name: "status-set", Service: recording.ServiceOps, Model: "default",
			App: "grafana", Unit: "grafana/0", Start: start.Add(time.Duration(s.at) * time.Second),
			Attrs: map[string]string{"kind": recording.OpsTool, "status": s.status, "message": s.msg, "app": s.app, "rc": s.rc},
		}
		sp.End = sp.Start.Add(5 * time.Millisecond)
		if err := db.InsertSpan(sp); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A unit blocked on a missing relation has no failed hook, so only its status
// says what is wrong. status lists the changes with the whole message, drops
// a status that repeats the one before, flags a status-set that failed, and
// says what each unit ended with and for how long.
func TestInspectStatusTimeline(t *testing.T) {
	dir := statusRecording(t)
	const long = "Missing relation: ingress. Integrate grafana with an ingress provider, then wait for it to publish its URL"

	var l inspect.StatusList
	out, _, err := runInspect(t, "status", dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		t.Fatal(err)
	}
	var unit []string
	for _, c := range l.Changes {
		if c.Entity == "grafana/0" {
			unit = append(unit, c.Source+" "+c.Status+" "+c.Message)
			if c.Failed != (c.RC != 0) {
				t.Errorf("failed %v with rc %d: %+v", c.Failed, c.RC, c)
			}
		}
	}
	want := []string{
		"bootstrap maintenance installing",
		"status-set blocked " + long, // whole, once
		"status-set active ",
		"status-set blocked never taken", // rc 1
	}
	if strings.Join(unit, "\n") != strings.Join(want, "\n") {
		t.Errorf("grafana/0 changes:\n%s\nwant:\n%s", strings.Join(unit, "\n"), strings.Join(want, "\n"))
	}
	if l.Total != 6 || len(l.Changes) != 6 {
		t.Errorf("total %d, %d rows; want the unit's 4 changes and the application's 2: %+v", l.Total, len(l.Changes), l.Changes)
	}
	var lastUnit inspect.StatusLast
	for _, s := range l.Last {
		if s.Entity == "grafana/0" {
			lastUnit = s
		}
	}
	// The failed status-set did not change the status; active held from 30s to the end.
	if lastUnit.Status != "active" || lastUnit.HeldMS != 30000 {
		t.Errorf("last status of grafana/0: %+v, want active held 30000 ms", lastUnit)
	}

	text, _, err := runInspect(t, "status", dir, "--limit", "0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"recorded with", "shows:", "cannot show:",
		"grafana/0 (unit)  last: active, held 30s since 11:00:30.000",
		long,
		"blocked FAILED",
		"6 status changes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, long) != 1 {
		t.Errorf("the repeated blocked status is listed twice:\n%s", text)
	}

	paged, _, err := runInspect(t, "status", dir, "--limit", "4")
	if err != nil || !strings.Contains(paged, "showing 1-4 of 6 status changes; --skip 4 for more") {
		t.Errorf("--limit 4: %v\n%s", err, paged)
	}

	// --unit picks a unit or the application; --since keeps the status the unit
	// came into the window with in its last line.
	out, _, err = runInspect(t, "status", dir, "--json", "--unit", "grafana", "--since", "11:00:35")
	if err != nil {
		t.Fatal(err)
	}
	l = inspect.StatusList{}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		t.Fatal(err)
	}
	if len(l.Changes) != 2 || l.Changes[0].Entity != "grafana" || l.Changes[0].Status != "waiting" || l.Changes[1].Failed != true {
		t.Errorf("--unit grafana --since 11:00:35: %+v, want the application's waiting and the unit's failed status-set", l.Changes)
	}
	out, _, err = runInspect(t, "status", dir, "--json", "--until", "11:00:25")
	if err != nil {
		t.Fatal(err)
	}
	l = inspect.StatusList{}
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		t.Fatal(err)
	}
	for _, s := range l.Last {
		if s.Entity == "grafana/0" && (s.Status != "blocked" || s.HeldMS/1000 != 15) {
			t.Errorf("--until 11:00:25: %+v, want blocked, held 15 s up to --until", s)
		}
	}
}

// summary says what each unit's workload status was when the scope ended, so a
// unit blocked with every hook clean is visible, and points at status. A unit
// with no status data prints as before. --until moves the end of the scope.
func TestInspectSummaryUnitStatus(t *testing.T) {
	dir := opsRecording(t)
	var base inspect.Summary
	out, _, err := runInspect(t, "summary", dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &base); err != nil {
		t.Fatal(err)
	}
	if len(base.Units) != 2 || base.Units[0].Status != "active" || base.Units[1].Status != "active" || base.Units[0].Since == nil {
		t.Fatalf("units %+v, want two active ones with a since", base.Units)
	}
	if text, _, _ := runInspect(t, "summary", dir); strings.Contains(text, "inspect status") || !strings.Contains(text, "last status active since") {
		t.Errorf("all units active: want a status suffix and no pointer to status:\n%s", text)
	}

	// A third unit that ran hooks and has no status at all: the hooks of
	// otelcol/1, copied.
	model, unit := "default", base.Units[0].Unit
	db, err := index.Open(recording.NewLayout(dir).IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.UpsertModel(model)
	if err != nil {
		t.Fatal(err)
	}
	spans, err := db.Spans(id)
	if err != nil {
		t.Fatal(err)
	}
	var end time.Time
	for _, sp := range spans {
		if sp.End.After(end) {
			end = sp.End
		}
		if sp.Unit == "otelcol/1" && sp.Name != "status-set" {
			sp.SpanID, sp.Unit, sp.App = "9"+sp.SpanID[1:], "ghost/0", "ghost"
			if err := db.InsertSpan(sp); err != nil {
				t.Fatal(err)
			}
		}
	}
	// otelcol/0 goes blocked a minute after the last span, then active again.
	blockedAt, activeAt := end.Add(time.Minute), end.Add(time.Hour)
	for i, c := range []struct {
		at      time.Time
		status  string
		message string
	}{{blockedAt, "blocked", "Missing relation: ingress"}, {activeAt, "active", ""}} {
		sp := recording.SpanRow{
			TraceID: "aa", SpanID: "0" + strconv.Itoa(i+1), Name: "status-set", Service: recording.ServiceOps, Model: model,
			App: "otelcol", Unit: unit, Start: c.at, End: c.at.Add(time.Millisecond),
			Attrs: map[string]string{"kind": recording.OpsTool, "status": c.status, "message": c.message, "rc": "0"},
		}
		if err := db.InsertSpan(sp); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// The scope ends while otelcol/0 is blocked: the status held at its end.
	until := blockedAt.Add(time.Second).UTC().Truncate(time.Second)
	text, _, err := runInspect(t, "summary", dir, "--until", until.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`last status blocked "Missing relation: ingress" since ` + blockedAt.UTC().Format("15:04:05"),
		"inspect status " + dir + " --until " + until.Format("2006-01-02T15:04:05Z"),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("summary --until while blocked lacks %q:\n%s", want, text)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "ghost/0") && strings.Contains(line, "last status") {
			t.Errorf("a unit without status data has one: %q", line)
		}
	}

	// Without --until it is the last status of the recording.
	var sum inspect.Summary
	out, _, err = runInspect(t, "summary", dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &sum); err != nil {
		t.Fatal(err)
	}
	if len(sum.Units) != 3 {
		t.Fatalf("units %+v, want ghost/0, otelcol/0 and otelcol/1", sum.Units)
	}
	if u := sum.Units[1]; u.Unit != "otelcol/0" || u.Status != "active" || u.Since == nil || !u.Since.Equal(activeAt) || u.Events != base.Units[0].Events || u.Problems != base.Units[0].Problems {
		t.Errorf("otelcol/0: %+v, want active since %s, the counts unchanged", u, activeAt)
	}
	if u := sum.Units[0]; u.Unit != "ghost/0" || u.Status != "" || u.Since != nil || strings.Contains(out, "0001-01-01") {
		t.Errorf("ghost/0: %+v, want no status fields:\n%s", u, out)
	}
}

// A synthetic recording made without --start has the manifest times of its
// data, not of the day it was made: a time of day copied from a listing finds
// the same row, and what a status held lasts until the end of the data, not
// until now.
func TestInspectSynthManifestTimes(t *testing.T) {
	for _, sc := range []synth.Scenario{synth.ScenarioOps, synth.ScenarioTrivial} {
		t.Run(string(sc), func(t *testing.T) {
			dir := t.TempDir()
			if err := runSynth(context.Background(), sc, synthFlags{output: dir, model: "default"}); err != nil {
				t.Fatal(err)
			}
			m, err := recording.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := m.Started.Format("2006-01-02"); got != "2026-07-03" || !m.Ended.After(m.Started) || m.Ended.Sub(m.Started) > time.Hour {
				t.Errorf("manifest %v → %v, want the day and the hour of the default start", m.Started, m.Ended)
			}
			if s := m.Sources[0]; !s.Started.Equal(m.Started) || !s.Stopped.Equal(m.Ended) {
				t.Errorf("source %v → %v, want the manifest's %v → %v", s.Started, s.Stopped, m.Started, m.Ended)
			}

			out, _, err := runInspect(t, "events", dir, "--json", "--limit", "0")
			if err != nil {
				t.Fatal(err)
			}
			var evs inspect.EventList
			if err := json.Unmarshal([]byte(out), &evs); err != nil || len(evs.Events) == 0 {
				t.Fatalf("events: %v, %s", err, out)
			}
			at := evs.Events[len(evs.Events)-1].TS.UTC().Format("15:04:05.000")
			out, _, err = runInspect(t, "events", dir, "--json", "--since", at, "--until", at)
			if err != nil {
				t.Fatal(err)
			}
			var got inspect.EventList
			if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Events) == 0 {
				t.Errorf("events --since %s --until %[1]s found nothing: %v\n%s", at, err, out)
			}

			out, _, err = runInspect(t, "status", dir, "--json")
			if err != nil {
				t.Fatal(err)
			}
			var st inspect.StatusList
			if err := json.Unmarshal([]byte(out), &st); err != nil || len(st.Last) == 0 {
				t.Fatalf("status: %v, %s", err, out)
			}
			for _, l := range st.Last {
				if l.HeldMS > time.Hour.Milliseconds() {
					t.Errorf("%s held %d ms, want within the recording's hour", l.Entity, l.HeldMS)
				}
			}
		})
	}
}

// timelineRecording is the ops recording with what it lacks of the other two
// kinds of row: a status-set under the errored update-status hook of
// otelcol/1, and log lines of three levels from two units, one without a
// level.
func timelineRecording(t *testing.T) (dir string, hook inspect.EventRow) {
	t.Helper()
	dir = opsRecording(t)
	src, err := query.OpenSource(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	list, err := inspect.ListEvents(src, inspect.EventsQuery{Scope: inspect.Scope{Units: []string{"otelcol/1"}, Fail: []string{"errored"}}})
	if err != nil || len(list.Events) != 1 {
		t.Fatalf("the errored hook of otelcol/1: %v, %+v", err, list.Events)
	}
	hook = list.Events[0]
	ev, ok := src.Event(hook.SpanID)
	if !ok || len(ev.OpsSpans) == 0 {
		t.Fatalf("event %s has no ops spans", hook.SpanID)
	}
	root := ev.OpsSpans[0]
	src.Close()

	db, err := index.Open(recording.NewLayout(dir).IndexDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := hook.TS.Add(time.Second)
	if err := db.InsertSpan(recording.SpanRow{
		TraceID: "aa", SpanID: "5e7", ParentSpanID: root, Name: "status-set", Service: recording.ServiceOps, Model: "default",
		App: "otelcol", Unit: "otelcol/1", Start: at, End: at.Add(5 * time.Millisecond),
		Attrs: map[string]string{"kind": recording.OpsTool, "status": "blocked", "message": "no endpoint to send to", "rc": "0"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, l := range []struct {
		after       time.Duration
		unit, level string
		msg, source string
	}{
		{2, "otelcol/1", "WARNING", "exporter failed", "debug-log"},
		{3, "otelcol/0", "ERROR", "queue full\nsecond line", "debug-log"},
		{4, "otelcol/1", "INFO", "routine chatter", "debug-log"},
		{5, "otelcol/0", "", "container started", "k8s"},
	} {
		if err := db.InsertLog(recording.LogRecord{
			Model: "default", Ts: hook.TS.Add(l.after * time.Second), Entity: "unit-" + strings.ReplaceAll(l.unit, "/", "-"),
			Unit: l.unit, Level: l.level, Message: l.msg, Source: l.source,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return dir, hook
}

// timeline answers what happened before a failure from one list: hooks,
// status changes and warning-and-above log lines interleaved by time, each
// with its kind and unit, bounded like the other lists, with --level widening
// the log lines, and with the times it prints accepted by --since and --until.
func TestInspectTimeline(t *testing.T) {
	dir, hook := timelineRecording(t)
	timeline := func(args ...string) inspect.Timeline {
		t.Helper()
		out, _, err := runInspect(t, append([]string{"timeline", dir, "--json", "--limit", "0"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var tl inspect.Timeline
		if err := json.Unmarshal([]byte(out), &tl); err != nil {
			t.Fatal(err)
		}
		return tl
	}
	summary := func(tl inspect.Timeline) []string {
		var out []string
		for _, r := range tl.Rows {
			out = append(out, r.Kind+" "+r.Unit)
		}
		return out
	}

	tl := timeline()
	if got := strings.Join(tl.Levels, ","); got != "WARNING,ERROR,CRITICAL" || tl.Counts != (inspect.TimelineCounts{Hooks: 6, Status: 4, Logs: 2}) || tl.Total != 12 {
		t.Errorf("default timeline: levels %s, counts %+v, total %d", got, tl.Counts, tl.Total)
	}

	for i := 1; i < len(tl.Rows); i++ {
		if tl.Rows[i].TS.Before(tl.Rows[i-1].TS) {
			t.Errorf("rows %d and %d are out of order: %v, %v", i-1, i, tl.Rows[i-1].TS, tl.Rows[i].TS)
		}
	}
	// From the errored hook on: the hook, the status its charm set, then the
	// two warning-and-above lines; the info line and the line without a level
	// are not in it.
	from := timeline("--since", hook.TS.UTC().Format("15:04:05.000"), "--until", hook.TS.Add(9*time.Second).UTC().Format("15:04:05.000"))
	want := "hook otelcol/1,status otelcol/1,log otelcol/1,log otelcol/0"
	if got := strings.Join(summary(from), ","); got != want {
		t.Errorf("rows from the errored hook: %s, want %s", got, want)
	}
	if r := from.Rows[0]; r.Text != "update-status (errored, 2.1s)" || r.SpanID != hook.SpanID {
		t.Errorf("hook row: %+v", r)
	}
	if r := from.Rows[1]; r.Text != "blocked: no endpoint to send to" || r.SpanID != hook.SpanID {
		t.Errorf("status row: %+v, want the status and the hook it was set in", r)
	}
	if r := from.Rows[3]; r.Level != "ERROR" || r.Text != "queue full\nsecond line" {
		t.Errorf("log row: %+v", r)
	}

	// --level is a set of levels, as for logs: only those are listed, not
	// the levels above them. The unit scope picks the application's rows too.
	if info := timeline("--level", "info"); info.Counts.Logs != 1 || info.Total != 11 || strings.Join(info.Levels, ",") != "INFO" {
		t.Errorf("--level info: %+v, levels %v, want only the info line", info.Counts, info.Levels)
	}
	if wide := timeline("--level", "info", "--level", "WARNING"); wide.Counts.Logs != 2 || wide.Total != 12 || strings.Join(wide.Levels, ",") != "INFO,WARNING" {
		t.Errorf("--level info --level WARNING: %+v, levels %v, want 2 log lines", wide.Counts, wide.Levels)
	}
	if narrow := timeline("--level", "error"); narrow.Counts.Logs != 1 {
		t.Errorf("--level error: %+v, want 1 log line", narrow.Counts)
	}
	one := timeline("--unit", "otelcol/1", "--level", "info,warning,debug")
	for _, r := range one.Rows {
		if r.Unit != "otelcol/1" && r.Unit != "otelcol" {
			t.Errorf("--unit otelcol/1 returned %+v", r)
		}
	}
	if one.Counts.Logs != 2 {
		t.Errorf("--unit otelcol/1 --level debug: %+v, want its warning and info lines", one.Counts)
	}
	if _, _, err := runInspect(t, "timeline", dir, "--level", "loud"); err == nil || !strings.Contains(err.Error(), "unknown --level") {
		t.Errorf("--level loud: %v", err)
	}

	if tl.NoLevel != 1 {
		t.Errorf("default timeline: %d log lines without a level, want the 1 k8s line", tl.NoLevel)
	}

	// The time printed in a row is accepted by --since and --until.
	row := from.Rows[2]
	at := row.TS.UTC().Format("15:04:05.000")
	exact := timeline("--since", at, "--until", at)
	if got := strings.Join(summary(exact), ","); got != "log otelcol/1" {
		t.Errorf("--since/--until %s: %s", at, got)
	}

	// Text: a table with kind and unit, the bound and what it left out, and
	// commands into each kind that work as pasted.
	text, _, err := runInspect(t, "timeline", dir, "--since", hook.TS.UTC().Format("15:04:05.000"), "--limit", "3")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{
		"TIME (UTC)    KIND    UNIT       TEXT",
		"hook    otelcol/1  update-status (errored, 2.1s)",
		"status  otelcol/1  blocked: no endpoint to send to",
		"log     otelcol/1  WARNING exporter failed",
		"showing 1-3 of 5 timeline rows; --skip 3 for more",
		"in all: 2 hooks, 1 status changes, 2 log lines",
		"1 log lines without a level not shown; inspect logs lists them (without --level)",
		"shows: hooks, workload status changes, and log lines at WARNING, ERROR, CRITICAL",
	} {
		if !strings.Contains(text, w) {
			t.Errorf("text lacks %q:\n%s", w, text)
		}
	}
	next := nextLines(text)
	if len(next) != 4 {
		t.Fatalf("next lines: %q", next)
	}
	for i, prefix := range []string{"inspect event", "inspect trace", "inspect logs", "inspect status"} {
		if !strings.Contains(next[i], prefix) {
			t.Errorf("next line %d: %q, want %s", i, next[i], prefix)
		}
		args := strings.Fields(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(next[i], "next:")), "juju-lens inspect"))
		if _, _, err := runInspect(t, args...); err != nil {
			t.Errorf("%q: %v", next[i], err)
		}
	}
	if !strings.Contains(next[1], hook.SpanID) {
		t.Errorf("trace next line %q, want the hook that set the status, %s", next[1], hook.SpanID)
	}
	// What the timeline leaves out is true of logs: the line without a level
	// is listed without --level, and not with it.
	logsOut, _, err := runInspect(t, "logs", dir, "--json", "--source", "k8s")
	if err != nil || !strings.Contains(logsOut, "container started") {
		t.Errorf("logs lacks the line without a level: %v\n%s", err, logsOut)
	}
	if lv, _, err := runInspect(t, "logs", dir, "--json", "--level", "trace,debug,info,warning,error,critical"); err != nil || strings.Contains(lv, "container started") {
		t.Errorf("logs --level lists the line without a level: %v\n%s", err, lv)
	}
	if rest, _, err := runInspect(t, "timeline", dir, "--limit", "3", "--skip", "10"); err != nil || !strings.Contains(rest, "showing 11-12 of 12 timeline rows") {
		t.Errorf("--skip 10: %v\n%s", err, rest)
	}
	if none, _, err := runInspect(t, "timeline", dir, "--unit", "nosuch"); err != nil || !strings.Contains(none, "no timeline rows match") {
		t.Errorf("--unit nosuch: %v\n%s", err, none)
	}
}
