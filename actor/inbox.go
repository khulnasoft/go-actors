package actor

import (
	"runtime"
	"sync/atomic"

	"github.com/khulnasoft/goactors/mpsc"
)

const (
	defaultThroughput = 300
	messageBatchSize  = 1024 * 4
)

const (
	stopped int32 = iota
	starting
	idle
	running
)

type Scheduler interface {
	Schedule(fn func())
	Throughput() int
}

type goscheduler int

func (goscheduler) Schedule(fn func()) {
	go fn()
}

func (sched goscheduler) Throughput() int {
	return int(sched)
}

func NewScheduler(throughput int) Scheduler {
	return goscheduler(throughput)
}

type Inboxer interface {
	Send(Envelope)
	Start(Processer)
	Stop() error
	Count() int
}

// OverflowPolicy defines what happens when a bounded inbox is full.
type OverflowPolicy int

const (
	// OverflowUnbounded never drops messages; the inbox size is ignored.
	OverflowUnbounded OverflowPolicy = iota
	// OverflowBlock applies backpressure: Send blocks until capacity frees up.
	OverflowBlock
	// OverflowDropNewest drops the incoming message.
	OverflowDropNewest
	// OverflowDropOldest drops the oldest queued message to make room.
	OverflowDropOldest
	// OverflowDeadletter drops the incoming message and reports it as a
	// DeadLetterEvent on the engine's event stream.
	OverflowDeadletter
)

type Inbox struct {
	rb         *mpsc.Queue[Envelope]
	proc       Processer
	scheduler  Scheduler
	procStatus int32
	batch      []Envelope
	maxPending int64
	overflow   OverflowPolicy
	onDrop     func(Envelope)
	pending    atomic.Int64
	dropOldest atomic.Int64
}

// NewInbox returns an Inbox. If size > 0 the inbox is bounded to size pending
// messages and overflow defaults to OverflowDeadletter unless an explicit
// OverflowPolicy is given. A size of 0 (or negative) means unbounded.
func NewInbox(size int, policies ...OverflowPolicy) *Inbox {
	overflow := OverflowUnbounded
	if len(policies) > 0 {
		overflow = policies[0]
	}
	if size > 0 && overflow == OverflowUnbounded {
		overflow = OverflowDeadletter
	}
	maxPending := int64(size)
	if overflow == OverflowUnbounded {
		maxPending = 0
	}
	return &Inbox{
		rb:         mpsc.New[Envelope](),
		scheduler:  NewScheduler(defaultThroughput),
		procStatus: stopped,
		batch:      make([]Envelope, 0, messageBatchSize),
		maxPending: maxPending,
		overflow:   overflow,
	}
}

func (in *Inbox) Send(msg Envelope) {
	// Poison pills are control messages and must never be dropped or blocked.
	_, isPill := msg.Msg.(poisonPill)
	if in.maxPending > 0 && !isPill {
		for {
			if n := in.pending.Add(1); n <= in.maxPending {
				break
			} else {
				in.pending.Add(-1)
			}
			switch in.overflow {
			case OverflowBlock:
				runtime.Gosched()
				continue
			case OverflowDropNewest:
				return
			case OverflowDeadletter:
				if in.onDrop != nil {
					in.onDrop(msg)
				}
				return
			case OverflowDropOldest:
				// Accept the new message anyway; the consumer will skip
				// dropOldest oldest messages instead of delivering them.
				in.pending.Add(1)
				in.dropOldest.Add(1)
				in.rb.Push(msg)
				in.schedule()
				return
			default:
				in.pending.Add(1)
				in.rb.Push(msg)
				in.schedule()
				return
			}
		}
	} else {
		in.pending.Add(1)
	}
	in.rb.Push(msg)
	in.schedule()
}

func (in *Inbox) schedule() {
	if atomic.CompareAndSwapInt32(&in.procStatus, idle, running) {
		in.scheduler.Schedule(in.process)
	}
}

func (in *Inbox) process() {
	in.run()
	if atomic.CompareAndSwapInt32(&in.procStatus, running, idle) && in.rb.Len() > 0 {
		// messages might have been added to the ring-buffer between the last pop and the transition to idle.
		// if this is the case, then we should schedule again
		in.schedule()
	}
}

func (in *Inbox) run() {
	i, t := 0, in.scheduler.Throughput()
	for atomic.LoadInt32(&in.procStatus) != stopped {
		if i > t {
			i = 0
			runtime.Gosched()
		}
		i++

		msgs, ok := in.rb.PopBatch(in.batch, messageBatchSize)
		if !ok || len(msgs) == 0 {
			return
		}

		in.pending.Add(-int64(len(msgs)))
		in.batch = msgs[:0]
		// Honor DropOldest: skip the oldest messages that producers asked to
		// discard when the inbox was full.
		if d := in.dropOldest.Load(); d > 0 {
			k := d
			if k > int64(len(msgs)) {
				k = int64(len(msgs))
			}
			in.dropOldest.Add(-k)
			msgs = msgs[k:]
		}
		if len(msgs) == 0 {
			continue
		}
		in.proc.Invoke(msgs)
	}
}

func (in *Inbox) Start(proc Processer) {
	// transition to "starting" and then "idle" to ensure no race condition on in.proc
	if atomic.CompareAndSwapInt32(&in.procStatus, stopped, starting) {
		in.proc = proc
		atomic.SwapInt32(&in.procStatus, idle)
		in.schedule()
	}
}

func (in *Inbox) Stop() error {
	atomic.StoreInt32(&in.procStatus, stopped)
	return nil
}

func (in *Inbox) Count() int {
	return int(in.rb.Len())
}
