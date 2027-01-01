# Goactors — Deep Analysis, Advanced Features & Performance Roadmap

> Version 1.3 — authored from a full source audit of `actor`, `ringbuffer`, `safemap`,
> `remote`, and `cluster` packages. §8 records measured results from Phases 1 and 2.
> v1.3 re-audited against `master@95ea2a9` (2026-12-14): implementation status is now
> annotated inline (§3, §4, §6) and new findings §4.6–§4.8 were added.

---

## 1. Executive Summary

`goactors` is a well-structured, single-writer actor engine. Its hot path is already lean:
a lock-free-ish ring buffer fronted by a mutex, batched message dispatch, a registry keyed
by PID string, and an optional dRPC-based remote transport with per-destination stream
writers.

The engine is **not** "blazingly fast" yet in the way its README claims for a distributed
setting: the headline 611k msg/s (`make bench`) comes from **10 separate engines**, each
with its own registry and inboxes. Concurrency is achieved by *scaling out across engines*,
not by scaling *within* a single shared dispatch. ~~There is headroom of roughly **2–5x**~~
*(v1.3: Phases 1–2 have since shipped — middleware memoization, MPSC inbox, COW registry —
so the remaining single-engine headroom is smaller; see §8.2/§8.4 for measured deltas.)*

This document contains:

- §2  Deep architecture analysis (data flow + hot-path walk)
- §3  Performance bottlenecks, ranked by impact, each with evidence & fix
- §4  Correctness / robustness findings discovered during the audit
- §5  Advanced features roadmap (5 themes, each with API sketch)
- §6  Prioritized execution plan (phases with effort, risk, payback)
- §7  Metric / benchmark harness improvements

---

## 2. Deep Architecture Analysis

### 2.1 Message lifecycle

```
Engine.Send(pid, msg)
  └─ e.send → isLocalMessage? 
        ├─ LOCAL:  Registry.get(pid) → proc.Send → Inbox.Send(Envelope)
        │              └─ RingBuffer.Push + schedule()
        │                    └─ goscheduler: go inbox.process()
        │                          └─ run(): PopNInto(batch) → proc.Invoke(batch)
        │                                └─ per-msg Context.Receive (middleware chain)
        └─ REMOTE: e.remote.Send → send streamDeliver{pid,msg} to streamRouter actor
                      └─ router maps target addr → streamWriter actor (per-destination)
                            └─ batches+serializes → dRPC stream.Send(Envelope)
```

Key design facts:

1. **One inbox per process**, each with a single goroutine (`goscheduler` = `go fn()`).
   Concurrency = number of actors, not threads per actor. This is correct actor semantics.
2. **Shared structures**: `Registry` (single `sync.RWMutex`), `RingBuffer` (single
   `sync.Mutex` per inbox, but shared across push+pop), `SafeMap` (children map).
3. **No blocking calls in hot path** except the mutex lock on push/pop.
4. **run() loops** until inbox empty, then CASes to `idle`; a send racing the transition is
   caught by the `Len()>0` re-check in `process()`.

### 2.2 Batch dispatch throughput model

The throughput throttle (`i > t → runtime.Gosched()`) prevents any single runaway actor from
starving the scheduler. The `1024*4` batch size bounds memory per pop.

Bottleneck is the **single mutex** in `RingBuffer.Push`/`PopNInto` guarding the head/tail. On a
many-senders-to-one-actor pattern this serializes every enqueue.

---

## 3. Performance Bottleneck Findings

Ranked by estimated impact on the latency/throughput envelope. Each includes evidence
(`file:line`).

### 3.1 P0 — Middleware chain rebuilt per message  (_alloc hot spot_) — ✅ DONE

> **Status (v1.3):** implemented. The chain is resolved once in `Start()` into
> `process.receive` (`actor/process.go`); `invokeMsg` calls `p.receive(p.context)`.
> See §8.1.

`actor/process.go:115-119` and `process.go:131,135,205`:

```go
recv := p.context.receiver
if len(p.Opts.Middleware) > 0 {
    applyMiddleware(recv.Receive, p.Opts.Middleware...)(p.context)   // allocates a NEW closure every message
}
```

