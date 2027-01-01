package connect

// This TCP keeps no copy of what it returns, so a return that the send queue
// accepted and then gave up leaves a hole the flow cannot fill. The flow is
// ended with a reset.

import (
	"context"
	"encoding/binary"
	"sync"
	"time"
)

const (
	// A reset that is lost too is sent again. The usual cause, no contract,
	// takes a minute for each attempt to fail.
	tcpReturnResetAttempts      = 5
	tcpReturnResetRetryInterval = time.Second
)

// tcpReturnContext is the retry context of a flow's returns. It names the flow,
// so that the provider can tell it what became of each return.
type tcpReturnContext struct {
	context.Context
	sequence *TcpSequence
}

// tcpResetContext is the retry context of the reset of a flow that lost a
// return. result takes what became of the reset.
type tcpResetContext struct {
	context.Context
	result func(error)
}

// tcpReturnState is what a flow knows of its returns on their way to the source.
type tcpReturnState struct {
	// its own lock: results arrive while a send sequence exits, and nothing
	// else is taken under it
	lock sync.Mutex
	// the end of the furthest acknowledged return
	acked    bool
	ackedSeq uint32
	// the start of the earliest lost return
	lost    bool
	lostSeq uint32
}

// tcpReturnRange is the sequence space a return takes. ok is false for a packet
// that takes none and for a reset.
func tcpReturnRange(packet []byte) (seq uint32, end uint32, ok bool) {
	if len(packet) < 1 {
		return
	}
	headerByteCount := Ipv6HeaderSize
	if packet[0]>>4 == 4 {
		headerByteCount = int(packet[0]&0x0f) * 4
	}
	if len(packet) < headerByteCount+TcpHeaderSizeWithoutExtensions {
		return
	}
	tcp := packet[headerByteCount:]
	flags := tcp[13]
	byteCount := len(tcp) - int(tcp[12]>>4)*4
	if flags&tcpFlagRst != 0 || byteCount < 0 {
		return
	}
	if flags&tcpFlagSyn != 0 {
		byteCount += 1
	}
	if flags&tcpFlagFin != 0 {
		byteCount += 1
	}
	seq = binary.BigEndian.Uint32(tcp[4:8])
	return seq, seq + uint32(byteCount), 0 < byteCount
}

// returnResult takes what became of one accepted return. The first loss ends a
// live flow. It runs in the send sequence's ack path, so it only records and
// cancels. The flow's own goroutine sends the reset.
func (self *TcpSequence) returnResult(seq uint32, end uint32, err error) {
	state := &self.returnState
	state.lock.Lock()
	defer state.lock.Unlock()

	if err == nil {
		// serial number compare: the sequence space wraps at 2^32
		if !state.acked || 0 < int32(end-state.ackedSeq) {
			state.acked = true
			state.ackedSeq = end
		}
		return
	}
	if state.lost {
		if int32(seq-state.lostSeq) < 0 {
			state.lostSeq = seq
		}
		return
	}
	// a flow that ended owes nothing more, and a newer flow may have its ports
	if self.ctx.Err() != nil {
		return
	}
	state.lost = true
	state.lostSeq = seq
	self.cancel()
}

// resetLostReturns sends the reset a flow owes once it ended for a lost return.
//
// A source that follows RFC 5961 takes only a reset at the next byte it
// expects. That is the end of what it acknowledged, or the first lost byte if
// that comes earlier. A source whose acknowledgements were lost may have more,
// so a second reset goes at the end of what was sent.
func (self *TcpSequence) resetLostReturns() {
	state := &self.returnState
	state.lock.Lock()
	lost, seq := state.lost, state.lostSeq
	if state.acked && int32(state.ackedSeq-seq) < 0 {
		seq = state.ackedSeq
	}
	state.lock.Unlock()
	if !lost {
		return
	}

	var endSeq uint32
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		endSeq = self.receiveSeq
	}()

	go HandleError(func() {
		self.sendReturnReset(seq, 1)
		if endSeq != seq {
			self.sendReturnReset(endSeq, 1)
		}
	})
}

// sendReturnReset offers one reset of an ended flow until the send queue takes
// it or the write timeout passes. No goroutine waits between attempts.
func (self *TcpSequence) sendReturnReset(seq uint32, attempt int) {
	var packet []byte
	var err error
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		packet, err = self.rstAckAt(seq)
	}()
	if err != nil {
		return
	}
	defer MessagePoolReturn(packet)

	ctx, cancel := context.WithTimeout(context.Background(), self.tcpBufferSettings.WriteTimeout)
	defer cancel()
	result := func(err error) {
		if err != nil && attempt < tcpReturnResetAttempts {
			time.AfterFunc(tcpReturnResetRetryInterval, func() {
				HandleError(func() {
					self.sendReturnReset(seq, attempt+1)
				})
			})
		}
	}
	self.replyKey.deliver(tcpResetContext{ctx, result}, self.receiveTransferCallback, self.receiveCallback, self.source, self.provideMode, self.IpPath(), packet)
}

// returnAckCallback is the ack callback of one return to the source, and for a
// reset also what to run when the send queue refuses it. Both are nil for a
// return whose loss its source repairs, which is everything but TCP.
func (self *RemoteUserNatProvider) returnAckCallback(retryCtx context.Context, packet []byte) (ack func(error), refused func(error)) {
	switch v := retryCtx.(type) {
	case tcpResetContext:
		return v.result, v.result
	case tcpReturnContext:
		seq, end, ok := tcpReturnRange(packet)
		if !ok {
			return nil, nil
		}
		return func(err error) {
			// the provider or its client closing fails every return, and the
			// flows are not theirs to end
			if err != nil && (self.client.Ctx().Err() != nil || self.returnCtx != nil && self.returnCtx.Err() != nil) {
				return
			}
			v.sequence.returnResult(seq, end, err)
		}, nil
	}
	return nil, nil
}
