// The advertised receive window follows the RX budget root's live limit, with
// a floor below which a cut root still leaves a sender one message, and a
// window update publishes a resized window without waiting for new data.
package connect

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// A child's share scales by the admission root's live limit over its nominal
// total, exactly, at most the whole; intermediate parents and the budget's
// own total do not enter it.
func TestTransferMemoryBudgetRootShareFollowsLiveLimit(t *testing.T) {
	root := NewTransferMemoryBudget(mib(8))
	group := NewTransferMemoryBudgetWithParent(mib(12), root)
	rx := NewTransferMemoryBudgetWithParent(mib(6), group)
	if share := rx.rootShareByteCount(mib(6)); share != mib(6) {
		t.Fatalf("an untouched root scaled its child: %d", share)
	}
	root.SetTotalByteCount(mib(4))
	if share := rx.rootShareByteCount(mib(6)); share != mib(3) {
		t.Fatalf("a halved root left its grandchild %d; want %d", share, mib(3))
	}
	group.SetTotalByteCount(mib(1))
	if share := rx.rootShareByteCount(mib(6)); share != mib(3) {
		t.Fatalf("an intermediate parent's role total entered the root share: %d", share)
	}
	root.SetTotalByteCount(mib(16))
	if share := rx.rootShareByteCount(mib(6)); share != mib(6) {
		t.Fatalf("a root above its nominal total raised its child's share: %d", share)
	}
	root.SetTotalByteCount(0)
	if share := rx.rootShareByteCount(mib(6)); share != 0 {
		t.Fatalf("a root cut to nothing left its child a share: %d", share)
	}
	// a root is its own capacity, and an empty nominal total has no share
	root.SetTotalByteCount(mib(2))
	if share := root.rootShareByteCount(mib(8)); share != mib(8) {
		t.Fatalf("a root scaled its own capacity: %d", share)
	}
	empty := NewTransferMemoryBudget(0)
	empty.SetTotalByteCount(mib(1))
	if share := NewTransferMemoryBudgetWithParent(mib(1), empty).rootShareByteCount(mib(1)); share != mib(1) {
		t.Fatalf("a root constructed empty scaled its child: %d", share)
	}
	// the product needs 128 bits; an arbitrary-precision oracle checks it
	wide := NewTransferMemoryBudget(math.MaxInt64)
	leaf := NewTransferMemoryBudgetWithParent(math.MaxInt64, wide)
	for _, limit := range []int64{math.MaxInt64 - 1, math.MaxInt64 / 3, 1} {
		wide.SetTotalByteCount(limit)
		want := new(big.Int).Mul(big.NewInt(math.MaxInt64-2), big.NewInt(limit))
		want.Div(want, big.NewInt(math.MaxInt64))
		if share := leaf.rootShareByteCount(math.MaxInt64 - 2); share != want.Int64() {
			t.Fatalf("the share at limit %d is %d; want %s", limit, share, want.String())
		}
	}
}

// Only a change of a total closes TotalNotify, for every budget in the tree.
// Reservations, releases and a total set to its own value do not.
func TestTransferMemoryBudgetTotalNotifyOnlyOnTotalChange(t *testing.T) {
	root := NewTransferMemoryBudget(mib(8))
	rx := NewTransferMemoryBudgetWithParent(mib(6), root)
	closed := func(notify <-chan struct{}) bool {
		select {
		case <-notify:
			return true
		default:
			return false
		}
	}
	notify := rx.TotalNotify()
	if notify != root.TotalNotify() {
		t.Fatal("a child and its root do not share one notification")
	}
	if !rx.TryReserve(kib(64)) {
		t.Fatal("an empty child refused a reservation")
	}
	rx.Release(kib(64))
	root.SetTotalByteCount(mib(8))
	if closed(notify) {
		t.Fatal("a reservation, a release or an unchanged total closed the notification")
	}
	rx.SetTotalByteCount(mib(5))
	if !closed(notify) {
		t.Fatal("a child's new total did not close its tree's notification")
	}
	notify = rx.TotalNotify()
	if closed(notify) {
		t.Fatal("a new subscription was already closed")
	}
	root.SetTotalByteCount(mib(4))
	if !closed(notify) {
		t.Fatal("the root's new limit did not close the notification")
	}
	AssertEqual(t, root.UsedByteCount(), ByteCount(0))
	AssertEqual(t, rx.UsedByteCount(), ByteCount(0))
}