`applyMiddleware` (`process.go:54`) wraps the receiver into N new closures **on every single
message**. For an actor with middleware this is N closure allocations + N calls per message,
even though the chain never changes after spawn.

**Fix:** resolve the middleware chain **once** in `Start()` and store the composed
`ReceiveFunc` on the process (`p.context.receive`). Middleware becomes zero cost after setup.

### 3.2 P0 — Ring buffer runs as a mutex-protected, dynamic ring — ✅ DONE

> **Status (v1.3):** implemented via `mpsc/` (Vyukov MPSC queue, wait-free `Push`,
> batched `PopBatch` drain). `actor/inbox.go` no longer uses `ringbuffer`.
> The `ringbuffer` package remains in-tree (benchmarks only) and can be retired
> once nothing references it. Caveat: the queue is **unbounded** — see §4.4/§4.7.

`ringbuffer/ringbuffer.go` — single `sync.Mutex` guards `head`, `tail`, and growth. Growth
(`Push` when full → realloc + copy, `ringbuffer.go:34-48`) can stall producers and threatens
predictable latency. Growth also occurs frequently at the default `inboxSize=1024` under load.

**Fix options (in increasing complexity):**
1. **SPSC lock-free slot queue** — the canonical actor-engine queue. `head`/`tail` are
   `atomic.Uint64`; `Push` (producer) and `Pop` (consumer) are the only two parties, so no
   mutex at all. This is the single biggest latency win for the hot path.
2. Keep the mutex but **pre-grow** and use power-of-2 sizes with a `bitmask mod` to avoid the
   `%` (integer div) even when growth is retained.

### 3.3 P2 — `Registry` is a single global RWMutex map — ✅ DONE

> **Status (v1.3):** implemented. `registry.go` now publishes an immutable
> `registrySnapshot` via `atomic.Pointer` (lock-free reads); writes clone under a
> short mutex. Request/response mailboxes were moved to a separate `responses`
> table so churn doesn't copy the snapshot. See §8.4.
> Residual: see new finding §4.6 (response lookups still take the write mutex).

`actor/registry.go` — every `Send` does a `get` (`RLock`). Every spawn/stop does an `Lock`.
On a large actor population, the global lock becomes a contention point and, on a single
engine, a theoretical hot spot.

**Fix:** striped sharded map (e.g. 64 shards by `pid.ID` hash) or an `atomic.Pointer`-based
read-mostly table with copy-on-write. Given reads ≫ writes, **COW map** is lowest-latency.

### 3.4 P2 — `Response` per request allocates a PID, channel and registry entry — ✅ DONE

> **Status (v1.3):** implemented. Replies route through an engine-level
> `waiters` table (`map[string]chan any` under `waitersMu`) instead of a
> registry `Processer` entry — the registry `responses` table was removed.
> `Response` structs are pooled via `sync.Pool`; the result channel stays
> per-request fresh (pooling it would allow a stale in-flight reply to
> poison a reused mailbox). Reply delivery is non-blocking, so duplicate
> replies drop instead of stalling the responder.

`actor/response.go:18` — each `Engine.Request` creates a `chan any`, a random `PID`, registers
it in the registry, and removes it on `Result()`. For request-heavy workloads this is a
registry read/write + allocation per request.

**Fix:** use a **request-id → waiter table** on the engine (or a dedicated response mailbox
routed by header) instead of registering a Processer in the global registry; reuse an
allocation pool for response objects.

### 3.5 P3 — `Context.message`/`Context.sender` is a single shared field

`actor/context.go:15-16` reused for every message on a process. Semantically fine (single
writer), but the `Context` object is not pooled and is allocated once per `newProcess`.

Minor. Consider a `sync.Pool` for short-lived child contexts. Low impact.

### 3.6 P3 — `SendRepeat` forest of goroutines & tickers

`engine/engine.go:172-185` — each `SendRepeat` spawns a goroutine + ticker. Long-lived
clusters accrue many. Prefer a single engine-level timer wheel.

