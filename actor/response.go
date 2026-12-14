package actor

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// responseSeq provides unique, monotonically increasing response mailbox IDs
// without paying for a full-range rand match on every request.
var responseSeq atomic.Uint64

// responsePool recycles Response structs. The result channel is allocated
// fresh per request: pooling it would let an in-flight reply land in a
// channel that has already been drained and reused by another request.
var responsePool = sync.Pool{
	New: func() any { return &Response{} },
}

// Response is the mailbox for a single in-flight request/response exchange.
// A request is routed to the Response via its short-lived PID; the result is
// delivered on a buffered channel and read by Response.Result().
type Response struct {
	engine  *Engine
	pid     *PID
	result  chan any
	timeout time.Duration
}

func NewResponse(e *Engine, timeout time.Duration) *Response {
	r := responsePool.Get().(*Response)
	r.engine = e
	r.timeout = timeout
	r.result = make(chan any, 1)
	r.pid = NewPID(e.address, responsePrefix+pidSeparator+strconv.FormatUint(responseSeq.Add(1), 36))
	return r
}

func (r *Response) Result() (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	defer func() {
		cancel()
		r.engine.unregisterResponse(r.pid.ID)
		responsePool.Put(r.reset())
	}()

	select {
	case resp := <-r.result:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// reset clears the fields that must not leak into the next pooled use. The
// result channel is kept so a stray Send on a finished Response still targets
// the old (orphaned) channel instead of blocking on nil; NewResponse always
// assigns a fresh channel anyway.
func (r *Response) reset() *Response {
	r.engine = nil
	r.pid = nil
	return r
}

func (r *Response) Send(_ *PID, msg any, _ *PID) {
	r.result <- msg
}

func (r *Response) PID() *PID         { return r.pid }
func (r *Response) Shutdown()         {}
func (r *Response) Start()            {}
func (r *Response) Invoke([]Envelope) {}
