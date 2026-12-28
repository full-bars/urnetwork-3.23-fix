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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// Internal: set by provide --all-operators for its operator children so one
// host-wide payout wallet check covers every operator on the host. This holds
// a state directory path only and never holds a wallet address.
const fleetWalletCheckDirEnv = "URNETWORK_FLEET_WALLET_CHECK_DIR"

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

// Optional salted-hash payout wallet check file under fleet-binding/.
const providerFleetPayoutWalletFile = "payout-wallet.json"

// Held for one read, or one compare and rename. The lock file is this plus ".lock".
const providerFleetLockFileName = "store"

const providerFleetLockTimeout = 5 * time.Second

// providerClientKeyLockTimeout returns how long ensureProviderClientKeySeed
// waits for the .provider.key lock. It exceeds the full retry backoff total so
// a second starting process does not time out while the first holds the lock
// through transient disk read retries.
func providerClientKeyLockTimeout() time.Duration {
	var retryTotal time.Duration
	for _, d := range providerIdentityRetryBackoff {
		retryTotal += d
	}
	wait := 2*retryTotal + providerFleetLockTimeout
	if wait < providerFleetLockTimeout {
		return providerFleetLockTimeout
	}
	return wait
}

// loadProviderFleetExpectedColdkey loads the optional salted-hash payout wallet
// check from <stateDir>/fleet-binding/payout-wallet.json. Missing file returns
// (nil, nil). Any unreadable, invalid, or corrupt file returns an error so the
// signer fails closed.
func loadProviderFleetExpectedColdkey(stateDir string) (*fleetdevice.SaltedColdkeyHash, error) {
	file, err := openFleetPayoutWalletFile(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	h := &fleetdevice.SaltedColdkeyHash{}
	if err := json.Unmarshal(raw, h); err != nil {
		return nil, errors.New("payout wallet check file is unreadable")
	}
	if err := h.Validate(); err != nil {
		return nil, err
	}
	return h, nil
}

// providerOperatorParentStateDir extracts <base> from an operator child's
// <home>/.urnetwork/operators/<domain>/.urnetwork state directory path. The
// parent of operators/ must itself be a .urnetwork state folder, so a normal
// install whose home happens to sit under a folder named operators is not
// taken for an operator child.
func providerOperatorParentStateDir(stateDir string) (string, bool) {
	cleaned := filepath.Clean(stateDir)
	if filepath.Base(cleaned) != operatorStateSubdirectory {
		return "", false
	}
	operatorDir := filepath.Dir(cleaned)
	operatorsDir := filepath.Dir(operatorDir)
	if filepath.Base(operatorsDir) != "operators" {
		return "", false
	}
	baseDir := filepath.Dir(operatorsDir)
	if baseDir == "" || baseDir == "." || baseDir == operatorsDir || filepath.Base(baseDir) != operatorStateSubdirectory {
		return "", false
	}
	return baseDir, true
}

// providerFleetExpectedColdkeyDir returns the directory holding the host's
// single payout-wallet.json check. Under --all-operators, children read the
// supervisor's base state directory via fleetWalletCheckDirEnv (or by resolving
// their --operator-child path) so one check covers every operator on the host.
// Separate installs keep their own state directory.
func providerFleetExpectedColdkeyDir(stateDir string) string {
	if envDir := strings.TrimSpace(os.Getenv(fleetWalletCheckDirEnv)); envDir != "" {
		return envDir
	}
	if slices.Contains(os.Args[1:], "--operator-child") {
		if parent, ok := providerOperatorParentStateDir(stateDir); ok {
			return parent
		}
	}
	return stateDir
}

var (
	providerFleetSiblingLocksMu sync.Mutex
	providerFleetSiblingLocks   = map[string]*sync.Mutex{}
)

func providerFleetSiblingLock(stateDir string) *sync.Mutex {
	cleaned := filepath.Clean(stateDir)
	providerFleetSiblingLocksMu.Lock()
	defer providerFleetSiblingLocksMu.Unlock()
	mu := providerFleetSiblingLocks[cleaned]
	if mu == nil {
		mu = &sync.Mutex{}
		providerFleetSiblingLocks[cleaned] = mu
	}
	return mu
}

// loadProviderFleetSiblingColdkeyPins scans every saved sibling slot state in
// <stateDir>/fleet-binding/ and returns the salted coldkey hashes pinned for
// networkId. Every sibling state is inspected: an unreadable one fails closed
// even when a readable pin was seen first. States saved under a different
// network_id are ignored. Separate installs keep their own state directory.
func loadProviderFleetSiblingColdkeyPins(stateDir string, selfClientId connect.Id, networkId connect.Id) ([]*fleetdevice.SaltedColdkeyHash, error) {
	dir := filepath.Join(stateDir, providerFleetStateDirName)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var pins []*fleetdevice.SaltedColdkeyHash
	// Hold the same per-directory lock used by providerFleetStore so concurrent
	// writes and Windows renames do not race with sibling reads.
	lockStore := &providerFleetStore{path: filepath.Join(dir, selfClientId.String()+".json")}
	if unlock, err := lockStore.lock(); err == nil {
		defer unlock()
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || name == providerFleetPayoutWalletFile {
			continue
		}
		id, err := connect.ParseId(strings.TrimSuffix(name, ".json"))
		if err != nil || id == selfClientId {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil, infoErr
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("refusing sibling fleet state %s: not a regular file", name)
		}
		saved := readProviderFleetFile(filepath.Join(dir, name))
		pin, err := fleetdevice.DeviceStateColdkeyPin(saved, networkId)
		if err != nil {
			return nil, err
		}
		if pin != nil {
			pins = append(pins, pin)
		}
	}
	return pins, nil
}

// providerFleetWithPinLock runs fn while holding one lock shared by every
// process that commits a first pin or changes the payout wallet check. The
// lock lives in the shared wallet directory (providerFleetExpectedColdkeyDir)
// so an operator child serializes on the same file the wallet writer takes.
func providerFleetWithPinLock(stateDir string, fn func() error) error {
	dir := filepath.Join(providerFleetExpectedColdkeyDir(stateDir), providerFleetStateDirName)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "pin.lock")
	deadline := time.Now().Add(providerFleetLockTimeout)
	for {
		unlock, err := tryProviderFleetPinLock(path)
		if err != nil {
			return err
		}
		if unlock != nil {
			defer unlock()
			return fn()
		}
		if !time.Now().Before(deadline) {
			return errors.New("the fleet pin is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// providerFleetBindingStateDir returns the state directory that holds
// .provider.key, .client_jwts.json, and fleet-binding/. It always resolves
// beside .provider.key (~/.urnetwork) even when URNETWORK_STATE_DIR is set, so
// signing, payout wallet checks, pre-sign verification, and leave/reset agree
// on the same folder.
func providerFleetBindingStateDir() (string, error) {
	p, err := providerStatePath(".provider.key")
	if err != nil {
		return "", err
	}
	return filepath.Dir(p), nil
}

// ensureProviderClientKeySeed opens or creates the single durable Ed25519 client
// key seed in .provider.key before any provider slot starts. A cross-process lock
// prevents simultaneous first starts from generating conflicting seeds, and a
// newly written key is re-read from disk to confirm recoverability.
func ensureProviderClientKeySeed() ([]byte, error) {
	p, err := providerStatePath(".provider.key")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(filepath.Dir(p), ".provider.key")
	deadline := time.Now().Add(providerClientKeyLockTimeout())
	var unlock func()
	for {
		u, lockErr := tryClientIdentityCleanupLock(lockPath)
		if lockErr != nil {
			return nil, fmt.Errorf("lock provider client key: %w", lockErr)
		}
		if u != nil {
			unlock = u
			break
		}
		if !time.Now().Before(deadline) {
			return nil, errors.New("provider client key is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer unlock()

	seed, err := readProviderClientKeySeedWithRetry(context.Background())
	if err != nil {
		return nil, err
	}
	if len(seed) == ed25519.SeedSize {
		if info, statErr := os.Stat(p); statErr == nil && info.Mode().Perm()&0077 != 0 {
			_ = os.Chmod(p, 0600)
		}
		return seed, nil
	}

	fresh := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("generate provider client key: %w", err)
	}
	if err := atomicWriteFile(p, fresh, 0600); err != nil {
		return nil, fmt.Errorf("persist provider client key: %w", err)
	}
	verified, err := readProviderClientKeySeedWithRetry(context.Background())
	if err != nil || !bytes.Equal(verified, fresh) {
		return nil, errors.New("provider client key could not be verified on disk after save")
	}
	return verified, nil
}

// verifyProviderAutoSignCredentials checks that hot restart is enabled, that
// this slot's live client seed matches both the startup-owned seed and the
// retained .provider.key on disk, and that the slot's client JWT is durably
// present in .client_jwts.json so `provider fleet leave` can recover and revoke
// any binding this slot signs.
func verifyProviderAutoSignCredentials(identityKey string, clientId connect.Id, liveSeed []byte, ownedSeed []byte) error {
	if !hotRestartEnabled() {
		return errors.New("hot restart is off (URNETWORK_HOT_RESTART=0), so client credentials are not kept across restarts")
	}
	if len(ownedSeed) != ed25519.SeedSize || !bytes.Equal(liveSeed, ownedSeed) {
		return errors.New("slot client key does not match the startup-owned provider key")
	}
	stateDir, err := providerFleetBindingStateDir()
	if err != nil || stateDir == "" {
		return errors.New("cannot determine provider state directory for credential verification")
	}
	home := &providerFleetHome{dir: stateDir, keyDir: stateDir}
	diskSeed, err := home.clientKey()
	if err != nil || !bytes.Equal(diskSeed, liveSeed) {
		return errors.New("retained .provider.key on disk does not match the live client key")
	}
	storePath := filepath.Join(stateDir, providerClientHistoryFile)
	raw, err := os.ReadFile(storePath)
	if err != nil {
		return fmt.Errorf("client JWT store is not readable on disk (%v)", err)
	}
	entries := map[string]clientJWTEntry{}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return errors.New("client JWT store on disk is unreadable")
	}
	entry, ok := entries[identityKey]
	if !ok || entry.ByClientJWT == "" {
		return errors.New("slot client JWT is not persisted in .client_jwts.json")
	}
	storedClientId, err := providerFleetClientId(entry.ByClientJWT)
	if err != nil || storedClientId != clientId {
		return errors.New("persisted client JWT does not match this slot's client id")
	}
	return nil
}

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

// LoadSnFleetDeviceStateForReset reads the saved state as LoadSnFleetDeviceState
// does and reports a read that failed now, so reset leaves a file it cannot
// read in place instead of treating it as damaged.
func (self *providerFleetStore) LoadSnFleetDeviceStateForReset() (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.overtaken = false
	// a rename is whole without the lock, but Windows refuses one over a file that
	// is being read. A new device has no directory to lock, and nothing to read
	if unlock, err := self.lock(); err == nil {
		defer unlock()
	}
	saved, err := readProviderFleetFileChecked(self.path)
	if err != nil {
		self.seen = "unreadable"
		return "", err
	}
	self.seen = saved
	return saved, nil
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

// moveAsideDamaged renames an unreadable state file out of the way while
// holding the store lock so sibling lookups no longer fail on it.
func (self *providerFleetStore) moveAsideDamaged() (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	unlock, err := self.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if _, err := os.Stat(self.path); errors.Is(err, os.ErrNotExist) {
		self.seen = ""
		return "", nil
	} else if err != nil {
		return "", err
	}
	base := fmt.Sprintf("%s.damaged.%d", self.path, time.Now().UTC().UnixNano())
	backupPath := base
	for i := 1; ; i++ {
		if _, err := os.Stat(backupPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		backupPath = fmt.Sprintf("%s.%d", base, i)
	}
	if err := os.Rename(self.path, backupPath); err != nil {
		return "", err
	}
	self.seen = ""
	_ = durablesync.SyncParent(self.path)
	return backupPath, nil
}

// A read that fails answers text that isn't a state, which stops signing. Answering
// "" would pin the next coldkey as if this were a new device.
func readProviderFleetFile(path string) string {
	saved, err := readProviderFleetFileChecked(path)
	if err != nil {
		return "unreadable"
	}
	return saved
}

// readProviderFleetFileChecked answers the file text, "" when the file does
// not exist and "empty" when it has no bytes, and reports a read that failed.
func readProviderFleetFileChecked(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "empty", nil
	}
	return string(raw), nil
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
	keepPublicHex := false
	switch result.Action {
	case fleetdevice.SnFleetDeviceActionPinned:
		line = "saw this network's payout consent and pinned its payout wallet (verify with: urnet-tools fleet wallet check; set a check with: urnet-tools fleet wallet set)"
	case fleetdevice.SnFleetDeviceActionSigned:
		line = fmt.Sprintf("signed its Top 200 fleet binding, generation %d", result.Generation)
	case fleetdevice.SnFleetDeviceActionResent:
		line = fmt.Sprintf("sent its saved Top 200 fleet binding again, generation %d", result.Generation)
	case fleetdevice.SnFleetDeviceActionRefused:
		// also with no binding offered, when the network's keys aren't the pinned ones
		keepPublicHex = result.RefusalCode == fleetdevice.SnFleetRefusalHotkeyChanged
		line = fmt.Sprintf("signs no Top 200 fleet binding (%s): %s", result.RefusalCode, fleetdevice.RedactWalletLogText(result.RefusalMessage, keepPublicHex))
		switch result.RefusalCode {
		case fleetdevice.SnFleetRefusalColdkeyChanged:
			if !result.ExpectedColdkeyMismatch && !strings.Contains(result.RefusalMessage, "configured payout wallet check") {
				line += " The reset is: provider fleet reset"
			}
		case fleetdevice.SnFleetRefusalHotkeyChanged, fleetdevice.SnFleetRefusalLeft, fleetdevice.SnFleetRefusalStateUnreadable:
			line += " The reset is: provider fleet reset"
		}
	default:
		return
	}
	if result.SendFailed && result.Action != fleetdevice.SnFleetDeviceActionRefused {
		line += "; the server didn't take it, so it will try again"
	}
	line = providerFleetLogText(line, keepPublicHex)
	self.stateLock.Lock()
	repeated := line == self.last
	self.last = line
	self.stateLock.Unlock()
	if !repeated {
		fmt.Fprintf(self.out, "provider %d %s\n", self.provider, line)
	}
}

// One bounded line of plain text: a refusal quotes what the server sent.
func providerFleetLogText(text string, keepPublicHex bool) string {
	text = fleetdevice.RedactWalletLogText(text, keepPublicHex)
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

// providerFleetHotRestartCheck verifies at signing time that hot restart is
// still enabled so a runtime hot_restart=off change stops new bindings from
// being signed.
func providerFleetHotRestartCheck(provider int, out io.Writer) func() error {
	var mu sync.Mutex
	logged := false
	return func() error {
		if hotRestartEnabled() {
			mu.Lock()
			logged = false
			mu.Unlock()
			return nil
		}
		mu.Lock()
		shouldLog := !logged
		logged = true
		mu.Unlock()
		if shouldLog && out != nil {
			fmt.Fprintf(out, "provider %d Top 200 auto-signing skipped: hot restart is off, so client credentials are not kept across restarts\n", provider)
		}
		return errors.New("hot restart is off, so client credentials are not kept across restarts")
	}
}

// startProviderFleetAutoSign runs one slot's checks until the slot ends. Nothing
// here can stop providing: a store or server that fails only means no binding.
// byJwt is the slot's live client JWT, and clientStrategy dials as the slot does.
func startProviderFleetAutoSign(ctx context.Context, apiUrl string, clientStrategy *connect.ClientStrategy, byJwt func() string, clientId connect.Id, clientKeySeed []byte, provider int, out io.Writer) (stop func()) {
	stateDir, err := providerFleetBindingStateDir()
	if err != nil {
		fmt.Fprintf(out, "provider %d Top 200 auto-signing is off: %v\n", provider, err)
		return func() {}
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	expectedDir := providerFleetExpectedColdkeyDir(stateDir)
	device := fleetdevice.NewSnFleetDeviceWithClientKey(fleetdevice.NewApi(apiUrl, clientStrategy, byJwt), clientId, clientKeySeed, newProviderFleetStore(stateDir, clientId))
	device.SetExpectedColdkey(func() (*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(expectedDir)
	})
	device.SetSiblingColdkeyPin(providerFleetSiblingLock(stateDir), func(networkId connect.Id) ([]*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetSiblingColdkeyPins(stateDir, clientId, networkId)
	})
	device.SetSiblingPinCommitLock(func(fn func() error) error {
		return providerFleetWithPinLock(stateDir, fn)
	})
	device.SetCanSign(providerFleetHotRestartCheck(provider, out))
	go func() {
		defer close(done)
		defer func() {
			if cause := recover(); cause != nil {
				fmt.Fprintf(out, "provider %d Top 200 auto-signing stopped: %s\n", provider, fleetdevice.RedactColdkeyText(fmt.Sprint(cause)))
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
			// the operator's directory is its child's HOME, so its .provider.key
			// and fleet-binding/ live in its own .urnetwork directory even when
			// URNETWORK_STATE_DIR is set in the environment
			operatorDir := operatorlist.DomainStateDir(dir, entry.Name())
			state := filepath.Join(operatorDir, operatorStateSubdirectory)
			homes = append(homes, &providerFleetHome{dir: state, keyDir: state, operatorDir: operatorDir, operator: entry.Name()})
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

// reconcileSavedFleetStates checks every saved client state file in
// <keyDir>/fleet-binding/*.json against reachable slots. Any unreachable saved
// identity is marked Left locally so auto-signing stays disabled, and if it has
// signed binding history (or is unreadable) an incomplete-coverage error is
// returned so leave never silently skips it.
func (self *providerFleetHome) reconcileSavedFleetStates(reachable map[connect.Id]bool) []error {
	stateDir := filepath.Join(self.keyDir, providerFleetStateDirName)
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return []error{fmt.Errorf("%s: read saved fleet states: %w", stateDir, err)}
	}
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || name == providerFleetPayoutWalletFile {
			continue
		}
		clientIdStr := strings.TrimSuffix(name, ".json")
		clientId, err := connect.ParseId(clientIdStr)
		if err != nil {
			continue
		}
		if reachable[clientId] {
			continue
		}
		store := newProviderFleetStore(self.keyDir, clientId)
		saved := store.LoadSnFleetDeviceState()
		summary, inspectErr := fleetdevice.InspectDeviceState(saved)
		if inspectErr != nil {
			failures = append(failures, fmt.Errorf("client %s: saved fleet state is unreadable and its proxy or credential is not configured; remote revocation could not be verified", clientId))
			continue
		}
		if updated, markErr := fleetdevice.MarkStateLeft(saved); markErr == nil {
			_ = store.SaveSnFleetDeviceState(updated)
		}
		if summary.SignedCount > 0 {
			label := fmt.Sprintf("client %s", clientId)
			if self.operator != "" {
				label = fmt.Sprintf("client %s (%s)", clientId, self.operator)
			}
			failures = append(failures, fmt.Errorf("%s: saved fleet binding history exists on disk, but its proxy or client credential is no longer configured; local auto-signing is disabled, but remote revocation could not be sent", label))
		}
	}
	return failures
}

// Every slot of this host, and what of it can't be read: the rest still leaves.
// Only leave reconciles unreachable saved fleet states (marking them Left);
// reset must never mark an unreachable slot as left.
func readProviderFleetSlots(reconcileUnreachable bool) (slots []*providerFleetSlot, failures []error, err error) {
	dir, err := providerFleetBindingStateDir()
	if err != nil || dir == "" {
		return nil, nil, errors.New("cannot determine the provider state directory (~/.urnetwork)")
	}
	homes, err := readProviderFleetHomes(dir, dir)
	if err != nil {
		return nil, nil, err
	}
	for _, home := range homes {
		homeSlots, homeFailures := home.slots()
		slots = append(slots, homeSlots...)
		failures = append(failures, homeFailures...)
		if reconcileUnreachable {
			reachable := map[connect.Id]bool{}
			for _, slot := range homeSlots {
				reachable[slot.clientId] = true
			}
			failures = append(failures, home.reconcileSavedFleetStates(reachable)...)
		}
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
	slots, failures, err := readProviderFleetSlots(true)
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
	if err != nil {
		return "", errors.New(fleetdevice.RedactColdkeyText(err.Error()))
	}
	if outcome.RemoteUnknown {
		return "local auto-signing disabled; remote leave endpoint returned 404 (no local signed bindings found, remote state unconfirmed). Run provider fleet reset to re-enable.", nil
	}
	if outcome.EffectiveEpoch == 0 {
		return "local auto-signing disabled; server reported no active on-chain binding. Run provider fleet reset to re-enable.", nil
	}
	return fmt.Sprintf("local auto-signing disabled; remote leave request accepted for relay (effective epoch %d). Run provider fleet reset to re-enable.", outcome.EffectiveEpoch), nil
}

// resetUnreachableFleetStates clears payout wallet and hotkey pins in saved
// state files whose proxy or credential is no longer configured, while keeping
// their signed binding history and Left flag. Only files saved for a network
// the home's slots still name are cleared, so a host that moved to another
// account keeps the pins its old devices had. State text that was read and
// does not parse is moved aside with a message. A file that cannot be read
// now, or a state of an unknown schema, is reported and left in place.
func (self *providerFleetHome) resetUnreachableFleetStates(reachable map[connect.Id]bool, currentNetworks map[connect.Id]bool, stdout io.Writer) (handled int, failures []error) {
	stateDir := filepath.Join(self.keyDir, providerFleetStateDirName)
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, []error{fmt.Errorf("%s: read saved fleet states: %w", stateDir, err)}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || name == providerFleetPayoutWalletFile {
			continue
		}
		clientId, err := connect.ParseId(strings.TrimSuffix(name, ".json"))
		if err != nil || reachable[clientId] {
			continue
		}
		label := fmt.Sprintf("client %s", clientId)
		if self.operator != "" {
			label = fmt.Sprintf("client %s (%s)", clientId, self.operator)
		}
		store := newProviderFleetStore(self.keyDir, clientId)
		var clearedPin bool
		var movedPath string
		err = store.retryOvertaken(func() error {
			clearedPin = false
			movedPath = ""
			saved, readErr := store.LoadSnFleetDeviceStateForReset()
			if readErr != nil {
				return fmt.Errorf("saved fleet state cannot be read now and was left in place: %w", readErr)
			}
			if saved == "" {
				return nil
			}
			stateNetworkId, hasNetwork, stateErr := fleetdevice.SavedStateNetworkId(saved)
			switch {
			case errors.Is(stateErr, fleetdevice.ErrFleetStateUnreadable):
				backupPath, moveErr := store.moveAsideDamaged()
				if moveErr != nil {
					return fmt.Errorf("saved fleet state is damaged and could not be moved aside: %w", moveErr)
				}
				movedPath = backupPath
				return nil
			case stateErr != nil:
				return fmt.Errorf("%w and was left in place", stateErr)
			}
			if !hasNetwork || !currentNetworks[stateNetworkId] {
				return nil
			}
			updated, changed, clearErr := fleetdevice.ClearStatePins(saved)
			if clearErr != nil {
				return fmt.Errorf("%w and was left in place", clearErr)
			}
			if !changed {
				return nil
			}
			if !store.SaveSnFleetDeviceState(updated) {
				return errors.New("the fleet state could not be saved")
			}
			clearedPin = true
			return nil
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", label, err))
			continue
		}
		if movedPath != "" {
			handled++
			fmt.Fprintf(stdout, "%s saved fleet state was damaged and was moved aside to %s.\n", label, movedPath)
		} else if clearedPin {
			handled++
			fmt.Fprintf(stdout, "%s (unreachable) forgot its pinned coldkey and hotkey. Signed history and leave state were kept.\n", label)
		}
	}
	return handled, failures
}

// providerFleetTokenNetworkId returns the network a slot's client JWT names,
// read unverified: only the server verifies it.
func providerFleetTokenNetworkId(token string) (connect.Id, bool) {
	networkIdStr, ok := jwtNetworkId(token)
	if !ok || networkIdStr == "" {
		return connect.Id{}, false
	}
	networkId, err := connect.ParseId(networkIdStr)
	if err != nil || networkId == (connect.Id{}) {
		return connect.Id{}, false
	}
	return networkId, true
}

// providerFleetHomeNetworkId returns the network this state directory is signed
// in to, from its own jwt file. Slot tokens are only a fallback: a configured
// proxy that has not started since an account switch still holds a token for
// the old account.
func providerFleetHomeNetworkId(home *providerFleetHome) (connect.Id, bool) {
	token, err := readOperatorJwt(filepath.Join(home.keyDir, "jwt"))
	if err != nil {
		return connect.Id{}, false
	}
	return providerFleetTokenNetworkId(token)
}

// fleetReset implements `provider fleet reset`: after a person decided a changed
// coldkey or hotkey is real, or wants a device that left back in, each slot forgets
// what it pinned and pins again at the next consent it sees. Unreachable saved
// state files of the home's current network also have their pins cleared while
// keeping signed history and Left state. Damaged files are moved aside, while a
// file that cannot be read now or has an unknown schema is reported and left in
// place. It asks no server.
func fleetReset(stdout io.Writer) error {
	dir, err := providerFleetBindingStateDir()
	if err != nil || dir == "" {
		return errors.New("cannot determine the provider state directory (~/.urnetwork)")
	}
	homes, err := readProviderFleetHomes(dir, dir)
	if err != nil {
		return err
	}
	var slots []*providerFleetSlot
	var failures []error
	handledUnreachable := 0
	for _, home := range homes {
		homeSlots, homeFailures := home.slots()
		slots = append(slots, homeSlots...)
		failures = append(failures, homeFailures...)
		reachable := map[connect.Id]bool{}
		currentNetworks := map[connect.Id]bool{}
		homeNetworkId, homeHasNetwork := providerFleetHomeNetworkId(home)
		if homeHasNetwork {
			currentNetworks[homeNetworkId] = true
		}
		for _, slot := range homeSlots {
			reachable[slot.clientId] = true
			if !homeHasNetwork {
				if networkId, ok := providerFleetTokenNetworkId(slot.token); ok {
					currentNetworks[networkId] = true
				}
			}
			// the api is only who the slot is signed in as
			token := slot.token
			api := fleetdevice.NewApi(DefaultApiUrl, nil, func() string { return token })
			store := newProviderFleetStore(slot.home.keyDir, slot.clientId)
			resetErr := store.retryOvertaken(fleetdevice.NewSnFleetDeviceWithClientKey(api, slot.clientId, nil, store).Reset)
			if resetErr != nil {
				failures = append(failures, fmt.Errorf("%s: %w", slot, resetErr))
				continue
			}
			fmt.Fprintf(stdout, "%s forgot its pinned coldkey and hotkey. It trusts the next payout consent it sees.\n", slot)
		}
		homeHandled, homeResetFailures := home.resetUnreachableFleetStates(reachable, currentNetworks, stdout)
		handledUnreachable += homeHandled
		failures = append(failures, homeResetFailures...)
	}
	if len(slots) == 0 && handledUnreachable == 0 && len(failures) == 0 {
		return errors.New("this device has no client identity: it was never bound")
	}
	return errors.Join(failures...)
}
