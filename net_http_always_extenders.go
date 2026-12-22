package connect

// Always use extenders (EXTENDER.md E9 of the upstream connect design notes,
// owner request 2026-12-04). The strategy's request and platform dials all go
// through extender dialers while the setting is on.

// Turns always use extenders on or off. On, every request and every platform
// dial of this strategy goes through an extender dialer: the dialers an eval
// draws from are its extender dialers alone, so a round that reaches no
// extender dials nothing else, and the eval keeps trying extenders on its usual
// pacing until its request ends. The extender hint is not read directly
// (GetExtenderHint), and an h3 carrier waits unless the strategy names an
// extender for it (PlatformTransport.waitH3ExtenderPath). Off is the ordinary
// strategy. The default is off.
//
// Turning it on closes the pooled connections of every dialer, and each
// platform transport on this strategy re-dials its live connection now
// (addAlwaysUseExtendersListener). Either change clears the reach state
// (ExtenderUnreachableMonitor). A closed strategy keeps what it had.
func (self *ClientStrategy) SetAlwaysUseExtenders(alwaysUseExtenders bool) {
	if self.alwaysUseExtenders == nil || self.Closed() {
		return
	}
	changed := func() bool {
		self.extenderStateLock.Lock()
		defer self.extenderStateLock.Unlock()
		if !self.alwaysUseExtenders.Set(alwaysUseExtenders) {
			return false
		}
		self.extenderUnreachable.Set(false)
		return true
	}()
	if !changed {
		return
	}
	if self.log.V(1).Enabled() {
		self.log.Infof("[net]always use extenders = %t\n", alwaysUseExtenders)
	}
	if !alwaysUseExtenders {
		return
	}
	self.CloseIdleConnections()
	for _, listener := range self.alwaysUseExtendersListeners.Get() {
		HandleError(listener)
	}
}

// Whether always use extenders is on (SetAlwaysUseExtenders), read without
// subscribing. A bare test strategy reads off.
func (self *ClientStrategy) AlwaysUseExtenders() bool {
	if self.alwaysUseExtenders == nil {
		return false
	}
	return self.alwaysUseExtenders.Value()
}

// The setting, and a channel that closes at its next change. A bare test
// strategy reads off, with a nil channel, which never closes.
func (self *ClientStrategy) alwaysUseExtendersNotify() (bool, chan struct{}) {
	if self.alwaysUseExtenders == nil {
		return false, nil
	}
	return self.alwaysUseExtenders.Get()
}

// While always use extenders is on, whether the last complete dial round of an
// eval reached no extender. False while the setting is off. The first eval an
// extender dialer wins clears it. A failed round reads as unreachable whatever
// failed in it. Never nil on a constructed strategy.
func (self *ClientStrategy) ExtenderUnreachableMonitor() *MonitorValue[bool] {
	return self.extenderUnreachable
}

// Calls `listener` each time always use extenders turns on, with no lock held,
// after the pooled connections closed. Returns the unsubscribe, which may be
// called more than once.
func (self *ClientStrategy) addAlwaysUseExtendersListener(listener func()) func() {
	if self.alwaysUseExtendersListeners == nil {
		return func() {}
	}
	callbackId := self.alwaysUseExtendersListeners.Add(listener)
	return func() {
		self.alwaysUseExtendersListeners.Remove(callbackId)
	}
}

// An eval was won by `dialer`: with always use extenders on, an extender's win
// is one reached.
func (self *ClientStrategy) noteExtenderReached(dialer *clientDialer) {
	if dialer == nil || self.extenderUnreachable == nil || !dialer.IsExtender() {
		return
	}
	self.extenderUnreachable.Set(false)
}

// A complete dial round of an eval won nothing: with always use extenders on,
// no extender was reached.
func (self *ClientStrategy) noteExtenderRoundFailed() {
	if self.extenderUnreachable == nil {
		return
	}
	self.extenderStateLock.Lock()
	defer self.extenderStateLock.Unlock()
	if !self.AlwaysUseExtenders() {
		return
	}
	self.extenderUnreachable.Set(true)
}

// Puts `dialers` in the weighted order an eval tries them in: each dialer's
// chance to come first is its weight's share, the path weight of an extender
// included (EXTENDER.md E8).
func (self *ClientStrategy) shuffleDialers(dialers []*clientDialer, weights map[*clientDialer]float32) {
	WeightedShuffle(dialers, weights)
}
