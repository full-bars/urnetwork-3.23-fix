// A provider's half of claiming a Top 200 spot from the network's app. The checks
// and the signing are package fleetdevice; this file gives it a place to save what
// it receives and a place to say why it stopped.
//
// A running provider asks the server, slowly and with jitter, whether its network
// chose it. Almost always the answer is no, and nothing else happens. When the
// answer is a binding under a hotkey its network's coldkey authorized, it checks it,
// signs with the client key it already holds, saves the result in its state
// directory and sends the signature. The operator runs no command, and the fleet's
// hotkey is never on this host. Operators who hold their own hotkey keep using
// `provider fleet sign` and `provider fleet bind`: the server sends a device work
// only for a coldkey-authorized hotkey, so theirs never sign anything by themselves.
//
// `provide --no-fleet-auto-sign`, or URNETWORK_FLEET_AUTO_SIGN=0 for a service, asks
// for nothing and signs nothing.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/docopt/docopt-go"
	"golang.org/x/net/proxy"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urfoundation/sn/operatorlist"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/fleetdevice"
	"github.com/urnetwork/connect/internal/durablesync"
)

// Off with 0, false, off or no. A service keeps it from its environment, and every
// child of --all-operators inherits it.
const fleetAutoSignEnv = "URNETWORK_FLEET_AUTO_SIGN"

// Whether this run asks for and signs Top 200 bindings: unless its operator opted out.
func fleetAutoSignEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(fleetAutoSignEnv))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// Turns off in the environment what a provide's flag turns off. The environment
// is what every slot of the run and every operator child of --all-operators
// reads, and a child of an older release ignores a variable where it would
// refuse a flag it doesn't know.
func applyNoFleetAutoSignFlag(opts docopt.Opts) {
	if off, _ := opts.Bool("--no-fleet-auto-sign"); off {
		os.Setenv(fleetAutoSignEnv, "0")
	}
}

// The directory under the provider state directory. Not a .provider name: the key's
// custody counts those as a retained identity.
const providerFleetStateDirName = "fleet-binding"

// Held for one read, or one compare and rename. The lock file is this plus ".lock".
const providerFleetLockFileName = "store"

const providerFleetLockTimeout = 5 * time.Second

// providerFleetStore saves one client's state as one file, durably, before its
// signature leaves. Slots on one host share a client key under separate client ids,
// so each slot has its own file and signs for its own id.
//
// `provider fleet leave` and `provider fleet reset` write the same file from another
// process while the provider runs. A check takes as long as the server does, so it
// could save what it read before a leave over what the leave wrote, and the device
// would sign again. A save over anything this store didn't read is refused, and a
// refused save sends no signature.
type providerFleetStore struct {
	path string

	stateLock sync.Mutex
	// the text this store last read or wrote, "" for no file
	seen string
	// the last save was refused because another process had written
	overtaken bool
}

func newProviderFleetStore(stateDir string, clientId connect.Id) *providerFleetStore {
	return &providerFleetStore{path: filepath.Join(stateDir, providerFleetStateDirName, clientId.String()+".json")}
}

