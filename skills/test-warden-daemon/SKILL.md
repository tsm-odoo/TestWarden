---
name: test-warden-daemon
description: >-
  Keep the TestWarden engine warm between runs with its daemon: Chrome and the Odoo session
  stay up, and the workers of all runs share the cores. Use it with the test-warden skill when
  you run Hoot tests many times in a row (fix, run, fix again), or when several agents run tests
  on the same machine at the same time. Its warm pages trade RAM for a faster run.
---

# TestWarden daemon

The test-warden skill covers the engine, the database and the server. This skill only adds the
daemon. `E` is `<this repo>/engine/dist/engine-linux-amd64`, run from `engine/`.

## Use it

```bash
export WARDEN_DAEMON_DIR=/tmp/warden   # only when ~/.cache is shared or read-only (sandboxes)
$E start --warm-pages 1   # once: a no-op when it runs already
$E --server http://127.0.0.1:$PORT --test '<full test name>' > run.jsonl; echo "EXIT=$?"
$E status           # slots, queue, Chrome processes, open contexts and targets
$E stop             # at the end: it quits, and its Chrome with it
```

Give `WARDEN_DAEMON_DIR` (when you set it) to `start`, every run, `status` and `stop`: a run
looks for the daemon socket there.

- The runs do not change: same flags, same events, same exit codes. A run uses the daemon when
  it answers, and prints `ℹ Using the daemon: N workers, after T`. T is the wait for free slots.
- Give the full test name (or its id), not a part of it: the run then loads the page once.
- `--visible`, `--debug` and `--pause-before-exit` never use the daemon.
- Chrome runs as `chrome-headless-shell`, not `chrome`. Measure its RAM with
  `ps -o rss,cmd -C chrome-headless-shell --sort=-rss`.

## Warm pages: trade RAM for time

`$E start --warm-pages N` keeps up to N test pages loaded between runs. A run then skips the
page load (about 3 s per page) and runs its tests at once. Without warm pages (the default 0)
the daemon saves little. On 4 cores, `--workers 4`:

| Run | Without the daemon | With warm pages |
| --- | --- | --- |
| 1 test | 2.6 s | 0.8 s |
| `@bus` | 6.2 s | 1.8 s |
| `@im_livechat` | 21 s | 15 s |
| `@mail` | 4 min | 4 min (no gain) |

- Use it for one test or a small suite run again and again (fix, run, fix again). A full large
  module gains nothing: its time is in the tests, not in the page load. Run it without the
  daemon.
- Each warm page costs about 370 MB of RAM, held while the daemon runs. Pick N from the free
  RAM. A `--test` run (without `--flaky-check`) uses one worker: `--warm-pages 1` is enough
  for it. A suite run needs one page per worker that gets tests, up to `--workers` (default 4).
  A worker gets at least 15 tests, so a suite of 54 tests uses 3 workers and leaves 3 pages.
- The cap is for all agents together. Each agent that runs at the same time as another keeps
  its pages in its own Chrome, about 270 MB more. Two agents on two servers, `@bus` with
  `--workers 2`: both warm from the second round (3.0 to 3.8 s, 11 to 20 s before).
- The first run after `start` loads its pages as usual and leaves them warm. At its end, a run
  prints `ℹ 3 pages left warm for the next run`, and why the others were not kept (fewer
  workers needed, a failure stopped the page, an error). The next run prints
  `ℹ Using the daemon: 4 workers (3 warm), ...`.
- A run killed with `kill -9` gives its slots and contexts back, but its warm pages are lost:
  the next run loads them again.
- A warm page serves any test of the same suite page (`/web/tests`, same server, same
  database). A run with `--flaky-check`, `--run-until-fail --test`, `--debug` or `--visible`
  never uses warm pages.
- `--fail-fast` uses them: a run that passes keeps its pages warm. A run that fails stops
  them, and the next run loads them again (one slow run).
- A page loads again by itself when a bundle on the server changed (you edited an asset file),
  so a fix is always tested: the run prints `ℹ The assets changed on the server`. A page runs at most 50 times, then a new one replaces it.
- `$E status` shows `warm` (pages kept now) and `warmPages` (the cap). To change N, `$E stop`
  then `$E start --warm-pages N`. Beyond N, the least recently used page goes first.

## Several agents

- `--slots N` on `start` (default: the cores of the machine or container) caps the workers of
  all runs together. A run gets at most its `--workers`, and waits behind earlier runs for free
  slots. Do not start a second daemon: one per user, on `daemon.sock`
  in `$WARDEN_DAEMON_DIR` when set, else in `~/.cache/warden`.
- `$E start --slots N` on a running daemon resizes the pool at once: shrink it while you build
  or run Odoo tests next to it, grow it back after. Runs in progress keep their workers.
- Each run gets a Chrome that no other run uses at the same time (a later run may get it back,
  with its warm pages), and fresh incognito contexts. A run never sees the pages, the
  storage or the focus of another one.

## When it goes wrong

| Sign | Meaning, what to do |
| --- | --- |
| `diagnostic` `daemon` warning, "another engine binary" | The engine was rebuilt or updated: `$E stop`, then `$E start` |
| The run waits long before its first step | Other runs hold the slots: `$E status` shows `queued` |
| `start` prints `"state":"error"` | Chrome did not start: read `daemon.log`, next to the socket |
| A test fails only with warm pages | Run it again with `--test '<name>' --flaky-check 1` (no warm page) and report the difference |
| The machine runs out of RAM | `$E stop`, then `$E start` with a smaller `--warm-pages` |

- A killed run gives its contexts and slots back as soon as its process ends.
- The daemon quits after 30 minutes without a run (`--idle-timeout`). Chrome dies with it, even
  on `kill -9`.
