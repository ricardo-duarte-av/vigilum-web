package live

import (
	"errors"
	"testing"
)

func TestHub(t *testing.T) {
	h := NewHub()
	a, cancelA, err := h.Subscribe(1)
	if err != nil {
		t.Fatal(err)
	}
	b, cancelB, _ := h.Subscribe(1)
	other, cancelOther, _ := h.Subscribe(2)
	defer cancelOther()

	h.Publish(1, Changed)
	if got := <-a; got != Changed {
		t.Fatalf("a got %q", got)
	}
	if got := <-b; got != Changed {
		t.Fatalf("b got %q", got)
	}
	select {
	case e := <-other:
		t.Fatalf("user 2 got user 1's event %q", e)
	default:
	}

	// A slow listener never blocks the publisher.
	for range 100 {
		h.Publish(1, New)
	}
	cancelA()
	cancelA() // twice is fine
	if _, ok := <-drain(a); ok {
		t.Fatal("a still open after cancel")
	}
	if h.Listeners(1) != 1 {
		t.Fatalf("listeners = %d", h.Listeners(1))
	}
	cancelB()
	if h.Listeners(1) != 0 {
		t.Fatal("user 1 still listed")
	}
}

func TestHubLimitAndClose(t *testing.T) {
	h := NewHub()
	for range MaxPerUser {
		if _, _, err := h.Subscribe(1); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := h.Subscribe(1); !errors.Is(err, ErrTooMany) {
		t.Fatalf("err = %v", err)
	}
	ch, cancel, _ := h.Subscribe(2)
	h.Close()
	if _, ok := <-ch; ok {
		t.Fatal("channel open after Close")
	}
	cancel() // after Close is fine
	if _, _, err := h.Subscribe(3); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v", err)
	}
	var nilHub *Hub
	nilHub.Publish(1, Changed) // no hub configured: no-op
}

// drain empties ch and returns it, to check whether it is closed.
func drain(ch <-chan string) <-chan string {
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return ch
			}
		default:
			return ch
		}
	}
}