### 3.7 P3 — Stream router fan-out per destination

`remote/stream_writer.go` — one `streamWriter` actor + connection per destination, each with
its own inbox/batch. Works well but establishes a connection per destination 2x (idle TCP).
Low impact for steady state.

---

## 4. Correctness & Robustness Findings

Uncovered during the audit. Separate from pure performance.

- **4.1 — Cluster shutdown data race (`cluster/selfmanaged.go:96`).** `s.announcer.Shutdown()`
  races inside `github.com/grandcat/zeroconf` (`Server.shutdown` vs `Server.recv6/recv4`).
  It is flaky (passes in isolation, fails under close timing). The race lives in the
  dependency. **Mitigation:** the shutdown patch or remove zeroconf (see §5.3).
  **Status (v1.3):** still open — `selfmanaged.go` still uses zeroconf; `ConsulProvider`
  exists but is opt-in via `Config.WithProvider`, not the default.
- **4.2 — `tryRestart` blocks the process goroutine (`process.go`).** `time.Sleep` in the
  restart path means a restarting actor blocks its dispatch for `RestartDelay`; children
  poison synchronously in `cleanup`. Acceptable, but a watchdog/backoff executor would decouple.
  **Status (v1.3):** still open.
- **4.3 — `SendRepeat.Stop()` is panic-prone.** `engine/engine.go` `close(sr.cancelch)`
  panics on double-stop (and on concurrent `Stop` calls). Single-flight guard needed.
  **Status (v1.3):** ✅ fixed — `Stop()` is guarded by a shared `sync.Once`.
- **4.4 — Unbounded inbox growth.** `mpsc.Queue` is explicitly unbounded; a slow consumer
  with an eager producer grows memory without limit. A **drop / dead-letter /
  backpressure** policy is needed (§5). **Status (v1.3):** ✅ addressed — bounded
  mailboxes shipped in Phase 3 (§8.7); default remains unbounded.
- **4.5 — PID address equality check** (`engine.go` `isLocalMessage`) — relies on string
  compare; correct today but a churn/uid alias could collide across two processes on the
  same host. Consider a per-engine monotonically increasing `processID`.
  **Status (v1.3):** still open.
- **4.6 — Response lookups take the registry write mutex (new in v1.3).**
  `Registry.get()` resolves `pid.isResponse()` entries under `r.mu.Lock()` — the same
  mutex that serializes spawn/remove snapshot clones. Every request *reply* delivery
  therefore contends with registry writes on the hot path. Fix: give `responses` its own
  `sync.RWMutex` (or `atomic.Pointer` map) so reply routing is lock-free like actor
  lookups. **Status (v1.3):** ✅ fixed — `responses` now has its own `respMu sync.RWMutex`.
- **4.7 — `WithInboxSize` / `NewInbox(size)` is dead configuration (new in v1.3).**
  `NewInbox` accepts `size` but ignores it — the MPSC queue has no capacity. Users
  setting `WithInboxSize` get a false sense of a bounded mailbox. Either implement a
  real bound (see §5-A3) or deprecate the option.
  **Status (v1.3):** ✅ fixed — `WithInboxSize(n>0)` now bounds the mailbox;
  `defaultInboxSize` is 0 (unbounded) to preserve prior effective behavior.
- **4.8 — Response PID namespace can collide with user actors (new in v1.3, minor).**
  Response mailboxes use IDs of the form `response/<seq36>` in the same registry ID
  space as user actors. A user actor spawned with kind `response` could shadow or be
  shadowed by a mailbox. Low likelihood; consider a reserved prefix that `Spawn`
  rejects.

---

## 5. Advanced Features Roadmap

### Theme A1 — Actor Addressability / Naming (**P0**)

- `WithID` supports arbitrary strings. Introduce a first-class **PID namespace** that exposes
  structured metadata (uid, host, processID), and a registry-backed **`Lookup` / `Select`
  by kind and matcher** (tag/label based, similar to protobuf-style query).
