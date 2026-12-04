package main

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// clientIdentityTracker counts the distinct NAT source IDs this process serves.
//
// The IDs stay in memory and are dropped a day after their last packet. Nothing
// about a single client is written to disk: callers get counts, and only a count
// is saved (lifetimeMetrics.UniqueClients). A client that returns after a day, or
// whose traffic spans a restart, is therefore counted again.
//
// The tracker is safe for concurrent use. Observe runs on the packet path and
// takes one shard lock, so packets of different clients rarely wait on each
// other.
type clientIdentityTracker struct {
	shards          [clientIdentityShardCount]clientIdentityShard
	found           atomic.Uint64
	resetGeneration atomic.Uint64
	activeShardHook func(int)
}

const (
	clientIdentityShardCount = 256

	// clientIdentityRetention is the longest window reported.
	clientIdentityRetention = 24 * time.Hour
	clientIdentityClockSkew = time.Minute
)

// clientIdentityShard holds the clients whose ID ends in one byte value.
type clientIdentityShard struct {
	stateLock               sync.Mutex
	clientIdLastPacketTimes map[connect.Id]time.Time
}

// Observe records a packet of the client at the time.
func (self *clientIdentityTracker) Observe(clientId connect.Id, at time.Time) {
	// the last byte of an ID is random, the first ones are a timestamp
	shard := &self.shards[clientId[len(clientId)-1]]
	shard.stateLock.Lock()
	defer shard.stateLock.Unlock()
	last, known := shard.clientIdLastPacketTimes[clientId]
	if known && !at.After(last) && last.Sub(at) <= clientIdentityClockSkew {
		return
	}
	if !known || at.Sub(last) >= clientIdentityRetention {
		self.found.Add(1)
	}
	if shard.clientIdLastPacketTimes == nil {
		shard.clientIdLastPacketTimes = make(map[connect.Id]time.Time)
	}
	shard.clientIdLastPacketTimes[clientId] = at
}

// Found is how many clients this process has found. It never goes down.
func (self *clientIdentityTracker) Found() uint64 {
	return self.found.Load()
}

// Active counts the clients with a packet in the last hour and the last day.
func (self *clientIdentityTracker) Active(now time.Time) (hour, day int) {
	for {
		generation := self.resetGeneration.Load()
		hour, day = 0, 0
		for i := range self.shards {
			shard := &self.shards[i]
			func() {
				shard.stateLock.Lock()
				defer shard.stateLock.Unlock()
				for _, at := range shard.clientIdLastPacketTimes {
					age := now.Sub(at)
					if age < -clientIdentityClockSkew {
						continue
					}
					if age < time.Hour {
						hour++
					}
					if age < clientIdentityRetention {
						day++
					}
				}
			}()
			if self.activeShardHook != nil {
				self.activeShardHook(i)
			}
		}
		if generation == self.resetGeneration.Load() {
			break
		}
	}

	return hour, day
}

// Prune forgets the clients without a packet in the last day.
func (self *clientIdentityTracker) Prune(now time.Time) {
	for i := range self.shards {
		shard := &self.shards[i]
		func() {
			shard.stateLock.Lock()
			defer shard.stateLock.Unlock()
			for clientId, at := range shard.clientIdLastPacketTimes {
				if now.Sub(at) >= clientIdentityRetention {
					delete(shard.clientIdLastPacketTimes, clientId)
				}
			}
		}()
	}
}

// Reset forgets every client, so the ones still active are found again, and
// returns Found as of the reset. It holds every shard while it reads Found, so
// each client found before the reset is in the reading and each one found after
// it is not.
func (self *clientIdentityTracker) Reset() uint64 {
	for i := range self.shards {
		self.shards[i].stateLock.Lock()
	}
	defer func() {
		for i := range self.shards {
			self.shards[i].stateLock.Unlock()
		}
	}()
	for i := range self.shards {
		self.shards[i].clientIdLastPacketTimes = nil
	}
	self.resetGeneration.Add(1)
	return self.found.Load()
}
