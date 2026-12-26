---
version: 0.4.0-alpha.4
---

# Benchmarks — Phase 7 §14.3 resource evidence

Date: 2026-10-20. This document records what the daemon's storage, engine and
notification paths actually cost at the §14.3 workload, and whether the 100 MB
memory target is plausible. Every number below was measured on the machine and
version described here; nothing is estimated or extrapolated except where it is
explicitly labelled as a derived figure.

The harness is test-only:

| File | Build tag | Purpose |
| --- | --- | --- |
| `internal/store/bench_test.go` | none | writes, 2,000,000-row seed, bounded history reads, `Prune` |
| `internal/engine/resource_test.go` | `resource` | 100 monitors, 50 SSE clients, 100-monitor notification storm, RSS/cgroup report |

`go test ./...` does not run benchmarks and does not compile the `resource` file,
so the ordinary suite stays fast. The 2,000,000-row seed takes ~5 s, so it did
not need its own build tag: it only runs when a benchmark is selected.

## Environment

| Item | Value |
| --- | --- |
| CPU | 13th Gen Intel(R) Core(TM) i7-13700H, **2 vCPUs** exposed to WSL2 (1 socket, 1 core, 2 threads) |
| RAM | 4,109,398,016 B total (3.83 GiB) visible to the VM, 1.0 GiB swap |
| Kernel | Linux 6.18.54.1-microsoft-standard-WSL2, x86_64 |
| WSL | WSL 3.0.3.0; WSLg 1.0.79; Windows 10.0.26200.9711 (`wsl.exe --version`) |
| Distribution | Ubuntu 26.04 LTS (Resolute Raccoon) |
| Go | go1.27.2 linux/amd64 |
| SQLite driver | `modernc.org/sqlite` v1.60.1 (pure Go, no cgo) |
| SQLite engine | 3.53.4 (`SQLITE_VERSION` in the driver module) |
| Storage | ext4 on `/dev/sdd`. **`/tmp` is a 2.0 GB tmpfs**, so the required benchmark command (with no `RISU_BENCH_DIR`) runs its databases in RAM; both backends are reported |
| Panel | **not measured** — the static panel bundle was not served or exercised |

`go test` reports the CPU as `13th Gen Intel(R) Core(TM) i7-13700H` with `-2`
parallelism; the benchmark suffix `-2` in the output below is GOMAXPROCS=2.

cgroup: the VM's root cgroup is `/non-systemd` with `memory.max=max`. A 100 MB
cgroup **cannot** be created by writing to `/sys/fs/cgroup` directly: that
directory is root-owned and this user has no delegation (`mkdir` returns
`Permission denied`). A constrained cgroup *is* available through the user
systemd manager, so every constrained run below uses:

```sh
systemd-run --user --scope -p MemoryMax=100M -p MemorySwapMax=0 -- <command>
```

`MemorySwapMax=0` is deliberate: otherwise the 1 GiB swap would let the process
exceed the 100 MB resident budget without being killed.

## Workload

### Storage benchmark workload

Seeded through the **real writer seam** (`db.write`, the single writer goroutine,
one SQLite connection, WAL, `synchronous=NORMAL`):

- 1,000 monitors `mon-0000` … `mon-0999`
- 2,000,000 result rows, 2,000 per monitor, 30 s cadence, spanning 16 h 40 m
- 100,000 transition rows, 100 per monitor, one every 20 results
- 1,000 open `state_intervals` rows (one per monitor)
- measured size **184.5 MB on disk** including WAL, **97 B/row**

The seed has two paths on purpose:

- `BenchmarkRecordCheck` / `BenchmarkApplyTransition` measure the **production**
  path: one row, one writer transaction, exactly as the engine writes it.
- The seed and `BenchmarkBulkInsertResults` compose **1,000 rows per writer
  transaction** (`INSERT … VALUES (…),(…)`). A 2,000,000-row backfill over
  individual transactions would spend the entire budget on commit round-trips;
  the per-row path is measured separately so the difference is visible rather
  than hidden.

### Engine resource workload

Driven by `clock.Fake` and a real `httptest` HTTP target; the engine, store, bus,
API router and SSE handler are the production ones.

