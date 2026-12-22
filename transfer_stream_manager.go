package connect

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func DefaultStreamManagerSettings() *StreamManagerSettings {
	return &StreamManagerSettings{
		StreamBufferSettings: DefaultStreamBufferSettings(),
		// WebRtcSettings:       DefaultWebRtcSettings(),
	}
}

func DefaultStreamBufferSettings() *StreamBufferSettings {
	return &StreamBufferSettings{
		ReadTimeout:            time.Duration(-1),
		WriteTimeout:           time.Duration(-1),
		MaxStreamSequenceCount: MemoryLowTierCount(1024, 16),
		P2pTransportSettings:   DefaultP2pTransportSettings(),
	}
}

type StreamManagerSettings struct {
	StreamBufferSettings *StreamBufferSettings
}

type StreamManager struct {
	ctx context.Context

	client *Client

	webRtcManager *WebRtcManager

	streamBuffer *StreamBuffer

	streamManagerSettings *StreamManagerSettings
}

func NewStreamManager(ctx context.Context, client *Client, webRtcManager *WebRtcManager, streamManagerSettings *StreamManagerSettings) *StreamManager {
	streamManager := &StreamManager{
		ctx:                   ctx,
		client:                client,
		streamManagerSettings: streamManagerSettings,
	}

	// webRtcManager := NewWebRtcManager(ctx, streamManagerSettings.WebRtcSettings)

	streamManager.initBuffers(webRtcManager)

	return streamManager
}

func (self *StreamManager) initBuffers(webRtcManager *WebRtcManager) {
	self.webRtcManager = webRtcManager
	self.streamBuffer = NewStreamBuffer(self.ctx, self, self.streamManagerSettings.StreamBufferSettings)
}

func (self *StreamManager) Client() *Client {
	return self.client
}

func (self *StreamManager) WebRtcManager() *WebRtcManager {
	return self.webRtcManager
}

// ReceiveFunction
func (self *StreamManager) Receive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	if source.IsControlSource() {
		for _, frame := range frames {
			// ignore error
			self.handleControlFrame(frame)
		}
	}
}