// Another process never waits long for this one, nor this one for a process that
// stopped while it held the lock.
func (self *providerFleetStore) lock() (unlock func(), err error) {
	path := filepath.Join(filepath.Dir(self.path), providerFleetLockFileName)
	deadline := time.Now().Add(providerFleetLockTimeout)
	for {
		// no error and no unlock: someone else holds it
		unlock, err := tryClientIdentityCleanupLock(path)
		if err != nil || unlock != nil {
			return unlock, err
		}
		if !time.Now().Before(deadline) {
			return nil, errors.New("the fleet state is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (self *providerFleetStore) LoadSnFleetDeviceState() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.overtaken = false
	// a rename is whole without the lock, but Windows refuses one over a file that
	// is being read. A new device has no directory to lock, and nothing to read
	if unlock, err := self.lock(); err == nil {
		defer unlock()
	}
	self.seen = readProviderFleetFile(self.path)
	return self.seen
}

func (self *providerFleetStore) SaveSnFleetDeviceState(stateJson string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.overtaken = false
	if err := os.MkdirAll(filepath.Dir(self.path), 0700); err != nil {
		return false
	}
	unlock, err := self.lock()
	if err != nil {
		return false
	}
	defer unlock()
	if readProviderFleetFile(self.path) != self.seen {
		self.overtaken = true
		return false
	}
	if err := writeProviderFleetFile(self.path, []byte(stateJson)); err != nil {
		return false
	}
	self.seen = stateJson
	return true
}

// Runs one leave or reset, and again when a running provider's check wrote between its
// read and its save.
func (self *providerFleetStore) retryOvertaken(change func() error) error {
	for range 4 {
		err := change()
		if err == nil {
			return nil
		}
		self.stateLock.Lock()
		overtaken := self.overtaken
		self.stateLock.Unlock()
		if !overtaken {
			return err
		}
	}
	return change()
}

// A read that fails answers text that isn't a state, which stops signing. Answering
// "" would pin the next coldkey as if this were a new device.
func readProviderFleetFile(path string) string {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "unreadable"
	}
	if len(raw) == 0 {
		return "empty"
	}
	return string(raw)
}

// One rename over a synced file, then a synced directory, so a crash leaves the old
// state or the new one and a saved state survives power loss.
func writeProviderFleetFile(path string, content []byte) (returnErr error) {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if returnErr != nil {
			_ = temporary.Close()
			_ = os.Remove(temporary.Name())
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return err
	}
	if _, err := temporary.Write(content); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return err
	}
	// a state a crash could revert must not send a signature
	return durablesync.SyncParent(path)
}

// providerFleetLog says what auto-signing did, once per change, so a provider that
// was refused says why and doesn't repeat itself every check.
type providerFleetLog struct {
	provider int
	out      io.Writer

	stateLock sync.Mutex
	last      string
}

func (self *providerFleetLog) SnFleetDeviceChecked(result *fleetdevice.SnFleetDeviceCheckResult) {
	line := ""
	switch result.Action {
	case fleetdevice.SnFleetDeviceActionPinned:
		line = "saw this network's payout consent and pinned its coldkey"
	case fleetdevice.SnFleetDeviceActionSigned:
		line = fmt.Sprintf("signed its Top 200 fleet binding, generation %d", result.Generation)
	case fleetdevice.SnFleetDeviceActionResent:
		line = fmt.Sprintf("sent its saved Top 200 fleet binding again, generation %d", result.Generation)
	case fleetdevice.SnFleetDeviceActionRefused:
		// also with no binding offered, when the network's keys aren't the pinned ones
		line = fmt.Sprintf("signs no Top 200 fleet binding (%s): %s", result.RefusalCode, result.RefusalMessage)
		switch result.RefusalCode {
		case fleetdevice.SnFleetRefusalColdkeyChanged, fleetdevice.SnFleetRefusalHotkeyChanged, fleetdevice.SnFleetRefusalLeft, fleetdevice.SnFleetRefusalStateUnreadable:
			line += " The reset is: provider fleet reset"
		}
	default:
		return
	}
	if result.SendFailed && result.Action != fleetdevice.SnFleetDeviceActionRefused {
		line += "; the server didn't take it, so it will try again"
	}
	line = providerFleetLogText(line)
	self.stateLock.Lock()
	repeated := line == self.last
	self.last = line
	self.stateLock.Unlock()
	if !repeated {
		fmt.Fprintf(self.out, "provider %d %s\n", self.provider, line)
	}
}

// One bounded line of plain text: a refusal quotes what the server sent.
func providerFleetLogText(text string) string {
	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, text)
	if runes := []rune(text); 1000 < len(runes) {
		text = string(runes[:1000]) + "..."
	}
	return text
}