- 100 HTTP monitors, `interval: 30s`, `timeout: 5s`, concurrency cap 8
- Boot execution, then 10 saturated intervals while every slot is blocked, then
  10 healthy 30 s intervals
- 50 concurrent SSE clients on `GET /api/v1/events`, through `httptest`, using
  the production 15 s heartbeat
- One committed UP→DOWN transition while all 50 clients are subscribed
- Storm: 100 script monitors all running the same failing executable, 2 webhook
  destinations, 10 s coalescing window, real `notify.Manager` +
  `notify.Dispatcher`, real HTTP webhooks

### Real daemon workload

`cmd/risud` with 100 HTTP monitors at `interval: 30s` against
`http://127.0.0.1:1/health` (immediate connection refusal), run for 12 s under
the 100 MB scope. No SSE clients, no notifications.

## Results

### Writes (production path)

Command (the required one): `go test -bench . -benchmem -run '^$' ./internal/store`.
Wall time: **37.1 s** (37.3 s including `go test`). Two runs are reported because
the storage backend materially changes write latency: the required command leaves
the database in `$TMPDIR`, which is **tmpfs (RAM)** here, while the second run
puts it on **ext4** via `RISU_BENCH_DIR`. Read results are similar; writes differ
by up to ~2.4×.

| Benchmark | tmpfs ns/op | ext4 ns/op | tmpfs MB/s | ext4 MB/s | B/op | allocs/op | Derived rows/s (tmpfs / ext4) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `RecordCheck` (1 result row, 1 tx) | 18,244 | 44,033 | 2.19 | 0.91 | 1,176 | 23 | ~54,800 / ~22,700 |
| `ApplyTransition` (transition + close/open interval, 1 tx) | 50,571 | 90,729 | 1.42 | 0.79 | 2,112 | 53 | ~19,800 / ~11,000 |
| `BulkInsertResults` (1,000 rows, 1 tx) | 2,047,629 | 2,248,552 | 19.53 | 17.79 | 551,557 | 2,049 | ~488,000 / ~445,000 |
| `SeedLargeDataset` (2,000,000 results + 100,000 transitions) | 4,289,987,513 (4.29 s) | 4,990,952,337 (4.99 s) | 18.65 | 16.03 | 1,173,783,576 | 4,536,233 | ~488,000 / ~420,000 |

MB/s is logical payload bytes (40 B/result, 72 B/transition), not SQLite page
bytes. On-disk the seed is 97 B/result row including its index and WAL.

A full 2,000,000-row + 100,000-transition seed through the batched writer took
**4.29 s** (tmpfs) / **4.99 s** (ext4) end to end, transitions and intervals
included. At the measured production per-row rate the same seed would take
roughly 90 s (ext4) — feasible, which is why the per-row path is a benchmark and
not the seed.

Note that the required command writes two datasets into tmpfs: the read dataset
(184.5 MB) and the prune dataset (~110 MB), plus WAL. It completed on this 2.0 GB
tmpfs, but `RISU_BENCH_DIR` on a real filesystem is the recommended form.

### Bounded history reads over the 2,000,000-row dataset

| Benchmark | rows returned | tmpfs ns/op | ext4 ns/op | tmpfs MB/s | ext4 MB/s | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `Snapshot` (1,000 open intervals + latest-result join) | 1,000 | 6,173,722 | 5,933,661 | 15.55 | 16.18 | 794,816 | 21,042 |
| `RecentResults50` | 50 | 111,023 | 146,138 | 18.01 | 13.69 | 20,712 | 629 |
| `ObservationsBetween1h` (30 s cadence, inclusive bounds) | 121 | 139,538 | 210,967 | 17.34 | 11.47 | 253,304 | 388 |
| `ResultsBetween100` | 100 | 169,377 | 171,627 | 23.62 | 23.31 | 40,824 | 1,235 |
| `TransitionsBetween` (whole covered span) | 100 | 425,070 | 269,998 | 16.94 | 26.67 | 174,576 | 2,040 |
| `TransitionsAfter1000` (SSE replay page) | 1,000 | 4,307,658 | 2,487,325 | 16.71 | 28.95 | 625,842 | 19,776 |
| `LastTransitionBefore` | 1 | 105,361 | 76,207 | 0.68 | 0.94 | 1,823 | 57 |
| `OldestTransitionID` | 1 | 6,884 | 5,402 | — | — | 456 | 13 |