- Add `engine.SpawnNamed(p, kind, uniqueName)` with collision handling that returns the
  existing process (upsert) or an error, rather than the current silent duplicate drop.

### Theme A2 — Supervision & Lifecycle (**P1**)

> **⚠ v1.3 caveat:** a supervision/retry feature set (`SupervisionPolicy`,
> `RestartPolicy`, `EnableHealthCheck`, `Retries`/`MaxRetries`, `ActorUnhealthyEvent`)
> previously existed in this codebase and was **deliberately removed** in commit
> `f31b9b0` ("feat: enhance ringbuffer…") at the same time the perf refactor landed.
> The abandoned `context` branch attempted to revive it and was rejected. Re-adding
> any of this requires an explicit product decision and a fresh port onto the
> current `process.go`/`inbox.go`/`registry.go` architecture — do not merge the old
> branch.

- **Supervision policies per relationship**: define `OneForOne`, `OneForAll`, `RestForOne`
  strategies; a parent decides on `ActorRestartedEvent`/`ActorMaxRestartsExceededEvent`.
- **Supervisor tree tests** and a `Failed`/`Escalate` error type.
- Deterministic **graceful shutdown order** (children before parent, respect `Poison` drain).

### Theme A3 — Stash / Backpressure / Dead-Letter (**P1**)

- `Context.Stash()` / `Context.Unstash()` for deferred handling (e.g., actor not ready yet).
- Configurable **overflow policy** on the inbox overflow:
  `blocking`, `dropNewest`, `dropOldest`, `deadletter`, enabling backpressure and bounded memory.
- **Dead-letter observable**: a `DeadLetterEvent` API for monitoring (partially exists).

### Theme A4 — Timers / Scheduling Abstraction (**P2**)

> **Status (v1.3):** partially exists. `actor/inbox.go` already defines a
> `Scheduler` interface (`Schedule(fn)`, `Throughput()`) with a `goscheduler`
> implementation — the seam is in place. What remains is a real alternative
> implementation (timer wheel / batched dispatcher) and making `SendRepeat` use it
> instead of goroutine+ticker per repeater (§3.6).

- Introduce `actor.Scheduler` as a first-class pluggable interface so users can provide a
  timer wheel or a batched concurrency model to back `Schedule`, replacing the
  `go fn()`-per-send `goscheduler`.

### Theme A5 — Cluster & Discovery Hardening (**P1**)

- **Replace/replace zeroconf** with an `memberRegistry` capable of:
  - optional `Consul`/`etcd` provider (Consul support exists in `cluster/consul_provider.go`;
    expand), and
  - **membership fencing + lease** (`memberTTL`) to eventually-consistent member sets.
- **Cluster activation semantics**: support `kind/region` constrained activation; add
  replica count / routing policies (`roundRobin`, `random`, `hash`).
- **Cross-region rebalance triggers** and **CI for the whole cluster picture**.

---

## 6. Execution Roadmap (Phased)

| Phase | Focus | Activities | Effort | Est. single-engine perf | Risk | Status (v1.3) |
|------|-------|-----------|--------|------------------------|------|---------------|
| **0** | Bench correctness | Fix bench harness so THROUGHPUT reflects ONE engine; add listener. | S | baseline | L | ✅ `BENCH_ENGINES=1` single-engine mode works (~1.9M msg/s local); drain-wait replaces fixed 1s sleep; distributed mode verified lossless ~1.7M msg/s (§8.8) |
| **1** | Hot path (alloc) | §3.1 middleware memoize; §3.2 lock-free inbox | M | +40–80% | M | ✅ shipped (§8.1–8.2) |
| **2** | Registry scaling | §3.3 COW/sharded registry; §3.4 response mailbox | M | +10–25% | M | ✅ shipped (§8.4, §8.8) |
| **3** | Inbox policy | §4.4, §4.7, §5-A3 (backpressure, drop, priority) — incl. making `WithInboxSize` real or removing it | M | latency stability | M | ✅ shipped (§8.7); §4.3/§4.6 also fixed |
| **4** | Supervision & naming | §5 A1-A2 | L | — | L | ⚠ blocked on product decision (see §5-A2 caveat) |
| **5** | Cluster hardening | §4.1 zeroconf→member registry + §5 A5 | L | (dist.) | H | open; ConsulProvider exists, opt-in only |

