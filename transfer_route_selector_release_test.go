package connect

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"testing/synctest"
)

// childCountContext is a cancellable parent that counts the children registered
// on it. `context.WithCancel` registers through `AfterFunc` on a parent type it
// does not know, and a child's cancel stops that registration, so `live` is the
// number of children the parent still holds.
type childCountContext struct {
	context.Context
	done chan struct{}

	mutex sync.Mutex
	live  int
}

func newChildCountContext() *childCountContext {
	return &childCountContext{
		Context: context.Background(),
		done:    make(chan struct{}),
	}
}

func (self *childCountContext) Done() <-chan struct{} {
	return self.done
}

func (self *childCountContext) AfterFunc(f func()) func() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.live += 1
	stopped := false
	return func() bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if stopped {
			return false
		}
		stopped = true
		self.live -= 1
		return true
	}
}

func (self *childCountContext) liveCount() int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.live
}

func TestClosedMultiRouteSelectorsAreNotRetainedByTheRouteManagerContext(t *testing.T) {
	parent := newChildCountContext()
	routeManager := NewRouteManager(parent, "test")

	for range 100 {
		writer := routeManager.OpenMultiRouteWriter(DestinationId(NewId()))
		routeManager.CloseMultiRouteWriter(writer)
	}
	if n := parent.liveCount(); n != 0 {
		t.Fatalf("parent context retains %d closed writer selectors", n)
	}

	for range 100 {
		reader := routeManager.OpenMultiRouteReader(DestinationId(NewId()))
		routeManager.CloseMultiRouteReader(reader)
	}
	if n := parent.liveCount(); n != 0 {
		t.Fatalf("parent context retains %d closed reader selectors", n)
	}
}

// A write that is waiting for route capacity when the writer is closed still
// delivers its frame.
func TestMultiRouteWriteInFlightDuringCloseIsDelivered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		routeManager := NewRouteManager(ctx, "test")
		route := make(Route)
		routeManager.UpdateTransport(NewSendGatewayTransport(), []Route{route})
		writer := routeManager.OpenMultiRouteWriter(DestinationId(NewId()))

		frame := []byte("frame")
		result := make(chan error, 1)
		go func() {
			result <- writer.Write(context.Background(), frame, -1)
		}()
		synctest.Wait()

		routeManager.CloseMultiRouteWriter(writer)
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("write ended on close: %v", err)
		default:
		}

		if received := <-route; !bytes.Equal(received, frame) {
			t.Fatalf("received %q", received)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	})
}

// A read that is waiting when the reader is closed still takes the next frame.
func TestMultiRouteReadInFlightDuringCloseIsDelivered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		routeManager := NewRouteManager(ctx, "test")
		route := make(Route)
		routeManager.UpdateTransport(NewReceiveGatewayTransport(), []Route{route})
		reader := routeManager.OpenMultiRouteReader(DestinationId(NewId()))

		type read struct {
			frame []byte
			err   error
		}
		result := make(chan read, 1)
		go func() {
			frame, err := reader.Read(context.Background(), -1)
			result <- read{frame, err}
		}()
		synctest.Wait()

		routeManager.CloseMultiRouteReader(reader)
		synctest.Wait()
		select {
		case r := <-result:
			t.Fatalf("read ended on close: %v", r.err)
		default:
		}
		route <- []byte("frame")

		r := <-result
		if r.err != nil {
			t.Fatal(r.err)
		}
		if !bytes.Equal(r.frame, []byte("frame")) {
			t.Fatalf("received %q", r.frame)
		}
	})
}

// Cancelling the route manager context, or closing a selector, ends a blocked
// write and a blocked read.
func TestMultiRouteSelectorBlockedCallsEnd(t *testing.T) {
	for name, end := range map[string]func(context.CancelFunc, ...*MultiRouteSelector){
		"route manager cancel": func(cancel context.CancelFunc, _ ...*MultiRouteSelector) {
			cancel()
		},
		"selector close": func(_ context.CancelFunc, selectors ...*MultiRouteSelector) {
			for _, selector := range selectors {
				selector.Close()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				routeManager := NewRouteManager(ctx, "test")
				writer := routeManager.OpenMultiRouteWriter(DestinationId(NewId()))
				reader := routeManager.OpenMultiRouteReader(DestinationId(NewId()))

				results := make(chan error, 2)
				go func() {
					results <- writer.Write(context.Background(), []byte("frame"), -1)
				}()
				go func() {
					_, err := reader.Read(context.Background(), -1)
					results <- err
				}()
				synctest.Wait()

				end(cancel, writer.(*MultiRouteSelector), reader.(*MultiRouteSelector))

				for range 2 {
					if err := <-results; err == nil || err.Error() != "Done" {
						t.Fatalf("err = %v", err)
					}
				}
			})
		})
	}
}

// Cancelling the route manager context still ends a call that was in flight
// when its writer was closed, and then drops the link to the selector.
func TestMultiRouteCallInFlightDuringCloseEndsWithTheRouteManager(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := newChildCountContext()
		ctx, cancel := context.WithCancel(parent)
		defer cancel()

		routeManager := NewRouteManager(ctx, "test")
		writer := routeManager.OpenMultiRouteWriter(DestinationId(NewId()))

		result := make(chan error, 1)
		go func() {
			result <- writer.Write(context.Background(), []byte("frame"), -1)
		}()
		synctest.Wait()

		routeManager.CloseMultiRouteWriter(writer)
		cancel()

		if err := <-result; err == nil || err.Error() != "Done" {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestUnregisteredSelectorsStillObserveOwnerShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		manager := NewRouteManager(ctx, "test")
		writer := manager.OpenMultiRouteWriter(DestinationId(NewId()))
		reader := manager.OpenMultiRouteReader(DestinationId(NewId()))
		manager.CloseMultiRouteWriter(writer)
		manager.CloseMultiRouteReader(reader)
		results := make(chan error, 2)
		go func() { results <- writer.Write(context.Background(), []byte("frame"), -1) }()
		go func() { _, err := reader.Read(context.Background(), -1); results <- err }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		for range 2 {
			select {
			case err := <-results:
				if err == nil || err.Error() != "Done" {
					t.Fatalf("shutdown = %v", err)
				}
			default:
				t.Fatal("call stranded after owner shutdown")
			}
		}
	})
}