The dataset is 184.5 MB and the process running every one of these queries peaked
at **48,388 kB max RSS** (unconstrained, calibrated ext4 run; `/usr/bin/time -v`).
The data itself is in the OS page cache, not in the process heap.

### Prune

| Benchmark | rows deleted | chunks (1,000 rows) | tmpfs ns/op | ext4 ns/op | tmpfs MB/s | ext4 MB/s | Derived rows/s |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `PruneResults` | 1,000,000 of 1,100,000 | 1,000 | 5,660,770,486 (5.66 s) | 6,007,297,423 (6.01 s) | 7.07 | 6.66 | ~177,000 / ~166,000 |

Each chunk is its own writer transaction, as production does. Re-seeding between
iterations ran with the timer stopped, so the number is the prune itself.

### Engine: 100 monitors on `clock.Fake`

Test: `TestPhase7Resource/Monitors100`, 0.32–0.33 s.

- Boot: all 100 monitors execute; peak concurrent checks **8** (the configured cap).
- Saturated phase: 10 intervals (300 s of fake time) pass while all 8 slots are
  blocked. Executions stayed at **8** — not one due monitor was queued.
- Release: **108** total executions = 100 first runs + 8 "late once" runs. Each
  monitor that had been in flight ran exactly once more; the other 92 ran once.
  No missed interval was replayed (a queueing scheduler would have produced up to
  1,100).
- 10 healthy intervals: execution count per monitor advanced by exactly 1 per
  interval; total 208, 308, … 1,108.
- Go heap after `runtime.GC()`: **0.5 MiB live, ~0.0 MiB growth** across the 10
  steady intervals. Goroutines 15 → 15.

### Engine: 50 SSE clients through the real API

Test: `TestPhase7Resource/SSE50`, 15.07 s (dominated by the production 15 s
heartbeat; the transition itself arrives immediately).

- All 50 clients subscribed successfully through the real router (authorization
  checks run on every request and re-run on every heartbeat).
- All 50 received the one committed `event: transition`.
- All 50 received `: heartbeat`.
- All 50 disconnected cleanly; handlers exited (goroutines 16 → 14).
- `bus.Dropped() == 0`: no subscriber hit its 64-event buffer.

### Engine: notification storm

Test: `TestPhase7Resource/NotificationStorm`, ~0.1 s after the checks completed.

| Quantity | Value |
| --- | ---: |
| Monitors failing at once | 100 |
| Destinations | 2 |
| Coalescing window | 10 s |
| Jobs persisted (monitor × destination) | 200 |
| Deliveries before the window | 0 |
| Deliveries after one window | **2** (1 per destination) |
| Jobs coalesced | 198 |
| Jobs still pending | 0 |

The bound is **destinations × windows = 2**, not monitor count × destinations =
200. A single window absorbed the entire correlated burst.

## Memory

### Reported separately: process RSS and cgroup peak

"RSS" is `/proc/<pid>/status` `VmRSS`/`VmHWM`. "Cgroup peak" is cgroup v2
`memory.peak`, read from the process's own cgroup after the workload. They are
different measurements and are never substituted for one another.

| Run | VmRSS | VmHWM | cgroup `memory.max` | cgroup `memory.peak` | cgroup `memory.current` |
| --- | ---: | ---: | ---: | ---: | ---: |
| `TestPhase7Resource` binary, unconstrained | 26,624 kB (26.0 MiB) | 29,112 kB (28.4 MiB) | `max` | *shared ancestor peak — not per-process* | — |
| `TestPhase7Resource` binary, 100 MB scope | 26,012 kB (25.4 MiB) | 28,980 kB (28.3 MiB) | 104,857,600 | **18.5 MiB** | 10.1 MiB |
| `risud`, 100 monitors, 100 MB scope | 21,812 kB (21.3 MiB) | 21,812 kB (21.3 MiB) | 104,857,600 | **13.9 MiB** (14,614,528 B) | 13.6 MiB (14,303,232 B) |
| store test binary, 2,000,000 rows, 100 MB scope | — | — | 104,857,600 | **100.004 MiB** (104,861,696 B) | 84.3 MiB (88,412,160 B) |
| store test binary, 2,000,000 rows, unconstrained | — | — | `max` | — | `/usr/bin/time -v` max RSS **48,388 kB (47.3 MiB)** |

