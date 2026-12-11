package main

import "sync"

// Only live proxied slots are registered. The registry never exports identities.
var proxyUDPSlots = struct {
	sync.Mutex
	slots map[*proxySlotUdp]struct{}
}{slots: make(map[*proxySlotUdp]struct{})}

func trackProxyUDPSlot(slot *proxySlotUdp) func() {
	proxyUDPSlots.Lock()
	proxyUDPSlots.slots[slot] = struct{}{}
	proxyUDPSlots.Unlock()
	return func() {
		proxyUDPSlots.Lock()
		delete(proxyUDPSlots.slots, slot)
		proxyUDPSlots.Unlock()
	}
}

func proxyUDPSlotCounts() [3]int {
	proxyUDPSlots.Lock()
	defer proxyUDPSlots.Unlock()
	var counts [3]int
	for slot := range proxyUDPSlots.slots {
		mode, _ := slot.currentMode()
		switch mode {
		case proxySlotUdpEnabled:
			counts[0]++
		case proxySlotUdpTcpOnly:
			counts[1]++
		default:
			counts[2]++
		}
	}
	return counts
}