// The floor bounds only how far the root takes the RX term down. It never
// raises the leaf's own capacity or the logical hold, and a nonpositive floor
// leaves the advertisement as it was before it followed the root.
func TestReceiveWindowRootFloorBoundsTheFollowedTerm(t *testing.T) {
	floor := DefaultReceiveBufferSettings().AdvertisedReceiveWindowRootFloorByteCount
	if floor != kib(16) {
		t.Fatalf("the default floor is %d; want one H1 Pack's 16 KiB", floor)
	}
	const rootByteCount = ByteCount(448 * 1024)
	const rxByteCount = ByteCount(96 * 1024)
	root := NewTransferMemoryBudget(rootByteCount)
	rx := NewTransferMemoryBudgetWithParent(rxByteCount, root)
	settings := &ReceiveBufferSettings{
		ReceiveQueueMaxByteCount:                  math.MaxInt64,
		ReceiveQueueBudget:                        rx,
		AdvertisedReceiveWindowRootFloorByteCount: floor,
	}
	sequence := &ReceiveSequence{receiveBufferSettings: settings}
	cases := []struct {
		limit ByteCount
		want  ByteCount
	}{
		{rootByteCount, rxByteCount},
		{rootByteCount / 2, rxByteCount / 2},
		// 1/7 of the leaf, well under the floor
		{kib(64), floor},
		{0, floor},
	}
	for _, c := range cases {
		root.SetTotalByteCount(c.limit)
		if got := sequence.receiveWindowAdvertisement(); got != c.want {
			t.Errorf("a root limit of %d advertised %d; want %d", c.limit, got, c.want)
		}
	}
	// the floor never raises a logical hold
	settings.ReceiveQueueMaxByteCount = kib(4)
	if got := sequence.receiveWindowAdvertisement(); got != kib(4) {
		t.Errorf("the floor raised the logical hold: %d", got)
	}
	settings.ReceiveQueueMaxByteCount = math.MaxInt64
	// nor a smaller leaf whose own window is below the floor
	small := NewTransferMemoryBudgetWithParent(kib(8), root)
	smallSequence := &ReceiveSequence{receiveBufferSettings: &ReceiveBufferSettings{
		ReceiveQueueMaxByteCount:                  math.MaxInt64,
		ReceiveQueueBudget:                        small,
		AdvertisedReceiveWindowRootFloorByteCount: floor,
	}}
	if got := smallSequence.receiveWindowAdvertisement(); got != kib(8) {
		t.Errorf("the floor raised a leaf whose own window is below it: %d", got)
	}
	// a nonpositive floor ignores the root, as before
	settings.AdvertisedReceiveWindowRootFloorByteCount = 0
	root.SetTotalByteCount(rootByteCount / 2)
	if got := sequence.receiveWindowAdvertisement(); got != rxByteCount {
		t.Errorf("a nonpositive floor still followed the root: %d", got)
	}
	// a standalone RX budget is its own root: its live total alone counts
	settings.AdvertisedReceiveWindowRootFloorByteCount = floor
	standalone := NewTransferMemoryBudget(rxByteCount)
	standalone.SetTotalByteCount(rxByteCount / 2)
	settings.ReceiveQueueBudget = standalone
	if got := sequence.receiveWindowAdvertisement(); got != rxByteCount/2 {
		t.Errorf("a standalone RX budget's live total was scaled again: %d", got)
	}
}