Notes:

- The 100 MB scope peak for `risud` includes the `bash` wrapper used to sample
  `/proc`; the daemon alone is smaller.
- `memory.peak` on the shared `/non-systemd` cgroup was 3,276 MiB: that is the
  whole session's peak, not this process. It is reported here only to show why
  it was not used.
- The 2,000,000-row run under the 100 MB cap **survived** (`test_rc=0`), but the
  cgroup sat at its limit (100.004 MiB, 4 KiB over `memory.max` because of
  accounting granularity) and `memory.current` was still 84.3 MiB afterwards.
- RSS and cgroup peak need not match: VmRSS counts mapped file pages, and pages
  that were already in the page cache before the scope existed are charged to an
  ancestor cgroup. The cgroup figure is authoritative for cap compliance; RSS is
  the process's own view. Both are reported, neither is relabelled.

### Is the 100 MB target plausible?

**For the daemon workload: yes, with about 5× headroom.** The real `risud` with
100 monitors peaked at **13.9 MiB** in its cgroup and **21.3 MiB** RSS. The
in-process harness with 100 monitors *and* 50 SSE clients peaked at **18.5 MiB**
cgroup / **25.4 MiB** RSS. Both fit a 100 MB cap comfortably.

**For a 2,000,000-row hot results table: not with meaningful headroom.** The
184.5 MB database fits only because the kernel reclaims page cache; under the
100 MB cap the cgroup is pinned at the limit (100.004 MiB peak). Reads degrade
sharply when the cache is cold: `Snapshot` measured 160.7 ms under the cap versus
5.9 ms in the calibrated unconstrained run (1 iteration under the cap, so this is
an order-of-magnitude signal, not a precise ratio). The process's own anonymous
memory did not grow: max RSS stayed at 47.3 MiB. The cap is therefore a
**page-cache** constraint, not an engine-memory constraint.

If the 100 MB target is meant to include the hot result table's working set, it
is too small for 2 M rows retained at full resolution on a machine with 3.8 GiB.
If it is meant to bound the daemon's own resident memory (the usual interpretation
of a memory target), it is plausible with room to spare. Retention or rollup
should be the lever that keeps the hot table's cache footprint inside the budget.

### Dominant memory consumer (with evidence)

For the daemon workload the dominant consumer is **the fixed Go process image —
runtime, mapped test/daemon binary and per-goroutine state — not monitoring data**:

- Live Go heap after GC with 100 monitors and 1,100 result rows: **0.5 MiB**.
- Goroutines: 14–16 throughout; 50 SSE subscribers each hold one 64-slot channel
  (≈ 3.5 KB) plus one handler goroutine (≈ 8 KB stack) → on the order of 0.5 MiB
  for all 50, which is consistent with the measured peak being only slightly
  above the 21.8 MiB daemon.
- 100 monitors' engine state is 100 `monitorRun` structs (bytes each), not
  megabytes.
- The read pool is 4 read-only SQLite connections, but this workload touches few
  pages; the live heap figure shows no page-cache growth in the process.
- RSS is ~20 MiB while the compiled test binary is 24 MiB on disk: the resident
  set is dominated by the mapped executable and runtime arenas.

For the **2,000,000-row storage workload** the dominant consumer is the **OS page
cache**, not process memory: 184.5 MB of database on disk, 47.3 MiB maximum
process RSS, 84.3 MiB cgroup `memory.current`. It is file-backed and reclaimable,
which is exactly why the 100 MB cap slows reads instead of killing the process.

## Reproducing

