# How to ask a recording questions

Use this guide to find a hook of a recording that went wrong or cost a lot, and read the code and logs behind it, with `juju-lens inspect`. It answers in short text, so that you, or an AI agent with a shell, can ask for what you need. `inspect events` lists every kind of event, most of them hooks.

To let an AI agent do this, install the skill that comes with `juju-lens` into the directory your agent reads skills from, for example `juju-lens skills install --dir ~/.claude/skills`. It describes this path and what the numbers mean, and matches the commands of the binary that installs it.

## Prerequisites

- `juju-lens` installed. See [install](../../README.md#install).
- A recording made with `--attach unit`, the default, for costs, profiles and traces.
- The recording doesn't need an index. `inspect` builds it the first time and says so; it can take a while for a large recording.
- `jq`, for the last step.

The examples use a recording of an `opentelemetry-collector-k8s` unit, at `./rec`. Your span IDs will differ. To try the commands without a controller, [generate a synthetic recording](generate-a-synthetic-recording.md) with `juju-lens synth ops --output ./rec` and use its path; only the `ops` scenario has stack samples, and its span IDs differ from the ones shown here.

## Start with the summary

`summary` says when the recording was taken and with what, how many events each unit ran and how they ended, the workload status each unit last held, the slowest events, and the hooks that used the most CPU in the charm's code (excerpt):

```bash
juju-lens inspect summary ./rec
```

```text
recording ./rec, model expt, controller k8s
captured 2026-11-11 17:54:31 → 18:03:18 UTC, recorded with --attach unit
135 events, 531 log lines; ended: retried 4, clean 131

units:
  alertmanager/0      21 events, 1 not clean, last status active since 17:54:40
  grafana/0           36 events, 1 not clean, last status blocked "Missing relation: ingress" since 17:58:12

next: juju-lens inspect events ./rec --fail problem
      juju-lens inspect status ./rec
```

Each unit line ends with the last workload status the unit took, its message and when it took it. A unit that is not `active` adds the `inspect status` line to `next:`; a unit the recording holds no status for has no suffix. Add `--unit`, `--since` or `--until` to summarize part of it: the status shown is the one the unit held at `--until`, or at the end of the recording, even if it took it before `--since`.

## List the hooks that cost the most

Rank the events by the CPU the charm's code used. Add `--unit` and `--name` to narrow them down, and use `--sort mem` for the hooks that took the most memory, or `--sort duration` for the longest:

```bash
juju-lens inspect events ./rec --name config-changed --sort cpu --limit 5
```

The list shows each event's duration, CPU, and the memory its stacks saw taken, with the ID of its span (excerpt):

```text
TIME (UTC)    UNIT       EVENT           OUTCOME  DURATION  CPU    MEMORY TAKEN  SPAN
23:25:58.352  otelcol/0  config-changed  clean    3.9s      137ms  37MB          e39d3d6c60330477

1 event
next: juju-lens inspect event ./rec e39d3d6c60330477
      juju-lens inspect profile ./rec --span e39d3d6c60330477
```

To list only the events that went wrong, pass `--fail problem`. Every list says how many events it shows of how many, and `--skip` shows the next ones.

## Add the costs up

To see which observer, event, unit or application costs the most over a whole recording, rather than hook by hook, use `costs`:

```bash
juju-lens inspect costs ./rec --sort mem --limit 5
juju-lens inspect costs ./rec --by app
```

Each group has its CPU, wall time, the memory its stacks saw taken, and how many hooks and calls it adds up. The `next:` line gives the span of the group's costliest call, for `profile --span`.

## Read one hook

Pass the span ID to `event`:

```bash
juju-lens inspect event ./rec e39d3d6c60330477
```

It prints why the hook failed, the statuses it set, what the charm did in it, and its heaviest stacks. Use `--section` to print only some of that, for example `--section statuses,stacks`.

## Find the code behind the time

Open the profile of the hook. Without a view, it shows the functions with the most time in their own code:

```bash
juju-lens inspect profile ./rec --span e39d3d6c60330477 --detail charm --order total
```

`--detail charm` shows only the charm's code, and `--order total` puts first the functions with the most time in them and in what they called (excerpt):

```text
SELF   SELF%  TOTAL  TOTAL%  FUNCTION
1.1s   28%    3.2s   82%     OpenTelemetryCollectorK8sCharm._reconcile (src/charm.py:101)
0.0ms  0%     3.2s   82%     OpenTelemetryCollectorK8sCharm.__init__ (src/charm.py:93)
1.8s   47%    1.8s   47%     refresh_certs (src/charm.py:46)
534ms  14%    534ms  14%     (importing Python modules)
```

To see what one of them called, give `peek` part of its name:

```bash
juju-lens inspect profile ./rec --span e39d3d6c60330477 peek _reconcile
```

For the whole call tree, use `tree`. To scope a profile to charm init or one observer, pass its span ID to `--span`. The `stacks` view prints the span each stack ran in, with its ID, and `juju-lens inspect event ./rec <span-id> --section costs` lists them.

## Hand the stacks to a flame graph tool

`stacks --folded` prints every stack of the scope as folded stacks, one per line, which flame graph tools read and `grep` searches:

```bash
juju-lens inspect profile ./rec --unit grafana --metric cpu stacks --folded > grafana.folded
grep compress grafana.folded | head -3
```

Each line is `unit;event;span;frame;…;frame value`, outermost frame first, with the value in microseconds for wall time and CPU, or in bytes for memory taken.

## Find where memory went

Weigh the profile by memory instead of time:

```bash
juju-lens inspect profile ./rec --span e39d3d6c60330477 --metric mem tree
```

The tree shows the memory taken by each function and the ones it called. It counts growth between two samples, so it shows where memory was taken, not where it was held. [How to trace a charm's memory spike to its code](trace-a-memory-spike.md) follows a spike through the viewer.

## See when in the hook it happened

`trace` lays the hook out along time, with the functions of the charm's code under each span, and `memory` says when memory grew and what ran then:

```bash
juju-lens inspect trace ./rec e39d3d6c60330477 --min-duration 50ms
juju-lens inspect memory ./rec e39d3d6c60330477
```

The trace starts like this (excerpt):

```text
   START     TOOK      CPU   MEMORY  SPAN OR FUNCTION
   0.0ms     3.9s             +70MB  config-changed  · exit 0
   543ms     3.2s             +19MB    OpenTelemetryCollectorK8sCharm.__init__ (charm.py:93)  · 82% of the hook
   545ms     3.2s     88ms    +19MB      OpenTelemetryCollectorK8sCharm._reconcile (charm.py:101)
```

A hook that was retried ran in more than one process; `--attempt 2` traces the second.

## Read the logs around it

List the log lines about a hook, with `*` before the source of the ones the index tied to it by its span ID:

```bash
juju-lens inspect logs ./rec --span e39d3d6c60330477 --window 5s
```

Filter logs further with `--unit`, `--level`, `--grep` and the time bounds. `--grep` finds lines containing a text, ignoring case; it is not a regular expression. For alternatives or a pattern, use `--grep-regex` instead:

```bash
juju-lens inspect logs ./rec --unit grafana/0 --grep-regex 'revision|store|snap'
```

## See what status a unit is in

A unit stuck in `blocked` or `waiting` has no failed hook, so every hook ended clean and `events --fail problem` finds nothing; `summary` shows the status on the unit's line, and `status` lists the workload status of each unit and application over time, with the whole message, and says what each ended with and for how long:

```bash
juju-lens inspect status ./rec --unit grafana
```

```text
grafana/0 (unit)  last: blocked "Missing relation: ingress", held 4m12s since 11:08:38.250
  TIME          SOURCE      STATUS       HOOK              MESSAGE
  11:04:20.100  bootstrap   maintenance  -                 installing
  11:08:38.250  status-set  blocked      e39d3d6c60330477  Missing relation: ingress
```

The header says what the list is made of: the status at the start of the recording, then each `status-set` the charm called with `--attach unit`, or each status the unit agent reported with `--attach host`. It cannot show a state Juju sets, such as `error`, in a recording made without `--attach host`, and a charm without ops sets none. A `status-set` marked `FAILED` returned an error and did not change the status. Take the span ID in the `HOOK` column to `trace` or `logs --span` for what the hook did when it set the status.

## See what happened before a failure

When a test timed out, or a unit went wrong, the question is what happened in the minutes before. `events`, `status` and `logs` each answer a third of it; `timeline` merges them: hooks, workload status changes and log lines at `WARNING`, `ERROR` and `CRITICAL`, in time order, with a kind and a unit on each row:

```bash
juju-lens inspect timeline ./rec --until 11:08:50 --limit 20
```

```text
TIME (UTC)    KIND    UNIT       TEXT
11:08:30.100  hook    grafana/0  update-status (clean, 1.2s)
11:08:38.250  status  grafana/0  blocked: Missing relation: ingress
11:08:44.020  log     grafana/0  ERROR ingress relation not ready
11:08:49.900  hook    grafana/0  update-status (errored, 2.1s)
```

Each time is one `--since` and `--until` take, so a time copied from a row narrows the next call. `--level info,warning,error,critical` lists info lines too (`--level` is a set of levels, as for `logs`), `--unit` limits it to a unit or application, and `--limit` and `--skip` page through it. The `next:` lines take a hook to `event` and `trace`, the first log line to `logs --around`, and the first status to `status`. Lines of the k8s containers have no level and are not listed; the header says how many there are, and `inspect logs` lists them when it is given no `--level`.

## Compare two hooks or two recordings

`diff` lists the functions whose cost changed the most, per hook. Compare two hooks of a recording, with the span IDs from `events`:

```bash
juju-lens inspect diff ./rec --span-a e39d3d6c60330477 --span-b <other-span-id>
```

Or compare the same hook in a recording from before and after a change to the charm:

```bash
juju-lens inspect diff ./before ./after --unit otelcol --name config-changed --metric mem
```

The table starts with the totals of each side, then lists each function (excerpt):

```text
A      B      CHANGE  FUNCTION
580ms  1.7s   +1.2s   SocketIO.readinto (socket.py)
450ms  1.1s   +630ms  dump (yaml/__init__.py)
```

## If a command finds nothing

A recording with several models needs `--model`. A recording made with `--attach host` alone, or with `--profile=false`, has events but no stack samples, so `profile` stops with an error that says so and `costs` lists nothing; `memory` and `trace` need a hook recorded with `--attach unit` and stop the same way. `logs` prints `no log lines match` when the recording holds none.

## Use JSON

Every command takes `--json`. For example, to pick the span of the costliest hook in a script:

```bash
juju-lens inspect events ./rec --sort cpu --limit 1 --json | jq -r '.events[0].span_id'
```

For every flag and field, see the [command line reference](../reference/cli.md#inspect).