// End to end over two real clients: the receiver advertises its RX budget's
// root limit, and a root resize publishes a window update on the wire
// without waiting for new data.
func TestReceiverWindowUpdateFollowsRootLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	aClientId := NewId()
	bClientId := NewId()

	aSend := make(chan []byte)
	bSend := make(chan []byte)
	aReceive := make(chan []byte)
	bReceive := make(chan []byte)

	type observedAck struct {
		window *uint64
	}
	var mutex sync.Mutex
	var observed []observedAck
	forward := func(in chan []byte, out chan []byte, sniff bool) {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-in:
				if sniff {
					var frame protocol.TransferFrame
					if err := proto.Unmarshal(message, &frame); err == nil && frame.Ack != nil {
						mutex.Lock()
						observed = append(observed, observedAck{window: frame.Ack.ReceiveWindowByteCount})
						mutex.Unlock()
					}
				}
				select {
				case out <- message:
				case <-ctx.Done():
					return
				}
			}
		}
	}
	go forward(aSend, bReceive, false)
	go forward(bSend, aReceive, true)

	const fullWindow = ByteCount(8 * 1024 * 1024)
	root := NewTransferMemoryBudget(fullWindow)
	rx := NewTransferMemoryBudgetWithParent(fullWindow, root)

	provideModes := map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true}
	newSide := func(clientId Id, send chan []byte, receive chan []byte, receiveBudget *TransferMemoryBudget) *Client {
		settings := DefaultClientSettings()
		settings.SendBufferSettings.SequenceBufferSize = 0
		settings.SendBufferSettings.AckBufferSize = 0
		settings.ReceiveBufferSettings.SequenceBufferSize = 0
		settings.ForwardBufferSettings.SequenceBufferSize = 0
		if receiveBudget != nil {
			settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = fullWindow
			settings.ReceiveBufferSettings.ReceiveQueueBudget = receiveBudget
		}
		applyTestEncryptionSettings(settings, encryptionModeOff)
		client := NewClient(ctx, clientId, NewNoContractClientOob(), settings)
		client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{send})
		client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{receive})
		client.ContractManager().SetProvideModes(provideModes)
		return client
	}
	a := newSide(aClientId, aSend, aReceive, nil)
	defer a.Cancel()
	b := newSide(bClientId, bSend, bReceive, rx)
	defer b.Cancel()

	received := make(chan struct{}, 64)
	b.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
		for range frames {
			received <- struct{}{}
		}
	})

	err := a.ContractManager().HandleControlFrame(
		ContractKey{Destination: DestinationId(bClientId)},
		requireContractResult(
			protocol.ProvideMode_Network,
			b.ContractManager().RequireProvideSecretKey(protocol.ProvideMode_Network),
			aClientId,
			bClientId,
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	const n = 4
	for i := 0; i < n; i++ {
		frame, err := ToFrame(&protocol.SimpleMessage{Content: fmt.Sprintf("hi %d", i)}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Send(frame, DestinationId(bClientId), func(err error) {}) {
			t.Fatal("send refused")
		}
	}
	for i := 0; i < n; i++ {
		select {
		case <-received:
		case <-time.After(30 * time.Second):
			t.Fatalf("received %d of %d messages", i, n)
		}
	}

	waitWindow := func(want ByteCount) {
		deadline := time.Now().Add(10 * time.Second)
		for {
			mutex.Lock()
			count := len(observed)
			last := uint64(0)
			if count != 0 {
				if observed[count-1].window == nil {
					mutex.Unlock()
					t.Fatalf("Ack %d has no receive_window_byte_count", count-1)
				}
				last = *observed[count-1].window
			}
			mutex.Unlock()
			if count != 0 && last == uint64(want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("last Ack window %d, want %d after %d Acks", last, want, count)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	countObserved := func() int {
		mutex.Lock()
		defer mutex.Unlock()
		return len(observed)
	}

	waitWindow(fullWindow)
	initialCount := countObserved()
	if initialCount == 0 {
		t.Fatal("no Ack was observed on the wire")
	}

	root.SetTotalByteCount(fullWindow / 2)
	deadline := time.Now().Add(10 * time.Second)
	for {
		mutex.Lock()
		count := len(observed)
		var last uint64
		if count != 0 && observed[count-1].window != nil {
			last = *observed[count-1].window
		}
		mutex.Unlock()
		if count > initialCount && last == uint64(fullWindow/2) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a halved root published no window update: %d Acks, last window %d", count, last)
		}
		time.Sleep(10 * time.Millisecond)
	}

	halfCount := countObserved()
	root.SetTotalByteCount(fullWindow)
	deadline = time.Now().Add(10 * time.Second)
	for {
		mutex.Lock()
		count := len(observed)
		var last uint64
		if count != 0 && observed[count-1].window != nil {
			last = *observed[count-1].window
		}
		mutex.Unlock()
		if count > halfCount && last == uint64(fullWindow) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a regrown root published no window update: %d Acks, last window %d", count, last)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
