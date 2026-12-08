package connect

import (
	"context"
	"testing"
)

// Sets the process network country until the test ends.
func setTestNetworkCountryCode(t *testing.T, countryCode string) {
	t.Helper()
	previousCountryCode := NetworkCountryCode()
	SetNetworkCountryCode(countryCode)
	t.Cleanup(func() {
		SetNetworkCountryCode(previousCountryCode)
	})
}

// The directory of one start of the process: whatever `store` holds is loaded
// at construction, and Close writes what the save window still holds. No root
// key is installed, so the stored records stay as they were loaded.
func newTestCountryStoreDirectory(
	t *testing.T,
	clock *testClock,
	store *testExtenderDirectoryStore,
) *ExtenderDirectory {
	t.Helper()
	settings := DefaultExtenderDirectorySettings()
	settings.Now = clock.Now
	settings.NetworkHosts = []string{testExtenderNetworkHost}
	settings.Store = store
	ctx, cancel := context.WithCancel(context.Background())
	directory := NewExtenderDirectory(ctx, settings)
	t.Cleanup(func() {
		directory.Close()
		cancel()
	})
	return directory
}

// A network client built as a bare struct, with none of its loops running, as
// a test builds one to drive a step by hand.
func newTestBareExtenderNetworkClient(t *testing.T, directory *ExtenderDirectory) *ExtenderNetworkClient {
	t.Helper()
	return &ExtenderNetworkClient{
		ctx:           t.Context(),
		log:           NewNoopLogger(),
		directory:     directory,
		settings:      DefaultExtenderNetworkClientSettings(),
		statusMonitor: NewMonitorValue[ExtenderNetworkClientStatus](ExtenderNetworkClientStatus{}),
		wakeMonitor:   NewMonitor(),
		probeWake:     NewMonitor(),
		hintWake:      NewMonitor(),
	}
}
