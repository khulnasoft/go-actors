package actor

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInboxSendAndProcess(t *testing.T) {
	inbox := NewInbox(10)
	processedMessages := make(chan Envelope, 10)
	mockProc := MockProcesser{
		processFunc: func(envelopes []Envelope) {
			for _, e := range envelopes {
				processedMessages <- e
			}
		},
	}
	inbox.Start(mockProc)
	msg := Envelope{}
	inbox.Send(msg)
	select {
	case <-processedMessages: // Message processed
	case <-time.After(time.Second):
		t.Errorf("Message was not processed in time")
	}

	inbox.Stop()
}

func TestInboxSendAndProcessMany(t *testing.T) {
	for i := 0; i < 100000; i++ {
		inbox := NewInbox(10)
		processedMessages := make(chan Envelope, 10)
		mockProc := MockProcesser{
			processFunc: func(envelopes []Envelope) {
				for _, e := range envelopes {
					processedMessages <- e
				}
			},
		}
		inbox.Start(mockProc)
		msg := Envelope{}
		inbox.Send(msg)

		timer := time.NewTimer(time.Second)
		select {
		case <-processedMessages: // Message processed
		case <-timer.C:
			t.Errorf("Message was not processed in time")
		}
		timer.Stop()

		inbox.Stop()
	}
}

type MockProcesser struct {
	processFunc func([]Envelope)
}

func (m MockProcesser) Start() {}
func (m MockProcesser) PID() *PID {
	return nil
}
func (m MockProcesser) Send(*PID, any, *PID) {}
func (m MockProcesser) Invoke(envelopes []Envelope) {
	m.processFunc(envelopes)
}
func (m MockProcesser) Shutdown() {}

func TestInboxStop(t *testing.T) {
	inbox := NewInbox(10)
	done := make(chan struct{})
	mockProc := MockProcesser{
		processFunc: func(envelopes []Envelope) {
			inbox.Stop()
			done <- struct{}{}
		},
	}
	inbox.Start(mockProc)
	inbox.Send(Envelope{})
	<-done
	require.True(t, atomic.LoadInt32(&inbox.procStatus) == stopped)
}

// fillWithoutConsumer sends n envelopes to an inbox whose consumer is not
// running, so messages accumulate up to the bound.
func fillWithoutConsumer(t *testing.T, in *Inbox, n int, tag string) {
	t.Helper()
	for i := 0; i < n; i++ {
		in.Send(Envelope{Msg: tag + string(rune('a'+i))})
	}
}

func TestInboxBoundedDropNewest(t *testing.T) {
	inbox := NewInbox(10, OverflowDropNewest)
	fillWithoutConsumer(t, inbox, 15, "m")
	require.Equal(t, 10, inbox.Count())
}

func TestInboxBoundedDeadletter(t *testing.T) {
	inbox := NewInbox(5, OverflowDeadletter)
	dropped := make(chan Envelope, 10)
	inbox.onDrop = func(env Envelope) { dropped <- env }
	fillWithoutConsumer(t, inbox, 8, "m")
	require.Equal(t, 5, inbox.Count())
	for i := 0; i < 3; i++ {
		select {
		case <-dropped:
		case <-time.After(time.Second):
			t.Fatal("expected dropped message notification")
		}
	}
}

func TestInboxBoundedDropOldest(t *testing.T) {
	inbox := NewInbox(5, OverflowDropOldest)
	// Consumer that records delivered messages.
	delivered := make(chan Envelope, 16)
	mockProc := MockProcesser{
		processFunc: func(envelopes []Envelope) {
			for _, e := range envelopes {
				delivered <- e
			}
		},
	}
	// Fill beyond capacity before the consumer starts.
	fillWithoutConsumer(t, inbox, 8, "m") // m0..m7 queued, dropOldest=3
	inbox.Start(mockProc)

	var got []string
	timeout := time.After(2 * time.Second)
	for len(got) < 5 {
		select {
		case e := <-delivered:
			got = append(got, e.Msg.(string))
		case <-timeout:
			t.Fatalf("expected 5 delivered messages, got %v", got)
		}
	}
	// The 3 oldest messages (ma,mb,mc) must have been skipped.
	require.Equal(t, []string{"md", "me", "mf", "mg", "mh"}, got)
}

func TestInboxBoundedBlock(t *testing.T) {
	inbox := NewInbox(2, OverflowBlock)
	inbox.Send(Envelope{Msg: "a"})
	inbox.Send(Envelope{Msg: "b"})

	done := make(chan struct{})
	go func() {
		inbox.Send(Envelope{Msg: "c"})
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("send should block while inbox is full")
	case <-time.After(50 * time.Millisecond):
	}

	// Draining the inbox must unblock the sender.
	drained := make(chan struct{}, 1)
	mockProc := MockProcesser{
		processFunc: func(envelopes []Envelope) {
			select {
			case drained <- struct{}{}:
			default:
			}
		},
	}
	inbox.Start(mockProc)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked send did not complete after drain")
	}
}

func TestInboxUnboundedIgnoresSize(t *testing.T) {
	inbox := NewInbox(0)
	fillWithoutConsumer(t, inbox, 100, "m")
	require.Equal(t, 100, inbox.Count())
}

// An explicit OverflowUnbounded policy must be honored even when a size is
// given; the Deadletter default only applies when no policy is specified.
// Regression test: the remote streamWriter relies on this to stay unbounded.
func TestInboxExplicitUnboundedPolicy(t *testing.T) {
	inbox := NewInbox(4, OverflowUnbounded)
	fillWithoutConsumer(t, inbox, 100, "m")
	require.Equal(t, 100, inbox.Count())
}