**Recommended next (v1.3 — Phases 0–3 shipped, §3.4 done, §4.3–§4.7 fixed,
remote delivery verified lossless):**
1. Phase 4/5 await product decisions (see §5-A2 caveat, §5-A5).

---

## 7. Metrics & Benchmark Harness Improvements

### 7.1 Current problem
`make bench` (`_bench/main.go`) measures **aggregate across 10 engines**, using `Map` and a 10s
storm, but outputs only *messages sent* and relies on `already-printed` counts. It cannot
A/B a single-engine hot path, and it has no latency distribution or p99.

### 7.2 Proposed harness
- Add Go-native `//go:benchmark` in `_bench` for single signal paths:
  - `BenchmarkLocalSend` (single actor), `BenchmarkLocalBurst`,  `BenchmarkRequestReply`,
    `BenchmarkPoisonStop`.
- Report **p50/p99 latency** (histogram) plus throughput.
- Enable **`-cpuprofile -memprofile`** via `make bench-profile`.
- Policy comparison gate: CI asserts no regression > 5% against the committed baseline.

---

## 8. Recommendation

Prioritize **Phase 0 + 1**: fix the producer to measure a single engine, memoize the
middleware chain (pure win, removes per-message allocations), and replace the
mutex-guarded ring with an SPSC lock-free inbox. These are low-friction, high-payback,
and de-risk larger changes (registry, cluster). Land Phase 2's COW registry + response
pool next. Clusters hardening (§5.5) should be scheduled separately with its own
integration test bed, since the second half of the value returns only in distributed mode.

### 8.1 Phase 1 — Implemented (version 1.1)

Phase 1 is **shipped and validated** (all tests pass under `-race`).

| What | Where |
|------|-------|
| Middleware chain resolved **once** in `Start()` into `process.receive` | `actor/process.go` |
| Lock-free VYuKov MPSC queue (wait-free `Push`, batched drain) | `mpsc/` (new) |
| Inbox uses `mpsc.Queue[Envelope]` instead of mutex ring buffer | `actor/inbox.go` |
| Single-engine micro-benchmarks + typo fix | `_bench/micro_test.go`, `_bench/main_test.go` |

**Correctness note:** producers call `schedule()` *after* `Push` completes, so the MPSC
"mid-push" window can never drop a message. Stress-tested for FIFO order, no-loss under 16
producers, and exactly-once unique delivery at `GOMAXPROCS` ∈ {1, 2, 8}.

### 8.2 Measured before → after (median of 3, ns/op)

| Benchmark | Before | After | Δ |
|-----------|--------|-------|---|
| `BenchmarkLocalSend` (single send, no drain) | 199 | 92 | **2.2×** |
| `BenchmarkLocalSendDrop` (steady send) | 275 | 208 | **1.3×** |
| `BenchmarkLocalPing` (request/response, 5.3µs) | 5300 | 2850 | **1.9×** |
| `BenchmarkConcurrentSenders` (8 →1 actor) | new | 278 | baseline |

`BenchmarkConcurrentSenders` also asserts **exactly-once delivery** under concurrency — a new
guarantee that was previously untested at the mailbox level.

### 8.3 Next (Phase 2+)

- §3.3 COW/sharded registry.
- §3.4 response mailbox + object pooling.
- §5/A3 inbox backpressure & bounded mailbox policies.

### 8.4 Phase 2 — Implemented (version 1.2)

Phase 2 is **shipped and validated** (all tests pass under `-race`).

**Registry (copy-on-write read-mostly):**
- `actor/registry.go` now holds an immutable `registrySnapshot` (`map[string]Processer`)
  published via `atomic.Pointer`. The hot **send** path (`get`/`getByID`) is a lock-free
  atomic load + map read — no global `sync.RWMutex` on the read path.