// startProviderFleetAutoSign runs one slot's checks until the slot ends. Nothing
// here can stop providing: a store or server that fails only means no binding.
// byJwt is the slot's live client JWT, and clientStrategy dials as the slot does.
func startProviderFleetAutoSign(ctx context.Context, apiUrl string, clientStrategy *connect.ClientStrategy, byJwt func() string, clientId connect.Id, clientKeySeed []byte, provider int, out io.Writer) (stop func()) {
	stateDir, err := providerStateDir()
	if err != nil {
		fmt.Fprintf(out, "provider %d Top 200 auto-signing is off: %v\n", provider, err)
		return func() {}
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	device := fleetdevice.NewSnFleetDeviceWithClientKey(fleetdevice.NewApi(apiUrl, clientStrategy, byJwt), clientId, clientKeySeed, newProviderFleetStore(stateDir, clientId))
	go func() {
		defer close(done)
		defer func() {
			if cause := recover(); cause != nil {
				fmt.Fprintf(out, "provider %d Top 200 auto-signing stopped: %v\n", provider, cause)
			}
		}()
		device.RunWithContext(runCtx, &providerFleetLog{provider: provider, out: out})
	}()
	return func() {
		cancel()
		<-done
	}
}

// One state directory of this host: its own, or one operator's under
// --all-operators, which has its own client key, proxy file and clients.
type providerFleetHome struct {
	// where proxy files and the client JWT store are
	dir string
	// where .provider.key and fleet-binding/ are
	keyDir string
	// where this operator's endpoint pin is, "" for this host's own directory
	operatorDir string
	// the operator's domain, "" for this host's own directory
	operator string
}

// One device of this host: a slot's client id and credential.
type providerFleetSlot struct {
	home          *providerFleetHome
	proxySettings *connect.ProxySettings
	token         string
	clientId      connect.Id
}

func (self *providerFleetSlot) String() string {
	if self.home.operator != "" {
		return fmt.Sprintf("client %s (%s)", self.clientId, self.home.operator)
	}
	return fmt.Sprintf("client %s", self.clientId)
}

// This host's directory and each operator's below it.
func readProviderFleetHomes(dir string, keyDir string) ([]*providerFleetHome, error) {
	homes := []*providerFleetHome{{dir: dir, keyDir: keyDir}}
	entries, err := os.ReadDir(filepath.Join(dir, "operators"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			// the operator's directory is its child's HOME
			operatorDir := operatorlist.DomainStateDir(dir, entry.Name())
			state := filepath.Join(operatorDir, operatorStateSubdirectory)
			// a set URNETWORK_STATE_DIR is inherited, and holds every child's key
			operatorKeyDir := state
			if strings.TrimSpace(os.Getenv("URNETWORK_STATE_DIR")) != "" {
				operatorKeyDir = keyDir
			}
			homes = append(homes, &providerFleetHome{dir: state, keyDir: operatorKeyDir, operatorDir: operatorDir, operator: entry.Name()})
		}
	}
	return homes, nil
}

// The slots of one state directory with a client identity: the direct one, or one
// per proxy. A slot that never registered has nothing to leave, and a store that
// can't be read is a failure of its own. It reads the store and changes nothing.
func (self *providerFleetHome) slots() (slots []*providerFleetSlot, failures []error) {
	proxies, failures := self.proxies()
	storePath := filepath.Join(self.dir, providerClientHistoryFile)
	entries := map[string]clientJWTEntry{}
	raw, err := os.ReadFile(storePath)
	if err == nil {
		err = json.Unmarshal(raw, &entries)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, append(failures, fmt.Errorf("%s: %w", storePath, err))
	}
	seen := map[connect.Id]bool{}
	// The direct slot runs beside the proxy slots, so it is always looked for.
	for _, proxySettings := range append([]*connect.ProxySettings{nil}, proxies...) {
		entry, ok := entries[jwtStoreKey(proxySettings)]
		if !ok || entry.ByClientJWT == "" {
			continue
		}
		clientId, err := providerFleetClientId(entry.ByClientJWT)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", storePath, err))
			continue
		}
		if !seen[clientId] {
			seen[clientId] = true
			slots = append(slots, &providerFleetSlot{home: self, proxySettings: proxySettings, token: entry.ByClientJWT, clientId: clientId})
		}
	}
	return slots, failures
}

// The client a client JWT names, read unverified: it only picks the state file.
func providerFleetClientId(token string) (connect.Id, error) {
	claims := gojwt.MapClaims{}
	if _, _, err := gojwt.NewParser().ParseUnverified(token, claims); err != nil {
		return connect.Id{}, err
	}
	clientId, ok := claims["client_id"].(string)
	if !ok || clientId == "" {
		return connect.Id{}, errors.New("client JWT has no client_id")
	}
	return connect.ParseId(clientId)
}

