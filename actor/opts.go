package actor

import (
	"context"
	"time"
)

const (
	// defaultInboxSize is 0 (unbounded) to preserve the historical behavior:
	// the inbox size was previously ignored by the MPSC queue. Set a positive
	// size via WithInboxSize to enable a bounded mailbox.
	defaultInboxSize   = 0
	defaultMaxRestarts = 3
)

var defaultRestartDelay = 500 * time.Millisecond

type ReceiveFunc = func(*Context)

type MiddlewareFunc = func(ReceiveFunc) ReceiveFunc

type Opts struct {
	Producer     Producer
	Kind         string
	ID           string
	MaxRestarts  int32
	RestartDelay time.Duration
	InboxSize    int
	Overflow     OverflowPolicy
	Middleware   []MiddlewareFunc
	Context      context.Context
}

type OptFunc func(*Opts)

// DefaultOpts returns default options from the given Producer.
func DefaultOpts(p Producer) Opts {
	return Opts{
		Context:      context.Background(),
		Producer:     p,
		MaxRestarts:  defaultMaxRestarts,
		InboxSize:    defaultInboxSize,
		RestartDelay: defaultRestartDelay,
		Middleware:   []MiddlewareFunc{},
	}
}

func WithContext(ctx context.Context) OptFunc {
	return func(opts *Opts) {
		opts.Context = ctx
	}
}

func WithMiddleware(mw ...MiddlewareFunc) OptFunc {
	return func(opts *Opts) {
		opts.Middleware = append(opts.Middleware, mw...)
	}
}

func WithRestartDelay(d time.Duration) OptFunc {
	return func(opts *Opts) {
		opts.RestartDelay = d
	}
}

func WithInboxSize(size int) OptFunc {
	return func(opts *Opts) {
		opts.InboxSize = size
	}
}

// WithOverflowPolicy sets the policy used when a bounded inbox (see
// WithInboxSize) is full. Defaults to OverflowDeadletter when a size is set.
func WithOverflowPolicy(policy OverflowPolicy) OptFunc {
	return func(opts *Opts) {
		opts.Overflow = policy
	}
}

func WithMaxRestarts(n int) OptFunc {
	return func(opts *Opts) {
		opts.MaxRestarts = int32(n)
	}
}

func WithID(id string) OptFunc {
	return func(opts *Opts) {
		opts.ID = id
	}
}
