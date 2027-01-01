package connect

import (
	"context"
	"sync/atomic"

	"github.com/urnetwork/connect/protocol"
)

// A provider answers a client on the encryption session that carried the
// request. That session is established by the time a sealed request is
// delivered, so the first reply is sealed too. A session of the provider's own
// would still be in its handshake, and a client that requires encryption
// discards the plaintext reply.

// receiveTransferPacketFunction is ReceivePacketFunction plus the reply key of
// the flow that the packet belongs to.
// A non-nil retryCtx marks a packet that a goroutine of its own flow may offer
// again until it is accepted or retryCtx ends.
type receiveTransferPacketFunction func(retryCtx context.Context, source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte)

// flowReplyKey is the key of the latest packet that a flow's client sent. The
// client can open a new session while a flow is alive, and later replies then
// follow it. The zero value holds no key.
type flowReplyKey struct {
	key atomic.Pointer[TransferKey]
}

// update stores transferKey. It allocates only when the key changes. A packet
// that did not come from a peer has the zero key, which names no session.
func (self *flowReplyKey) update(transferKey TransferKey) {
	if transferKey == (TransferKey{}) {
		return
	}
	if current := self.key.Load(); current != nil && *current == transferKey {
		return
	}
	stored := transferKey
	self.key.Store(&stored)
}

func (self *flowReplyKey) load() TransferKey {
	if current := self.key.Load(); current != nil {
		return *current
	}
	return TransferKey{}
}

// deliver hands one return packet to receiveTransferCallback with the flow's
// key, or to receiveCallback when the flow has no transfer callback.
func (self *flowReplyKey) deliver(
	retryCtx context.Context,
	receiveTransferCallback receiveTransferPacketFunction,
	receiveCallback ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	if receiveTransferCallback != nil {
		receiveTransferCallback(retryCtx, source, self.load(), provideMode, ipPath, packet)
		return
	}
	receiveCallback(source, provideMode, ipPath, packet)
}

// replyOptions returns the send options of a reply to a request that came in
// on transferKey. Every provide mode keeps the companion contract that returns
// always used, so the payer and the counted bytes do not change. Only the
// encryption session, and with it the local contract queue, follows the request.
//
// The handshake frames of that session ride a companion contract by default.
// Replies then share their send sequence. A client configured to send them on
// another contract would run two live sequences for one session, and the peer
// keeps only the newer of the two. Such a client answers on its own session.
func (self *RemoteUserNatProvider) replyOptions(transferKey TransferKey) []any {
	opts := []any{CompanionContract()}
	if transferKey == (TransferKey{}) {
		return opts
	}
	if manager := self.client.EncryptionSessionManager(); manager != nil &&
		!manager.Settings().EncryptionControlUseCompanion {
		return opts
	}
	return append(opts, transferKey)
}
