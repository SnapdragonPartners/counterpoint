package appserver

import (
	"context"
	"errors"
	"testing"
)

// A request on an ended context must never reach the child: it could start a
// paid turn nobody is waiting for. With room in the outbox a bare select
// would queue about half of these.
func TestSendRefusesAnEndedContext(t *testing.T) {
	const attempts = 64
	c := &conn{
		outbox:     make(chan []byte, attempts),
		closed:     make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.send(ctx, "live"); err != nil || len(c.outbox) != 1 {
		t.Fatalf("send on a live context: err = %v, queued %d; want it queued", err, len(c.outbox))
	}
	<-c.outbox
	cancel()
	for range attempts {
		if err := c.send(ctx, "late"); !errors.Is(err, context.Canceled) {
			t.Errorf("send = %v, want context.Canceled", err)
		}
	}
	if n := len(c.outbox); n != 0 {
		t.Errorf("%d messages queued on an ended context, want none", n)
	}
}
