package main

import (
	"fmt"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/khulnasoft/goactors/actor"
	"github.com/khulnasoft/goactors/remote"
)

// counterActor counts how many *Message it processed.
type counterActor struct {
	count *atomic.Int64
}

func newCounter(count *atomic.Int64) actor.Producer {
	return func() actor.Receiver {
		return &counterActor{count: count}
	}
}

func (c *counterActor) Receive(ctx *actor.Context) {
	switch ctx.Message().(type) {
	case *Message:
		c.count.Add(1)
	}
}

// BenchmarkLocalSend measures the single-engine, single-sender, single-consumer
// send path (bypassing batching effects are NOT removed: messages accumulate).
func BenchmarkLocalSend(b *testing.B) {
	e, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		b.Fatal(err)
	}
	var count atomic.Int64
	e.Spawn(newCounter(&count), "counter")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Send(e.Registry.GetPID("counter", ""), &Message{})
	}
}

// BenchmarkLocalSendDrop measures pure enqueue throughput to a hot actor that
// continually drains, approximating steady-state send cost.
func BenchmarkLocalSendDrop(b *testing.B) {
	e, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		b.Fatal(err)
	}
	pid := e.Spawn(newCounter(&countBase), "counter")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Send(pid, &Message{})
	}
}

var countBase atomic.Int64

// latencySamples collects per-operation latencies and reports p50/p90/p99/p999
// via testing.B ReportMetric. Sampling is capped to bound memory on long runs.
const maxLatencySamples = 1 << 20

func reportLatency(b *testing.B, samples []time.Duration) {
	if len(samples) == 0 {
		return
	}
	sorted := make([]time.Duration, len(samples))
	copy(sorted, samples)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	pct := func(p float64) time.Duration {
		idx := int(p * float64(len(sorted)-1))
		return sorted[idx]
	}
	b.ReportMetric(float64(pct(0.50).Microseconds()), "p50-latency-us")
	b.ReportMetric(float64(pct(0.90).Microseconds()), "p90-latency-us")
	b.ReportMetric(float64(pct(0.99).Microseconds()), "p99-latency-us")
	b.ReportMetric(float64(pct(0.999).Microseconds()), "p999-latency-us")
}

// BenchmarkLocalPing measures request/response latency (p99 shown by caller).
func BenchmarkLocalPing(b *testing.B) {
	e, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		b.Fatal(err)
	}
	pid := e.Spawn(newPingPong(), "pong")
	samples := make([]time.Duration, 0, min(b.N, maxLatencySamples))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		res, err := e.Request(pid, &Ping{}, time.Second).Result()
		if err != nil {
			b.Fatal(err)
		}
		if _, ok := res.(*Pong); !ok {
			b.Fatalf("unexpected response: %T", res)
		}
		if len(samples) < cap(samples) {
			samples = append(samples, time.Since(start))
		}
	}
	b.StopTimer()
	reportLatency(b, samples)
}

type pingPong struct{}

func newPingPong() actor.Producer {
	return func() actor.Receiver { return &pingPong{} }
}

func (p *pingPong) Receive(ctx *actor.Context) {
	switch ctx.Message().(type) {
	case *Ping:
		ctx.Respond(&Pong{})
	}
}

// freeAddr returns a currently-unused localhost TCP port.
func freeAddr(b *testing.B) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// BenchmarkRemotePing measures request/response latency across the dRPC
// remote path (two engines on localhost). Latency percentiles are reported
// via ReportMetric.
func BenchmarkRemotePing(b *testing.B) {
	addr := freeAddr(b)

	srvRemote := remote.New(addr, remote.NewConfig())
	srv, err := actor.NewEngine(actor.NewEngineConfig().WithRemote(srvRemote))
	if err != nil {
		b.Fatal(err)
	}
	pid := srv.Spawn(newPingPong(), "pong")

	cliRemote := remote.New(freeAddr(b), remote.NewConfig())
	cli, err := actor.NewEngine(actor.NewEngineConfig().WithRemote(cliRemote))
	if err != nil {
		b.Fatal(err)
	}

	// Wait for the stream writer to connect before timing.
	time.Sleep(200 * time.Millisecond)

	samples := make([]time.Duration, 0, min(b.N, maxLatencySamples))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		res, err := cli.Request(pid, &Ping{}, 5*time.Second).Result()
		if err != nil {
			b.Fatal(err)
		}
		if _, ok := res.(*Pong); !ok {
			b.Fatalf("unexpected response: %T", res)
		}
		if len(samples) < cap(samples) {
			samples = append(samples, time.Since(start))
		}
	}
	b.StopTimer()
	reportLatency(b, samples)
}

// BenchmarkConcurrentSenders measures throughput with N senders hitting one actor.
func BenchmarkConcurrentSenders(b *testing.B) {
	e, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		b.Fatal(err)
	}
	var count atomic.Int64
	pid := e.Spawn(newCounter(&count), "counter")

	b.ResetTimer()
	b.SetParallelism(8)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			e.Send(pid, &Message{})
		}
	})
	b.StopTimer()

	// Ensure the actor drains before asserting delivery.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if count.Load() == int64(b.N) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := count.Load(); got != int64(b.N) {
		b.Fatalf("delivered %d of %d messages", got, b.N)
	}
}

var _ = fmt.Sprintf
var _ sync.WaitGroup
