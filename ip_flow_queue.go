package connect

// The queue of a flow is a channel that starts small. The first time it fills,
// the producer moves to a channel with the full buffer, so only a flow that
// builds a backlog pays for one. The full size is the settings' buffer size, as
// before. While the small channel drains, the queue can hold up to
// flowQueueInitialSize items more than that.
//
// One producer at a time may call offer, in and close. Each consumer reads
// through its own cursor: take the head, receive from out, and when the channel
// is closed call advance before treating the queue as closed.
const flowQueueInitialSize = 8

type flowQueueSegment[T any] struct {
	items chan T
	// set before items is closed, so a consumer that sees the close reads it safely
	next *flowQueueSegment[T]
}

type flowQueue[T any] struct {
	first flowQueueSegment[T]
	tail  *flowQueueSegment[T]
	max   int
}

func newFlowQueue[T any](max int) *flowQueue[T] {
	q := &flowQueue[T]{max: max}
	q.first.items = make(chan T, min(max, flowQueueInitialSize))
	q.tail = &q.first
	return q
}

// head is where a consumer starts.
func (self *flowQueue[T]) head() flowQueueCursor[T] {
	return flowQueueCursor[T]{segment: &self.first}
}

// in is the channel to send on when offer has refused and the caller will wait.
func (self *flowQueue[T]) in() chan<- T {
	return self.tail.items
}

// offer queues item without waiting, growing the queue if needed. It returns
// false when the queue holds its maximum.
func (self *flowQueue[T]) offer(item T) bool {
	select {
	case self.tail.items <- item:
		return true
	default:
	}
	if self.max <= cap(self.tail.items) {
		return false
	}
	grown := &flowQueueSegment[T]{items: make(chan T, self.max)}
	grown.items <- item
	self.tail.next = grown
	close(self.tail.items)
	self.tail = grown
	return true
}

func (self *flowQueue[T]) close() {
	close(self.tail.items)
}

type flowQueueCursor[T any] struct {
	segment *flowQueueSegment[T]
}

func (self *flowQueueCursor[T]) out() <-chan T {
	return self.segment.items
}

// advance moves past a closed channel. It returns false when the queue itself is
// closed. Call it only after a receive from out reported the channel closed.
func (self *flowQueueCursor[T]) advance() bool {
	if self.segment.next == nil {
		return false
	}
	self.segment = self.segment.next
	return true
}