- Writes (spawn/stop) clone the snapshot under a short-lived mutex and republish.
- **Short-lived request/response entries were moved OUT of the COW snapshot** into a
  dedicated churn-heavy `responses` table (`registerResponse`, `Registry.isResponse()`),
  so a per-request add/remove never forces a whole-map copy. This also removes the per
  request global-RWLock children's-map contention.

**Response mailbox:** `actor/response.go` now uses a monotonic `atomic.Uint64` counter for
response mailbox IDs (removes a full-range `rand.Intn` + `strconv.Itoa` per request) while
keeping the struct/channel/PID allocation semantics identical. Response entries are routed
through the lightweight `responses` table (not the COW snapshot).

| File change | Outcome |
|-------------|---------|
| `registry.go` | lock-free reads; responses isolated from COW snapshot |
| `response.go` | atomic sequence-ID; no rand match per request |
| `engine.go` | `Request` uses `registerResponse` |
| `pid.go` | `PID.isResponse()` + `responsePrefix` |

**Correctness:** `make test` — actor, cluster, mpsc, remote, ringbuffer, safemap all PASS
under `-race`. Request/response (`TestRequestResponse`, including two hundred sequential
round-trips and the timeout path) passes.

**Benchmark note:** on the shared 2-CPU box these localized send/request microbenchmarks are
GC-and-MPSC dominated and noisy (runs swing within ~0.35–0.46 µs regardless of registry
variant). Only at moderate concurrency does the COW registry's lock-free reads become a
genuine contention win on multi-core hosts; it measures neutral here. The Phase 1 hot-path
wins (2× send, ~1.9× ping) remain the headline gains; Phase 2 is a scalability and allocation
improvement validated for correctness rather than a single-core latency shift.

### 8.5 Next (Phase 3+)

- §5/A3 backpressure & bounded-mailbox policies (now also covers the dead
  `WithInboxSize` knob — §4.7).
- §3.4 full response-object pooling + request-id waiter (beyond sequence IDs).
- §4.6 response-table locking (cheap win, do alongside Phase 3).
- §4.3 `SendRepeat.Stop` single-flight guard (trivial fix, any phase).

### 8.6 Audit refresh (v1.3, master@95ea2a9)

Re-verified every open finding against current source:

- **Confirmed fixed:** §3.1 (middleware memoized into `process.receive`),
  §3.2 (`mpsc` queue in `inbox.go`), §3.3 (COW registry + isolated `responses` table).
- **Confirmed open:** §4.1–§4.5 all still reproduce as described; §4.3 is a one-line
  `close` with no guard.
- **New findings:** §4.6 (response lookups share the registry write mutex),
  §4.7 (`WithInboxSize` is ignored — the MPSC queue is unbounded), §4.8 (response
  PID prefix collision, minor).
- **Conflict flagged:** the supervision/health-check/retry feature set was removed
  in `f31b9b0`; the `context` branch that tried to revive it was reviewed and
  abandoned (it did not compile and targeted the pre-refactor architecture). Theme
  A2 is blocked pending an explicit decision — see §5-A2.
- **Recommended next:** Phase 3 (bounded mailbox / backpressure) plus the two cheap
  correctness fixes §4.3 and §4.6.

### 8.7 Phase 3 — Implemented (bounded mailbox / overflow policies)

`WithInboxSize(n)` is now real: `actor/inbox.go` tracks pending messages with an
atomic counter and enforces the bound in `Send`. Overflow behavior is configurable
via `WithOverflowPolicy` / `NewInbox(size, policy)`:

| Policy | Behavior |
|--------|----------|
| `OverflowUnbounded` | default; size ignored (prior behavior) |
| `OverflowBlock` | sender spins (`runtime.Gosched`) until capacity frees — backpressure |
| `OverflowDropNewest` | incoming message dropped silently |
| `OverflowDropOldest` | oldest queued message skipped by the consumer via a drop counter |
| `OverflowDeadletter` | incoming dropped + `DeadLetterEvent` broadcast (default when bounded) |

Correctness details:

- **Poison pills bypass the bound** — `Stop`/`Poison` can never be dropped or blocked.
- `DropOldest` is approximate under concurrency (the skip counter is honored by the
  single consumer); the bound itself is soft by one in-flight batch.
- Dropped `DeadLetterEvent`s are not re-reported, preventing deadletter storms when a
  bounded subscriber inbox overflows.
- `defaultInboxSize` changed 1024 → 0 because the size was previously ignored; this
  preserves the effective unbounded default. `remote/stream_writer.go` passes
  `OverflowUnbounded` explicitly since its size argument is a batch-size hint.
- `Opts.Overflow` / `WithOverflowPolicy` added; `remote.go`'s router
  (`WithInboxSize(1024*1024)`) is now genuinely bounded at ~1M pending.

Tests: `TestInboxBounded{DropNewest,Deadletter,DropOldest,Block}`,
`TestInboxUnboundedIgnoresSize`, `TestBoundedInboxDeadletterEvent` (end-to-end
deadletter broadcast). Full suite passes under `-race`; micro-benchmarks unchanged
(~78ns send, ~3.1µs ping).

### 8.8 Request waiter table + bench harness (v1.3 continuation)

**§3.4 completed:** `Engine` now owns a `waiters` table
(`map[string]chan any` under `waitersMu`) for in-flight requests. `SendLocal`
checks `pid.isResponse()` first and routes replies via `deliverResponse`
(non-blocking; duplicate replies drop rather than stall the responder). A miss
falls through to the registry so user actors with `response/` IDs stay
reachable. The registry `responses` table/`respMu` was removed entirely.
`Response` structs are pooled (`sync.Pool`); the result channel is allocated
fresh per request — pooling it would let an in-flight reply land in a drained,
reused channel. All actor tests pass under `-race`.

**Phase 0 completed:** `_bench` supports `BENCH_ENGINES=1` single-engine local
mode (~1.9M msg/s measured on this box, 0 deadletters, exact send==receive).
The post-storm check now polls for count convergence (120s deadline) instead of
sleeping a fixed 1s.

**Remote delivery fixed (v1.3 continuation):** the distributed stall was **not**
a dRPC/stream-writer throughput problem — it was two regressions introduced by
the Phase 3 bounded-mailbox work, both causing silent message loss:

1. `NewInbox(size, OverflowUnbounded)` overrode an *explicit* Unbounded policy
   to Deadletter whenever `size > 0`. The remote `streamWriter` uses
   `NewInbox(1024, OverflowUnbounded)` (1024 is a batch-size hint), so its inbox
   silently deadlettered ~80% of traffic under load. Fix: the Deadletter
   default now applies only when *no* policy argument is given
   (`len(policies) == 0`); `newProcess` forwards `opts.Overflow` only when it
   is non-zero so `WithInboxSize` keeps its Deadletter default.
2. The stream **router** was spawned `WithInboxSize(1024*1024)` — a size that
   was previously ignored. Once real, storms pushed its inbox past 1M pending
   and the default Deadletter policy dropped ~57% of messages (bench showed
   4.47M deadletters). Internal control-plane mailboxes must not drop, so the
   router is now explicitly unbounded.

Verified: `BENCH_ENGINES=2 BENCH_DURATION=5` — 8,614,929 sent == 8,614,929
received, **0 deadletters**, ~1.7M msg/s sustained end-to-end. Focused repro
tests (single-destination, 2000-actor, and bidirectional topologies) all drain
completely with no loss.
### 8.9 Bench harness latency metrics + profiling fix (v1.3 continuation)

- `BenchmarkLocalPing` and new `BenchmarkRemotePing` (two-engine dRPC
  request/reply on localhost) now report p50/p90/p99/p999 latency via
  `testing.B.ReportMetric` (`*-latency-us` columns). Local ping p50 ≈ 7µs;
  remote ping p50 ≈ 65µs on this box.
- `make bench-profile` regex fixed (`BenchmarkGoactors` → `BenchmarkGoActors`);
  it previously matched no benchmarks and produced empty profiles.