```sh
export PATH=$PATH:/usr/local/go/bin:$HOME/go/bin
cd "$(git rev-parse --show-toplevel)"

# Storage benchmarks (writes, 2M seed, reads, prune). Use a real filesystem:
# /tmp is a 2.0 GB tmpfs on this machine.
mkdir -p .benchtmp
RISU_BENCH_DIR=$PWD/.benchtmp \
  go test -bench . -benchmem -run '^$' -v ./internal/store
rm -rf .benchtmp

# Engine/API/notification resource harness (build tag: resource).
go test -run TestPhase7Resource -tags resource -v ./internal/engine

# Same harness inside a hard 100 MB cgroup. Build first, so the Go compiler is
# not inside the constrained scope.
go test -c -tags resource -o /tmp/opencode/engine-resource.test ./internal/engine
systemd-run --user --scope -p MemoryMax=100M -p MemorySwapMax=0 -- \
  /tmp/opencode/engine-resource.test -test.run TestPhase7Resource -test.v

# Real daemon RSS/cgroup peak with the same 100 monitors. The generated config
# points every monitor at 127.0.0.1:1 (immediate refusal).
python3 - <<'EOF'
lines = ["risu:", "  name: phase7-daemon", "  listen: 127.0.0.1:18099",
         "  concurrency: 8", "  script_concurrency: 2", "",
         "defaults:", "  interval: 30s", "  timeout: 2s", "", "monitors:"]
for i in range(100):
    lines += [f"  - id: mon-{i:03d}", "    type: http",
              "    url: http://127.0.0.1:1/health"]
open('/tmp/opencode/daemon100.yaml', 'w').write("\n".join(lines) + "\n")
EOF
go build -o /tmp/opencode/risud ./cmd/risud
mkdir -p /tmp/opencode/risu-data100
systemd-run --user --scope -p MemoryMax=100M -p MemorySwapMax=0 -- bash -c '
  /tmp/opencode/risud -config /tmp/opencode/daemon100.yaml -data /tmp/opencode/risu-data100 \
    -listen 127.0.0.1:18099 -log-level error &
  pid=$!
  sleep 12
  grep -E "VmRSS|VmHWM" /proc/$pid/status
  rel=$(cut -d: -f3 /proc/self/cgroup)
  cat /sys/fs/cgroup$rel/memory.max /sys/fs/cgroup$rel/memory.peak
  kill -TERM $pid; wait $pid
'

# 2M rows under the same 100 MB cap.
mkdir -p .benchtmp100
go test -c -o /tmp/opencode/store.test ./internal/store
systemd-run --user --scope -p MemoryMax=100M -p MemorySwapMax=0 -- bash -c '
  RISU_BENCH_DIR="$PWD/.benchtmp100" \
    /tmp/opencode/store.test -test.run "^$" -test.bench BenchmarkHistoryQueries -test.benchtime=1x
  rel=$(cut -d: -f3 /proc/self/cgroup)
  cat /sys/fs/cgroup$rel/memory.peak /sys/fs/cgroup$rel/memory.max
'
rm -rf .benchtmp100
```

The `daemon100.yaml` above uses ids `mon-000`…`mon-099`,
`http://127.0.0.1:1/health`, `interval: 30s`, `timeout: 2s`.

## Caveats

- **2 vCPUs, shared WSL2 VM.** Benchmarks are noisy: across three runs on the
  same dataset, `RecentResults50` measured 79–146 µs, `ObservationsBetween1h`
  83–211 µs, and `TransitionsAfter1000` 1.30–4.31 ms (WAL checkpointing and host
  scheduling, not a code change; the earlier/later runs were otherwise identical).
  Treat single-digit percentages as noise; the order-of-magnitude figures are
  stable.
- **Pure-Go SQLite.** `modernc.org/sqlite` is slower than cgo SQLite on writes;
  these numbers are not a claim about a cgo build.
- **The resource harness is a test binary**, not `risud`. It contains the real
  engine, store, bus, API router and SSE handler, plus the Go test harness. The
  `risud` figure is reported separately so the two are not conflated.
- **The SSE test's 15 s** is the production heartbeat interval; it is not a
  slow test.
- **The 2 M-row run under the cgroup used `-benchtime=1x`**, so its per-query
  numbers include cold-cache effects and are not comparable to the calibrated
  table above. It is included only to prove the run completes and to show where
  the cgroup peak lands.
- **The panel was not measured.** No browser, no static bundle, no panel memory
  figure is claimed.
- `memory.peak` includes the shell wrapper for the daemon run (~2–4 MiB), and the
  scope's cgroup accounting can report a peak a few KiB above `memory.max`.