// The proxies a run of this directory launches: its proxy file, or else its
// saved proxy list, and the ones it got from URLs.
func (self *providerFleetHome) proxies() (proxies []*connect.ProxySettings, failures []error) {
	failed := func(name string, err error) {
		failures = append(failures, fmt.Errorf("%s: read %s: %w", self.dir, name, err))
	}
	state, err := readProxyStateFrom(filepath.Join(self.dir, "proxy.state"))
	if err != nil {
		failed("proxy.state", err)
	}
	if state != nil && state.Source != "" {
		proxies, err = readProxySettingsFromFile(state.Source)
		if err != nil {
			failed(state.Source, err)
		}
	} else {
		proxyConfig := &ProxyConfig{}
		raw, err := os.ReadFile(filepath.Join(self.dir, "proxy"))
		if err == nil {
			err = json.Unmarshal(raw, proxyConfig)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failed("the proxy list", err)
		} else {
			for address, key := range proxyConfig.Servers {
				if settings := internalServerSettings(proxyConfig, address, key); settings.Address != "" {
					proxies = append(proxies, settings)
				}
			}
		}
	}
	urlState, err := readProxyURLStateFrom(filepath.Join(self.dir, "proxy_url.json"))
	if err != nil {
		failed("proxy_url.json", err)
		return proxies, failures
	}
	listed := map[string]bool{}
	for _, settings := range proxies {
		listed[settings.Address] = true
	}
	// every cached entry, also one the quality bar no longer launches: it may
	// have been bound while it ran
	for address, entry := range urlState.Cache {
		if listed[address] {
			continue
		}
		settings := &connect.ProxySettings{Network: "tcp", Address: address}
		if entry.User != "" || entry.Password != "" {
			settings.Auth = &proxy.Auth{User: entry.User, Password: entry.Password}
		}
		proxies = append(proxies, settings)
	}
	return proxies, failures
}

// Where this directory's credentials go: the network this host chose, or the
// operator's own pinned api. An operator's credentials never go to --api_url, which
// names one network.
func (self *providerFleetHome) apiUrl(opts docopt.Opts) (string, error) {
	if self.operator == "" {
		return resolveApiUrl(opts)
	}
	return providerFleetPinnedApiUrl(self.operatorDir)
}

// The api an operator's directory pinned (sn operatorlist.CheckPin wrote it). It
// never moves or repairs a pin.
func providerFleetPinnedApiUrl(operatorDir string) (string, error) {
	path := filepath.Join(operatorDir, "operator-endpoints.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var pinned struct {
		ApiUrl     string `json:"api_url"`
		ConnectUrl string `json:"connect_url"`
	}
	if err := json.Unmarshal(raw, &pinned); err != nil || pinned.ApiUrl == "" || pinned.ConnectUrl == "" {
		return "", fmt.Errorf("the endpoint pin %s is unreadable", path)
	}
	return pinned.ApiUrl, nil
}

func (self *providerFleetHome) clientKey() ([]byte, error) {
	seed, err := os.ReadFile(filepath.Join(self.keyDir, ".provider.key"))
	if errors.Is(err, os.ErrNotExist) || err == nil && len(seed) == 0 {
		return nil, errors.New("this device has no client key (.provider.key), so it can't leave. A binding made under a lost key runs to its end")
	}
	return seed, err
}

// Every slot of this host, and what of it can't be read: the rest still leaves.
func readProviderFleetSlots() (slots []*providerFleetSlot, failures []error, err error) {
	dir := mustStateDir()
	if dir == "" {
		return nil, nil, errors.New("cannot determine the provider state directory (~/.urnetwork)")
	}
	keyDir, err := providerStateDir()
	if err != nil {
		return nil, nil, err
	}
	homes, err := readProviderFleetHomes(dir, keyDir)
	if err != nil {
		return nil, nil, err
	}
	for _, home := range homes {
		homeSlots, homeFailures := home.slots()
		slots = append(slots, homeSlots...)
		failures = append(failures, homeFailures...)
	}
	if len(slots) == 0 && len(failures) == 0 {
		return nil, nil, errors.New("this device has no client identity: it was never bound")
	}
	return slots, failures, nil
}

const (
	// for one slot, so a dead proxy costs its own slot and no other
	providerFleetLeaveTimeout = 2 * time.Minute
	// slots leaving at once: a host may run thousands
	providerFleetLeaveParallel = 32
)

// The last sentence of the easy flows' funds disclaimer (the apps show the whole text):
// Leave signs with the client key, and the fleet's keys are never on this host.
const providerFleetFundsDisclaimer = "URnetwork does not touch and is not responsible for any user funds."

