# Benchmark suite for Go Actors

This is a benchmark suite for the Go Actors framework. It spins up a number of engines, a whole lot of actors
and then sends messages between them.

## Running the benchmark
```
make bench
```

By default the suite spins up 10 engines and sends messages *between* them
(distributed mode). To measure the **single-engine hot path** instead:

```
BENCH_ENGINES=1 BENCH_DURATION=10 go run ./_bench/
```

Relevant environment variables:

| Variable | Default | Meaning |
|----------|---------|---------|
| `BENCH_ENGINES` | 10 | number of engines (`1` = single-engine local mode) |
| `BENCH_ACTORS_PER_ENGINE` | 2000 | actors spawned per engine |
| `BENCH_SENDERS` | 20 | concurrent sender goroutines |
| `BENCH_DURATION` | 10 | storm duration in seconds |

For Go-native micro-benchmarks of the local send/request paths see
`micro_test.go` (`go test ./_bench -bench . -benchtime=1s`).

> **Note:** in distributed mode the harness waits up to 120s after the storm
> for in-flight messages to be delivered, then fails if send/receive counts
> diverge. Remote (dRPC) delivery can lag far behind local sends — if the
> check trips, reduce `BENCH_SENDERS`/`BENCH_DURATION` or use
> `BENCH_ENGINES=1` for hot-path numbers. Per-engine receive counts and the
> deadletter total are printed at the end.

## Profiling the benchmark

We can use the `pprof` tool to profile the benchmark. First, we need to run the benchmark with profiling enabled:
```
make bench-profile
```

This will run the benchmark and generate a CPU and a memory profile. We can then use the `pprof` tool to analyze the
profiles. 


## Analyzing the profiles

### For CPU profile, basic view
```
go tool pprof cpu.prof
> web
```

### For Memory profile, basic view
```
go tool pprof mem.prof
> web
```

### Fancy web interface
```
go tool pprof -http=:8080 cpu.prof
```
and 
```
go tool pprof -http=:8080 mem.prof
```