- Storm bench prints a per-engine receive breakdown; drain deadline raised
  to 120s for large storms; deadletter total included in the mismatch error.

## 9. Advanced Features — GitHub Issue Roadmap

The following issue hierarchy turns the open advanced-feature themes into
scoped, testable work. The top-level issues are epics; their child issues
contain implementation requirements and acceptance criteria.

### Recommended delivery order

1. **Foundation:** [actor addressability and PID identity (#1)](https://github.com/envrs/go-actors/issues/1)
   and [stash, priority mailboxes, and backpressure (#6)](https://github.com/envrs/go-actors/issues/6).
   Resolve stable identity and mailbox semantics before building features on them.
2. **Lifecycle and scheduling:** [supervision and actor lifecycle (#3)](https://github.com/envrs/go-actors/issues/3)
   and [scheduling and timer abstraction (#9)](https://github.com/envrs/go-actors/issues/9).
   Health checks are included under the lifecycle epic.
3. **Distributed correctness:** [cluster discovery, leases, and membership (#11)](https://github.com/envrs/go-actors/issues/11)
   before [cluster activation routing and rebalancing (#13)](https://github.com/envrs/go-actors/issues/13).
   Placement policies depend on reliable membership and fencing.
4. **Operations and transport:** [observability and diagnostics (#15)](https://github.com/envrs/go-actors/issues/15)
   and [remote transport reliability (#17)](https://github.com/envrs/go-actors/issues/17).
   Metrics should cover the actor, cluster, and remote behavior introduced above.
5. **Regression prevention and adoption:** [benchmark, profiling, and performance CI (#19)](https://github.com/envrs/go-actors/issues/19)
   and [public API, examples, and migration documentation (#21)](https://github.com/envrs/go-actors/issues/21).
   Add benchmarks alongside each implementation; complete the CI gates and guides
   as the APIs stabilize.

### Issue index

| Area | Epic | Implementation issue |
|------|------|----------------------|
| Addressability and PID identity | [#1](https://github.com/envrs/go-actors/issues/1) | [Named spawning and lookup #2](https://github.com/envrs/go-actors/issues/2) |
| Supervision and lifecycle | [#3](https://github.com/envrs/go-actors/issues/3) | [Supervision policies #4](https://github.com/envrs/go-actors/issues/4); [health checks #5](https://github.com/envrs/go-actors/issues/5) |
| Stash and backpressure | [#6](https://github.com/envrs/go-actors/issues/6) | [Stash/unstash #7](https://github.com/envrs/go-actors/issues/7); [priority lanes and cancellable blocking #8](https://github.com/envrs/go-actors/issues/8) |
| Scheduling and timers | [#9](https://github.com/envrs/go-actors/issues/9) | [Timer wheel and timer APIs #10](https://github.com/envrs/go-actors/issues/10) |
| Discovery and membership | [#11](https://github.com/envrs/go-actors/issues/11) | [Leases and stale-member fencing #12](https://github.com/envrs/go-actors/issues/12) |
| Cluster activation | [#13](https://github.com/envrs/go-actors/issues/13) | [Activation routing policies #14](https://github.com/envrs/go-actors/issues/14) |
| Observability | [#15](https://github.com/envrs/go-actors/issues/15) | [Prometheus metrics and diagnostics #16](https://github.com/envrs/go-actors/issues/16) |
| Remote transport | [#17](https://github.com/envrs/go-actors/issues/17) | [Reconnect backoff and connection health #18](https://github.com/envrs/go-actors/issues/18) |
| Performance CI | [#19](https://github.com/envrs/go-actors/issues/19) | [Regression gates and baselines #20](https://github.com/envrs/go-actors/issues/20) |
| Documentation and migration | [#21](https://github.com/envrs/go-actors/issues/21) | [Advanced API docs and examples #22](https://github.com/envrs/go-actors/issues/22) |

These are a proposed sequence, not release dates. Keep backward compatibility
as the default; settle unresolved API semantics in the relevant epic before
implementation, and add tests and benchmarks with each feature rather than
waiting for the final phase.
