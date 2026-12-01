---
name: investigate-a-recording
description: Investigate a juju-lens recording of a Juju model: find the hooks that failed or cost the most CPU, memory or time, and the charm code, logs and memory behind them. Use when given a recording directory or a packed recording (.tar.gz) from juju-lens, or asked why a charm is slow, uses memory, or a hook failed.
---

# Investigate a juju-lens recording

A recording is a directory made by `juju-lens record`. `juju-lens inspect` answers questions about it as short text. Run it, rather than reading files under the recording. A packed recording (`.tar.gz`, from `juju-lens export`) is extracted first with `tar -xzf`; the first `inspect` command on a recording builds its index and says so.

Every list is bounded, says how much it left out (`--skip`, `--limit`), and ends with `next:` lines naming the command to run next. Every command takes `--json`. `juju-lens inspect --help` lists the commands.

## Path

1. `juju-lens inspect summary <recording>`: when it was taken, how many events each unit ran and how they ended, each unit's last workload status with its message and since-time (the status held at `--until`, or at the end), the slowest events, the hooks with the most CPU. When a unit's last status is not `active`, a `next:` line points at `inspect status` (step 5). A recording with several models needs `--model`.
2. Pick the hooks: `juju-lens inspect events <recording> --fail problem` for hooks that errored or retried; `--sort cpu`, `--sort mem` or `--sort duration` to rank; `--unit`, `--name config-changed`, `--since`, `--until` to narrow (RFC 3339, or a time of day as listings print it, such as `11:08:38.250`, UTC). Each line ends with a span ID.
3. Sum over hooks: `juju-lens inspect costs <recording>` adds up charm init and observers by observer (the default), `--by event`, `--by unit` or `--by app`, sorted by `--sort cpu`, `mem` or `duration`.
4. Go into one hook with its span ID:
   - `juju-lens inspect event <recording> <span-id>`: why it failed, what it did, its heaviest stacks.
   - `juju-lens inspect trace <recording> <span-id>`: what ran when, with the charm's functions under each span.
   - `juju-lens inspect memory <recording> <span-id>`: how memory moved around the hook, the biggest jumps and the observer and code running at each.
   - `juju-lens inspect profile <recording> --span <span-id>`: the functions the time went to; views `top` (default), `peek <function>`, `tree` and `stacks`; `--metric wall|cpu|mem`; `--detail charm` for the charm's own code only; `--order total` to rank by what a function called too.
   - `juju-lens inspect logs <recording> --span <span-id>`: the log lines about the hook; filter logs by `--unit`, `--level`, `--grep` (a case-insensitive substring, not a regex) or `--grep-regex` (a case-insensitive regular expression, such as `revision|store|snap`; not with `--grep`), `--since`, `--until`; `--last N` shows the final N lines, for what came last before a failure.
5. A unit that is blocked or waiting has no failed hook: `juju-lens inspect status <recording>` lists the workload status of each unit and application over time with the whole message, what each ended with and how long it held; `--unit`, `--since`, `--until`. Its header says what it covers: the status at the start, then each `status-set` the charm called (`--attach unit`) or status the unit agent reported (`--attach host`); it cannot show Juju-set states such as `error` without `--attach host`, nor any change for a charm without ops. A `FAILED` row is a status-set that returned an error and did not change the status. The `HOOK` span ID goes to `trace` or `logs --span`.
6. What happened before a failure or a timeout: `juju-lens inspect timeline <recording> --until <time>` merges hooks, workload status changes and log lines at `WARNING`, `ERROR` and `CRITICAL` in one time order, each row with its kind and unit; `--level info,warning,error,critical` picks the log levels, as for `logs` (only those listed), `--unit`, `--since`, `--until`, `--limit`, `--skip`. Times print as `11:08:38.250` (UTC), which `--since` and `--until` take. Its `next:` lines go to `event`, `trace`, `logs --around` and `status`. It does not list log lines without a level, such as k8s container logs, but counts them in its header; use `logs` without `--level` for those.
7. Compare: `juju-lens inspect diff <recording> --span-a <id> --span-b <id>` for two hooks, or `juju-lens inspect diff <before> <after> --unit <u> --name <event>` for the same hook in two recordings.
8. For a flame graph tool or `grep`: `juju-lens inspect profile <recording> --unit <u> stacks --folded`. The span of each stack is in its third field, so `grep` an observer's name in `--metric mem` output for the heaviest stacks of that observer across all hooks.

## What the numbers mean

- In `profile`, the rows `(importing Python modules)`, `(Python runtime and libraries)` and `(ops framework)`, and frames named `importing <module>`, stand for code that isn't the charm's own; they are not functions of the charm, so skip them when ranking. `costs` and `events` already leave the import phase out.
- CPU and memory of a hook count charm init and the observers, with what they called. The time Python spends importing modules before ops starts is not in them; the profile shows it as `(importing Python modules)`.
- Each sampled process's CPU is its main thread's. `events`, `costs` and `profile` add up every sampled process of a hook, subprocesses included, so a hook with a busy subprocess ranks higher than its main process alone would put it.
- Memory taken is the growth of resident memory between two samples (10 ms apart), summed: it says where memory was taken, not where it was held. A function that frees later still counts.
- Wall time includes waiting, for example on Pebble or hook tools; CPU does not. A function with much wall time and little CPU was waiting.
- Sizes use 1024-based units labelled `KB`, `MB`.
- Costs, profiles, traces and memory exist only for hooks recorded with `--attach unit`; a command that needs stack samples says so when the recording has none. Events and logs do not need them.
- Span IDs come from `events`, `costs` (the costliest span of a group) and `profile stacks`. An ID of a span inside a hook (an observer, charm init) works wherever a span ID is taken, and `event` says which hook it is in.

## Sharing

`juju-lens export <recording>` packs a recording into one `.tar.gz`; `--unit`, `--model`, `--since` and `--until` pack part of it.