// fleetLeave implements `provider fleet leave`: every slot of this host signs a
// revocation with the client key and the relay sends it. No manifest, no RPC
// endpoint, no relayer key. Each slot is back in the pool from the next epoch. Run
// again, it finishes the slots that failed.
func fleetLeave(opts docopt.Opts, stdout io.Writer) error {
	slots, failures, err := readProviderFleetSlots()
	if err != nil {
		return err
	}
	type access struct {
		apiUrl string
		seed   []byte
		err    error
	}
	accesses := map[*providerFleetHome]*access{}
	for _, slot := range slots {
		if accesses[slot.home] != nil {
			continue
		}
		homeAccess := &access{}
		accesses[slot.home] = homeAccess
		homeAccess.apiUrl, homeAccess.err = slot.home.apiUrl(opts)
		if homeAccess.err == nil {
			homeAccess.seed, homeAccess.err = slot.home.clientKey()
		}
		if homeAccess.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", slot.home.dir, homeAccess.err))
		}
	}

	var stateLock sync.Mutex
	left := 0
	slotFailures := make([]error, len(slots))
	running := make(chan struct{}, providerFleetLeaveParallel)
	var wg sync.WaitGroup
	for i, slot := range slots {
		homeAccess := accesses[slot.home]
		if homeAccess.err != nil {
			continue
		}
		running <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-running }()
			line, err := fleetLeaveSlot(homeAccess.apiUrl, homeAccess.seed, slot)
			if err != nil {
				slotFailures[i] = fmt.Errorf("%s: %w", slot, err)
				return
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			left += 1
			fmt.Fprintf(stdout, "%s %s\n", slot, line)
		}()
	}
	wg.Wait()
	if 0 < left {
		fmt.Fprintln(stdout, providerFleetFundsDisclaimer)
	}
	err = errors.Join(append(failures, slotFailures...)...)
	if err != nil {
		return fmt.Errorf("%w\n%d of %d devices left. Run provider fleet leave again to finish", err, left, len(slots))
	}
	return nil
}

func fleetLeaveSlot(apiUrl string, seed []byte, slot *providerFleetSlot) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), providerFleetLeaveTimeout)
	defer cancel()
	strategySettings := connect.DefaultClientStrategySettings()
	strategySettings.ProxySettings = slot.proxySettings
	strategy := connect.NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	token := slot.token
	api := fleetdevice.NewApi(apiUrl, strategy, func() string { return token })
	store := newProviderFleetStore(slot.home.keyDir, slot.clientId)
	device := fleetdevice.NewSnFleetDeviceWithClientKey(api, slot.clientId, seed, store)
	var outcome *fleetdevice.SnFleetDeviceLeaveOutcome
	err := store.retryOvertaken(func() (err error) {
		outcome, err = device.LeaveSync(ctx)
		return err
	})
	var status *connect.HttpStatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		// it saved that it left before it asked
		return "has nothing to leave: its operator has no Top 200 spots. It won't sign a binding until you run provider fleet reset.", nil
	}
	if err != nil {
		return "", err
	}
	if outcome.EffectiveEpoch == 0 {
		return "left. It had nothing on chain to end, and it won't sign a binding until you run provider fleet reset.", nil
	}
	return fmt.Sprintf("left its fleet: it's back in the pool from epoch %d. It won't sign another binding until you run provider fleet reset.", outcome.EffectiveEpoch), nil
}

// fleetReset implements `provider fleet reset`: after a person decided a changed
// coldkey or hotkey is real, or wants a device that left back in, each slot forgets
// what it pinned and pins again at the next consent it sees. It asks no server.
func fleetReset(stdout io.Writer) error {
	slots, failures, err := readProviderFleetSlots()
	if err != nil {
		return err
	}
	for _, slot := range slots {
		// the api is only who the slot is signed in as
		token := slot.token
		api := fleetdevice.NewApi(DefaultApiUrl, nil, func() string { return token })
		store := newProviderFleetStore(slot.home.keyDir, slot.clientId)
		err := store.retryOvertaken(fleetdevice.NewSnFleetDeviceWithClientKey(api, slot.clientId, nil, store).Reset)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", slot, err))
			continue
		}
		fmt.Fprintf(stdout, "%s forgot its pinned coldkey and hotkey. It trusts the next payout consent it sees.\n", slot)
	}
	return errors.Join(failures...)
}
