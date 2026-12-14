package update

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

var (
	errPause   = errors.New("download paused")
	errSwitch  = errors.New("download source changed")
	transferID atomic.Uint64
)

type transferKey struct{}

// Transfer belongs to one staging operation. Commands name the current
// request, so a late click cannot cancel a new download.
type Transfer struct {
	mu        sync.Mutex
	stop      context.CancelFunc
	interrupt context.CancelCauseFunc
	wake      chan struct{}
	state     TransferState
	canceled  bool
}

type TransferState struct {
	ID        uint64 `json:"id"`
	Paused    bool   `json:"paused,omitempty"`
	Alternate bool   `json:"alternate,omitempty"`
	CanTest   bool   `json:"canTest,omitempty"`
	Testing   bool   `json:"testing,omitempty"`
	Kept      bool   `json:"kept,omitempty"`
}

func WithTransfer(ctx context.Context) (context.Context, *Transfer) {
	ctx, stop := context.WithCancel(ctx)
	c := &Transfer{stop: stop}
	return context.WithValue(ctx, transferKey{}, c), c
}

func (c *Transfer) Close() { c.stop() }

func (c *Transfer) State() TransferState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *Transfer) Canceled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canceled
}

// Command never waits for the network. A pause closes the request and
// keeps its prefix for the same Range path used after a lost connection.
func (c *Transfer) Command(id uint64, action string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &c.state
	if id == 0 || s.ID != id || c.canceled {
		return false
	}
	switch {
	case action == "cancel":
		c.canceled = true
		c.stop()
	case action == "resume" && s.Paused:
		close(c.wake)
		c.wake = nil
		*s = TransferState{}
	case action == "pause" && c.interrupt != nil:
		c.wake = make(chan struct{})
		*s = TransferState{ID: id, Paused: true}
		c.interrupt(errPause)
		c.interrupt = nil
	case action == "switch" && s.Alternate && c.interrupt != nil:
		*s = TransferState{}
		c.interrupt(errSwitch)
		c.interrupt = nil
	case action == "test" && s.CanTest && !s.Testing:
		s.Testing, s.Kept = true, false
	default:
		return false
	}
	return true
}

func (c *Transfer) wait(ctx context.Context) error {
	if c == nil {
		return ctx.Err()
	}
	c.mu.Lock()
	wake := c.wake
	c.mu.Unlock()
	if wake != nil {
		select {
		case <-ctx.Done():
		case <-wake:
		}
	}
	return ctx.Err()
}

func (c *Transfer) open(cancel context.CancelCauseFunc) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = TransferState{ID: transferID.Add(1)}
	c.interrupt = cancel
}

func (c *Transfer) routes(canTest bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interrupt != nil {
		c.state.Alternate = true
		c.state.CanTest = canTest
	}
}

func (c *Transfer) end() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interrupt = nil
	if !c.state.Paused {
		c.state = TransferState{}
	}
}

func (c *Transfer) tested() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.Testing {
		c.state.Testing = false
		c.state.Kept = true
	}
}