func (self *StreamManager) handleControlFrame(frame *protocol.Frame) error {
	switch frame.MessageType {
	case protocol.MessageType_TransferStreamOpen, protocol.MessageType_TransferStreamClose, protocol.MessageType_TransferStreamReset:
		if message, err := FromFrame(frame); err == nil {

			streamOpen := func(v *protocol.StreamOpen) error {
				if self.webRtcManager != nil && self.webRtcManager.settings.DisablePeerConnections {
					return nil
				}
				var sourceId *Id
				if v.SourceId != nil {
					sourceId_, err := IdFromBytes(v.SourceId)
					if err != nil {
						return err
					}
					sourceId = &sourceId_
				}

				var destinationId *Id
				if v.DestinationId != nil {
					destinationId_, err := IdFromBytes(v.DestinationId)
					if err != nil {
						return err
					}
					destinationId = &destinationId_
				}

				streamId, err := IdFromBytes(v.StreamId)
				if err != nil {
					return err
				}

				opened, err := self.streamBuffer.OpenStream(sourceId, destinationId, streamId)
				if err != nil {
					return err
				}
				if !opened {
					return fmt.Errorf("stream buffer at capacity for stream %s", streamId)
				}
				return nil
			}

			switch v := message.(type) {
			case *protocol.StreamOpen:
				// counted here and not in streamOpen, which a reset also calls
				// once per stream it re-opens
				streamMetrics.openFrames.Add(1)
				err := streamOpen(v)
				if err != nil {
					return err
				}

			case *protocol.StreamClose:
				streamId, err := IdFromBytes(v.StreamId)
				if err != nil {
					return err
				}

				streamMetrics.closeFrames.Add(1)
				self.streamBuffer.CloseStream(streamId)

			case *protocol.StreamReset:
				streamMetrics.resetFrames.Add(1)
				self.streamBuffer.ResetStreams()
				for _, m := range v.Streams {
					err := streamOpen(m)
					if err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (self *StreamManager) IsStreamOpen(streamId Id) bool {
	return self.streamBuffer.IsStreamOpen(streamId)
}

type StreamBufferSettings struct {
	ReadTimeout  time.Duration
	WriteTimeout time.Duration

	// MaxStreamSequenceCount bounds live stream sequences in this StreamBuffer,
	// including retiring generations still exiting. <= 0 leaves it unbounded.
	MaxStreamSequenceCount int

	P2pTransportSettings *P2pTransportSettings

	// Test seams. Nil in production.
	//
	// P2pTransportNewForTest replaces the real P2pTransport construction in
	// StreamSequence.Run so a test can hand back transports whose context it
	// controls and end one deterministically.
	P2pTransportNewForTest func(sequence *StreamSequence) []*P2pTransport
	// StreamSequenceReapedForTest runs after a StreamSequence exits and its
	// stream map entries are removed, so a test can observe the reap without
	// a timer.
	StreamSequenceReapedForTest func(sequence *StreamSequence)
}

type streamSequenceId struct {
	SourceId       Id
	HasSource      bool
	DestinationId  Id
	HasDestination bool
	StreamId       Id
}

func newStreamSequenceId(sourceId *Id, destinationId *Id, streamId Id) streamSequenceId {
	streamSequenceId := streamSequenceId{
		StreamId: streamId,
	}
	if sourceId != nil {
		streamSequenceId.SourceId = *sourceId
		streamSequenceId.HasSource = true
	}
	if destinationId != nil {
		streamSequenceId.DestinationId = *destinationId
		streamSequenceId.HasDestination = true
	}
	return streamSequenceId
}

// streamSequencesLive is the number of live StreamSequences in this process.
// It moves when a sequence is registered in a StreamBuffer and when its
// goroutine exits and the maps are cleaned - never per packet.
var streamSequencesLive atomic.Int64

// streamSequencesReapedTransportEnded counts sequences that ended because
// their transport's context ended while the sequence's own context was still
// live: the transport gave up on its own rather than a close, reset or
// replacement reaping it. Never touched per packet.
var streamSequencesReapedTransportEnded atomic.Int64

// StreamSequencesLive reports the live stream sequence count for the
// provider's internals reply.
func StreamSequencesLive() uint64 {
	return uint64(streamSequencesLive.Load())
}

// StreamSequencesReapedTransportEnded reports how many sequences have been
// reaped by their transport ending, for the provider's internals reply.
func StreamSequencesReapedTransportEnded() uint64 {
	return uint64(streamSequencesReapedTransportEnded.Load())
}

type StreamBuffer struct {
	ctx context.Context

	streamManager *StreamManager

	streamBufferSettings *StreamBufferSettings

	mutex                     sync.Mutex
	liveSequenceCount         int
	streamSequences           map[streamSequenceId]*StreamSequence
	streamSequencesByStreamId map[Id]*StreamSequence
	sequenceReaped            *Monitor
}

func NewStreamBuffer(ctx context.Context, streamManager *StreamManager, streamBufferSettings *StreamBufferSettings) *StreamBuffer {
	return &StreamBuffer{
		ctx:                       ctx,
		streamManager:             streamManager,
		streamBufferSettings:      streamBufferSettings,
		streamSequences:           map[streamSequenceId]*StreamSequence{},
		streamSequencesByStreamId: map[Id]*StreamSequence{},
		sequenceReaped:            NewMonitor(),
	}
}

func (self *StreamBuffer) ResetStreams() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for k, streamSequence := range self.streamSequences {
		streamSequence.Cancel()
		delete(self.streamSequences, k)
	}
	clear(self.streamSequencesByStreamId)
}

func (self *StreamBuffer) OpenStream(sourceId *Id, destinationId *Id, streamId Id) (bool, error) {
	streamSequenceId := newStreamSequenceId(sourceId, destinationId, streamId)

	initStreamSequence := func(skip *StreamSequence) *StreamSequence {
		counted := false
		for {
			self.mutex.Lock()

			replaced := false
			streamSequence, ok := self.streamSequences[streamSequenceId]
			if ok {
				if skip == nil || skip != streamSequence {
					self.mutex.Unlock()
					streamMetrics.openRequests[streamOpenExisting].Add(1)
					return streamSequence
				} else {
					streamSequence.Cancel()
					delete(self.streamSequences, streamSequenceId)
					if self.streamSequencesByStreamId[streamId] == streamSequence {
						delete(self.streamSequencesByStreamId, streamId)
					}
					replaced = true
				}
			}

			if streamSequenceByStreamId, ok := self.streamSequencesByStreamId[streamId]; ok {
				streamSequenceByStreamId.Cancel()
				delete(self.streamSequencesByStreamId, streamId)
				if existingKey := newStreamSequenceId(streamSequenceByStreamId.sourceId, streamSequenceByStreamId.destinationId, streamId); self.streamSequences[existingKey] == streamSequenceByStreamId {
					delete(self.streamSequences, existingKey)
				}
				replaced = true
			}
			if replaced && !counted {
				streamMetrics.openRequests[streamOpenReplaced].Add(1)
				counted = true
			}

			if self.streamBufferSettings.MaxStreamSequenceCount > 0 &&
				self.liveSequenceCount >= self.streamBufferSettings.MaxStreamSequenceCount {
				// If retiring generations are still exiting (from a replacement
				// or reset), wait outside the mutex for a slot to free rather
				// than bypassing MaxStreamSequenceCount or dropping a reset.
				if len(self.streamSequences) < self.liveSequenceCount {
					reaped := self.sequenceReaped.NotifyChannel()
					self.mutex.Unlock()
					select {
					case <-self.ctx.Done():
						return nil
					case <-reaped:
						continue
					}
				}
				self.mutex.Unlock()
				return nil
			}
			if !counted {
				streamMetrics.openRequests[streamOpenCreated].Add(1)
				counted = true
			}

			streamSequence = NewStreamSequence(self.ctx, self.streamManager, sourceId, destinationId, streamId, self.streamBufferSettings)

			self.liveSequenceCount += 1
			self.streamSequences[streamSequenceId] = streamSequence
			self.streamSequencesByStreamId[streamId] = streamSequence
			self.mutex.Unlock()
			streamSequencesLive.Add(1)
			kind := streamKindOf(sourceId, destinationId)
			streamMetrics.opened[kind].Add(1)
			startedAt := time.Now()
			go HandleError(func() {
				defer func() {
					func() {
						self.mutex.Lock()
						defer self.mutex.Unlock()
						streamSequence.Close()
						// clean up
						if streamSequence == self.streamSequences[streamSequenceId] {
							delete(self.streamSequences, streamSequenceId)
						}
						if streamSequence == self.streamSequencesByStreamId[streamId] {
							delete(self.streamSequencesByStreamId, streamId)
						}
						self.liveSequenceCount -= 1
						streamSequencesLive.Add(-1)
						reason := streamEndCancelled
						if streamSequence.endedByTransport.Load() {
							reason = streamEndTransportEnded
						}
						streamMetrics.closed[kind][reason].Add(1)
						streamMetrics.observeLifetime(kind, time.Since(startedAt))
					}()
					self.sequenceReaped.NotifyAll()
					// the seam runs with the mutex released so a test hook can
					// read the maps
					if reaped := self.streamBufferSettings.StreamSequenceReapedForTest; reaped != nil {
						reaped(streamSequence)
					}
				}()
				streamSequence.Run()
			})
			return streamSequence
		}
	}

	var streamSequence *StreamSequence
	var success bool
	var err error
	for i := 0; i < 2; i += 1 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		default:
		}
		streamSequence = initStreamSequence(streamSequence)
		if streamSequence == nil {
			return false, nil
		}
		if success, err = streamSequence.Open(); err == nil {
			return success, nil
		}
		// sequence closed
	}
	return success, err
}

func (self *StreamBuffer) CloseStream(streamId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if streamSequence, ok := self.streamSequencesByStreamId[streamId]; ok {
		streamSequence.Cancel()
	}
}

func (self *StreamBuffer) IsStreamOpen(streamId Id) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	_, ok := self.streamSequencesByStreamId[streamId]
	return ok
}

type StreamSequence struct {
	ctx    context.Context
	cancel context.CancelFunc

	streamManager *StreamManager

	streamBufferSettings *StreamBufferSettings

	sourceId      *Id
	destinationId *Id
	streamId      Id

	idleCondition *IdleCondition

	// endedByTransport is set when the sequence ended because its transport
	// gave up, as opposed to a close, reset, replacement or shutdown.
	endedByTransport atomic.Bool
}

func NewStreamSequence(
	ctx context.Context,
	streamManager *StreamManager,
	sourceId *Id,
	destinationId *Id,
	streamId Id,
	streamBufferSettings *StreamBufferSettings) *StreamSequence {
	cancelCtx, cancel := context.WithCancel(ctx)

	return &StreamSequence{
		ctx:                  cancelCtx,
		cancel:               cancel,
		streamManager:        streamManager,
		streamBufferSettings: streamBufferSettings,
		sourceId:             sourceId,
		destinationId:        destinationId,
		streamId:             streamId,
		idleCondition:        NewIdleCondition(),
	}
}

func (self *StreamSequence) Open() (bool, error) {
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	return true, nil
}

func (self *StreamSequence) Run() {
	defer self.cancel()

	if self.sourceId == nil || self.destinationId == nil {
		var streamTransport *P2pTransport
		if newForTest := self.streamBufferSettings.P2pTransportNewForTest; newForTest != nil {
			if transports := newForTest(self); len(transports) > 0 {
				streamTransport = transports[0]
			}
		} else {
			clientRouteManager := self.streamManager.Client().RouteManager()

			if self.sourceId != nil {
				streamTransport = NewP2pTransport(
					self.ctx,
					self.streamManager.Client(),
					self.streamManager.WebRtcManager(),
					clientRouteManager,
					clientRouteManager,
					*self.sourceId,
					self.streamId,
					PeerTypeSource,
					self.streamBufferSettings.P2pTransportSettings,
				)
			} else if self.destinationId != nil {
				streamTransport = NewP2pTransport(
					self.ctx,
					self.streamManager.Client(),
					self.streamManager.WebRtcManager(),
					clientRouteManager,
					clientRouteManager,
					*self.destinationId,
					self.streamId,
					PeerTypeDestination,
					self.streamBufferSettings.P2pTransportSettings,
				)
			} else {
				// the stream must have one of source or destination
				self.streamManager.Client().log.V(1).Infof("[sm] s(%s) missing source or destination.\n", self.streamId)
				return
			}
		}

		// This transport is the sequence's only carrier. Its context is a
		// child of self.ctx, so close, reset and replacement still cancel it
		// first; and when the transport's run loop gives up it cancels
		// itself, ending the sequence so the OpenStream cleanup drops it from
		// the maps instead of parking until a close or reset that may never
		// arrive. (The both-sides branch keeps parking on self.ctx alone;
		// joining it is v33.1 scope.)
		if streamTransport != nil {
			<-streamTransport.ctx.Done()
			select {
			case <-self.ctx.Done():
				// an external close, reset or replacement reaped it
			default:
				self.endedByTransport.Store(true)
				streamSequencesReapedTransportEnded.Add(1)
			}
		}
		return
	} else {
		p2pToDestinationRouteManager := NewRouteManager(self.ctx, fmt.Sprintf("->s(%s)", self.streamId))
		p2pToSourceRouteManager := NewRouteManager(self.ctx, fmt.Sprintf("<-s(%s)", self.streamId))

		// to destination
		NewP2pTransport(
			self.ctx,
			self.streamManager.Client(),
			self.streamManager.WebRtcManager(),
			p2pToDestinationRouteManager,
			p2pToSourceRouteManager,
			*self.destinationId,
			self.streamId,
			PeerTypeDestination,
			self.streamBufferSettings.P2pTransportSettings,
		)
		// to source
		NewP2pTransport(
			self.ctx,
			self.streamManager.Client(),
			self.streamManager.WebRtcManager(),
			p2pToSourceRouteManager,
			p2pToDestinationRouteManager,
			*self.sourceId,
			self.streamId,
			PeerTypeSource,
			self.streamBufferSettings.P2pTransportSettings,
		)
		self.streamManager.Client().log.Infof("[sm]s(%s) p2p transports created: to-dest, to-source\n", self.streamId)

		forward := func(routeManager *RouteManager) {
			defer self.cancel()

			mrr := routeManager.OpenMultiRouteReader(TransferPath{
				StreamId: self.streamId,
			})
			defer routeManager.CloseMultiRouteReader(mrr)
			mrw := routeManager.OpenMultiRouteWriter(TransferPath{
				StreamId: self.streamId,
			})
			defer routeManager.CloseMultiRouteWriter(mrw)

			for {
				checkpointId := self.idleCondition.Checkpoint()
				transferFrameBytes, err := mrr.Read(self.ctx, self.streamBufferSettings.ReadTimeout)
				if err != nil {
					return
				}
				if transferFrameBytes == nil {
					// idle timeout
					if self.idleCondition.Close(checkpointId) {
						// close the sequence
						return
					}
					// else the sequence was opened again
					continue
				}
				success, err := mrw.WriteDetailed(self.ctx, transferFrameBytes, self.streamBufferSettings.WriteTimeout)
				if err != nil {
					return
				}
				if !success {
					// drop it — WriteDetailed already returned the buffer
				}
			}
		}

		go HandleError(func() {
			forward(p2pToDestinationRouteManager)
		}, self.cancel)
		go HandleError(func() {
			forward(p2pToSourceRouteManager)
		}, self.cancel)
	}

	select {
	case <-self.ctx.Done():
		return
	}
}

// Cancel is idempotent and safe to call from any goroutine.
func (self *StreamSequence) Cancel() {
	self.cancel()
}

func (self *StreamSequence) Close() {
	self.cancel()
}
