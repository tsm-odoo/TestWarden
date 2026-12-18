---
name: test-warden-daemon
description: >-
  Keep the TestWarden engine warm between runs with its daemon: Chrome and the Odoo session
  stay up, and the workers of all runs share the cores. Use it with the test-warden skill when
  you run Hoot tests many times in a row (fix, run, fix again), or when several agents run tests
  on the same machine at the same time.
---

# TestWarden daemon

The test-warden skill covers the engine, the database and the server. This skill only adds the
daemon. `E` is `<this repo>/engine/dist/engine-linux-amd64`, run from `engine/`.

## Use it

```bash
$E start            # once: a no-op when it runs already
$E --server http://127.0.0.1:$PORT --test '<full test name>' > run.jsonl; echo "EXIT=$?"
$E status           # slots, queue, Chrome processes, open contexts and targets
$E stop             # at the end: it quits, and its Chrome with it
```

- The runs do not change: same flags, same events, same exit codes. A run uses the daemon when
  it answers, and prints `ℹ Using the daemon: N workers, after T`. T is the wait for free slots.
- Give the full test name (or its id), not a part of it: the run then loads the page once.
- `--visible`, `--debug` and `--pause-before-exit` never use the daemon.

## Several agents

- `--slots N` on `start` (default: the cores of the machine or container) caps the workers of
  all runs together. A run gets at most its `--workers`, and waits behind earlier runs for free
  slots. Do not start a second daemon: one per user, on `~/.cache/warden/daemon.sock`.
- `$E start --slots N` on a running daemon resizes the pool at once: shrink it while you build
  or run Odoo tests next to it, grow it back after. Runs in progress keep their workers.
- Each run gets its own Chrome and fresh incognito contexts. A run never sees the pages, the
  storage or the focus of another one.

## When it goes wrong

| Sign | Meaning, what to do |
| --- | --- |
| `diagnostic` `daemon` warning, "another engine binary" | The engine was rebuilt or updated: `$E stop`, then `$E start` |
| The run waits long before its first step | Other runs hold the slots: `$E status` shows `queued` |
| `start` prints `"state":"error"` | Chrome did not start: read `~/.cache/warden/daemon.log` |

- A killed run gives its contexts and slots back as soon as its process ends.
- The daemon quits after 30 minutes without a run (`--idle-timeout`). Chrome dies with it, even
  on `kill -9`.
