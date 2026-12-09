// Periodic refresh of the published operator list. A refresher takes a
// fetched list only when it is signed by the pinned key and not older than the
// list it holds, publishes an immutable snapshot only when the list changes,
// keeps the last good list through fetch failures and refusals, and persists
// it so a restart without network access resumes from the same list. Methods
// are safe for concurrent use.
package operatorlist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/urnetwork/connect"

	"github.com/urnetwork/connect/internal/durablesync"
)

// One published list. Snapshots are never mutated after publication.
type Snapshot struct {
	List      List
	Sha256    string
	FetchedAt time.Time
	// Loaded from the local cache and not yet confirmed by a fetch this run.
	Cached bool
	// Signed by the pinned key at Serial. The only unsigned snapshot is a
	// cache written before lists were signed: it is kept until the first
	// signed list arrives, and no unsigned list is ever fetched or cached.
	Signed bool
	Serial uint64
}

// The same snapshot, confirmed by a fetch at now.
func (self *Snapshot) confirmed(now time.Time) *Snapshot {
	confirmed := *self
	confirmed.Cached = false
	confirmed.FetchedAt = now
	return &confirmed
}

type RefreshSettings struct {
	// DefaultUrl when empty. HTTPS, or plaintext HTTP for a loopback host.
	Url string
	// Between successful fetches, with up to 10% jitter. At least one minute.
	Interval time.Duration
	// Optional last good list, replaced atomically on every change.
	CachePath string
	// Bounds each fetch; 30 seconds when zero.
	FetchTimeout time.Duration
	// Optional transport for tests and proxies.
	Client *http.Client
	// The key every list must be signed by; MainnetSigner() when zero.
	Signer common.Address
	// Optional: told of a refused list (unsigned, signed by another key,
	// malformed, or older than the list held) and of a cached list that is not
	// used, once until the refusal changes.
	Log func(string)
}

const minimumInterval = time.Minute

// A list that was fetched or read and not taken.
type RefusedError struct {
	Reason error
}

func (self *RefusedError) Error() string {
	return "operator list refused: " + self.Reason.Error()
}

func (self *RefusedError) Unwrap() error {
	return self.Reason
}

func refused(reason error) error {
	return &RefusedError{Reason: reason}
}

// The same operators at the held serial, published again with other bytes.
var errSameList = errors.New("the operator list is the held list")

// Test observers see each completed refresh; they cannot replace a fetch.
type refresherHooks struct {
	afterRefresh func(error)
}

type Refresher struct {
	settings RefreshSettings
	snapshot *connect.MonitorValue[*Snapshot]
	hooks    refresherHooks
	// Test-only manual trigger; production waits only on its interval.
	trigger chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}

	stateLock sync.Mutex
	lastError error
	// the refusal last logged, so a repeated refusal logs once
	loggedRefusal string
}

// Loads the cache when present and starts fetching immediately. The returned
// refresher may have no snapshot until its first fetch or cache load succeeds.
func NewRefresher(ctx context.Context, settings RefreshSettings) (*Refresher, error) {
	return newRefresher(ctx, settings, refresherHooks{})
}

func newRefresher(ctx context.Context, settings RefreshSettings, hooks refresherHooks) (*Refresher, error) {
	settings, err := settings.normalized()
	if err != nil {
		return nil, err
	}
	if settings.Interval < minimumInterval {
		return nil, fmt.Errorf("operator list refresh interval must be at least %s", minimumInterval)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	self := &Refresher{
		settings: settings,
		snapshot: connect.NewMonitorValue[*Snapshot](nil),
		hooks:    hooks,
		trigger:  make(chan struct{}),
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	if cached, err := readCache(settings); err == nil && cached != nil {
		self.snapshot.Set(cached)
	}
	go self.run(cancelCtx)
	return self, nil
}

// The current snapshot (nil before any list is known) and a channel that
// closes at the next published change.
func (self *Refresher) Snapshot() (*Snapshot, chan struct{}) {
	return self.snapshot.Get()
}

// Blocks until a list is known or the context ends.
func (self *Refresher) Wait(ctx context.Context) (*Snapshot, error) {
	for {
		snapshot, update := self.snapshot.Get()
		if snapshot != nil {
			return snapshot, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), self.LastError())
		case <-self.done:
			return nil, errors.Join(errors.New("operator list refresher closed"), self.LastError())
		case <-update:
		}
	}
}

// The latest fetch failure or refusal, or nil after a successful fetch.
func (self *Refresher) LastError() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.lastError
}

// Stops fetching and joins the worker. The last snapshot stays readable.
func (self *Refresher) Close() {
	self.cancel()
	<-self.done
}

func (self *Refresher) run(ctx context.Context) {
	defer close(self.done)
	failures := 0
	for {
		delay := jitter(self.settings.Interval)
		err := self.refresh(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			failures++
			// 30s, 60s, ... capped at the interval; never a busy retry.
			delay = min(30*time.Second<<min(failures-1, 8), self.settings.Interval)
		} else {
			failures = 0
		}
		self.noteRefresh(err)
		if self.hooks.afterRefresh != nil {
			self.hooks.afterRefresh(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-self.trigger:
		case <-time.After(delay):
		}
	}
}

// Records the outcome and logs a refusal once until it changes or a list is
// taken. A failed fetch neither logs nor clears the refusal.
func (self *Refresher) noteRefresh(err error) {
	self.stateLock.Lock()
	self.lastError = err
	var refusal *RefusedError
	line := ""
	switch {
	case err == nil:
		self.loggedRefusal = ""
	case errors.As(err, &refusal) && err.Error() != self.loggedRefusal:
		self.loggedRefusal = err.Error()
		line = refusalLine(self.settings.Url, refusal, self.snapshot.Value())
	}
	self.stateLock.Unlock()
	if line != "" && self.settings.Log != nil {
		self.settings.Log(line)
	}
}

// One fetch. A changed list is cached before it is published so consumers
// never act on a list a restart would not see again.
func (self *Refresher) refresh(ctx context.Context) error {
	raw, list, signature, err := fetch(ctx, self.settings)
	if err != nil {
		return err
	}
	digest := sha256Digest(raw)
	held := self.snapshot.Value()
	if held != nil && held.Sha256 == digest {
		if held.Cached {
			self.snapshot.Set(held.confirmed(time.Now()))
		}
		return nil
	}
	switch err := admit(held, list, signature); {
	case errors.Is(err, errSameList):
		if held.Cached {
			self.snapshot.Set(held.confirmed(time.Now()))
		}
		return nil
	case err != nil:
		return err
	}
	if err := writeCache(self.settings.CachePath, raw); err != nil {
		return fmt.Errorf("operator list cache: %w", err)
	}
	self.snapshot.Set(&Snapshot{List: list, Sha256: digest, FetchedAt: time.Now(), Signed: true, Serial: signature.Serial})
	return nil
}

// Whether a verified list may replace the one held: any list replaces none
// or an unsigned cache, and a signed list only a lower serial. The same
// operators at the held serial are errSameList.
func admit(held *Snapshot, list List, signature *Signature) error {
	if held == nil || !held.Signed {
		return nil
	}
	switch {
	case held.Serial < signature.Serial:
		return nil
	case held.Serial == signature.Serial && held.List.Equal(list):
		return errSameList
	case held.Serial == signature.Serial:
		return refused(fmt.Errorf("its serial %d is the serial of the list held, which names other operators", signature.Serial))
	default:
		return refused(fmt.Errorf("its serial %d is older than the serial %d of the list held", signature.Serial, held.Serial))
	}
}

// One fetch with a fallback to the cache, for commands that need a list once.
// A refused list is logged, and the cache is used in its place.
func Load(ctx context.Context, settings RefreshSettings) (*Snapshot, error) {
	settings, err := settings.normalized()
	if err != nil {
		return nil, err
	}
	held, cacheErr := readCache(settings)
	raw, list, signature, fetchErr := fetch(ctx, settings)
	if fetchErr == nil {
		digest := sha256Digest(raw)
		switch err := admit(held, list, signature); {
		case held != nil && held.Sha256 == digest, errors.Is(err, errSameList):
			return held.confirmed(time.Now()), nil
		case err == nil:
			if err := writeCache(settings.CachePath, raw); err != nil {
				return nil, fmt.Errorf("operator list cache: %w", err)
			}
			return &Snapshot{List: list, Sha256: digest, FetchedAt: time.Now(), Signed: true, Serial: signature.Serial}, nil
		default:
			fetchErr = err
		}
	}
	var refusal *RefusedError
	if errors.As(fetchErr, &refusal) && settings.Log != nil {
		settings.Log(refusalLine(settings.Url, refusal, held))
	}
	if held != nil {
		return held, nil
	}
	return nil, errors.Join(fetchErr, cacheErr)
}

// What a refusal means for the list in use.
func refusalLine(source string, refusal *RefusedError, held *Snapshot) string {
	keeping := "No list is held yet, so no operator is served until a signed list arrives."
	switch {
	case held != nil && held.Signed:
		keeping = fmt.Sprintf("Keeping the list held: serial %d, %s.", held.Serial, held.Sha256)
	case held != nil:
		keeping = fmt.Sprintf("Keeping the list held: the unsigned list cached before lists were signed, %s.", held.Sha256)
	}
	return fmt.Sprintf("operator list from %s refused: %v. %s", source, refusal.Reason, keeping)
}

// Where one operator's credentials and keys live below a base state directory.
func DomainStateDir(base string, domain string) string {
	return filepath.Join(base, "operators", domain)
}

func (self RefreshSettings) normalized() (RefreshSettings, error) {
	if self.Url == "" {
		self.Url = DefaultUrl
	}
	u, err := url.Parse(self.Url)
	if err != nil {
		return self, fmt.Errorf("operator list url: %w", err)
	}
	if u.User != nil || u.Host == "" || u.Scheme != "https" && !(u.Scheme == "http" && LoopbackHost(u.Hostname())) {
		return self, fmt.Errorf("operator list url %q must use https (plaintext http only for loopback)", self.Url)
	}
	if self.FetchTimeout <= 0 {
		self.FetchTimeout = 30 * time.Second
	}
	if self.Client == nil {
		self.Client = &http.Client{Timeout: self.FetchTimeout}
	}
	if self.Signer == (common.Address{}) {
		self.Signer = MainnetSigner()
	}
	return self, nil
}

// The list in raw, if it is valid and signed by the pinned key.
func (self RefreshSettings) verify(raw []byte) (List, *Signature, error) {
	list, signature, err := ParseSigned(raw)
	if err != nil {
		return List{}, nil, refused(err)
	}
	if err := list.Verify(signature, MainnetChainID, MainnetNetuid, self.Signer); err != nil {
		return List{}, nil, refused(err)
	}
	return list, signature, nil
}

func fetch(ctx context.Context, settings RefreshSettings) ([]byte, List, *Signature, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, settings.FetchTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, settings.Url, nil)
	if err != nil {
		return nil, List{}, nil, err
	}
	request.Header.Set("Accept", "application/yaml, text/yaml;q=0.9, text/plain;q=0.5")
	response, err := settings.Client.Do(request)
	if err != nil {
		return nil, List{}, nil, fmt.Errorf("fetch operator list: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, List{}, nil, fmt.Errorf("fetch operator list: %s", response.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, MaximumBytes+1))
	if err != nil {
		return nil, List{}, nil, fmt.Errorf("read operator list: %w", err)
	}
	list, signature, err := settings.verify(raw)
	if err != nil {
		return nil, List{}, nil, err
	}
	return raw, list, signature, nil
}

// A missing cache is (nil, nil). A cache that does not parse, or is signed
// but does not verify, is an error, never published. An unsigned cache is one
// written before lists were signed: it is published, unsigned, so a client
// keeps serving its operators until the first signed list arrives.
func readCache(settings RefreshSettings) (*Snapshot, error) {
	if settings.CachePath == "" {
		return nil, nil
	}
	file, err := os.Open(settings.CachePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaximumBytes+1))
	if err != nil {
		return nil, err
	}
	snapshot := &Snapshot{Sha256: sha256Digest(raw), FetchedAt: info.ModTime(), Cached: true}
	list, signature, err := ParseSigned(raw)
	if err == nil && signature == nil {
		snapshot.List = list
		if settings.Log != nil {
			settings.Log(fmt.Sprintf("the cached operator list %s is unsigned: it was written before operator lists were signed. It stays in use until a signed list arrives, and it cannot move an operator's pinned endpoints.", settings.CachePath))
		}
		return snapshot, nil
	}
	if err == nil {
		err = list.Verify(signature, MainnetChainID, MainnetNetuid, settings.Signer)
	}
	if err != nil {
		if settings.Log != nil {
			settings.Log(fmt.Sprintf("the cached operator list %s is not used: %v", settings.CachePath, err))
		}
		return nil, refused(fmt.Errorf("cached operator list: %w", err))
	}
	snapshot.List, snapshot.Signed, snapshot.Serial = list, true, signature.Serial
	return snapshot, nil
}

// Write a private temporary beside the cache, sync it, then rename over the
// previous copy, so a crash leaves either the old or the new complete list.
func writeCache(path string, raw []byte) (returnErr error) {
	if path == "" {
		return nil
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() {
		if returnErr != nil {
			_ = temporary.Close()
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return err
	}
	if _, err := temporary.Write(raw); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	return durablesync.SyncDir(directory)
}

func sha256Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Spreads refreshes from many hosts by up to 10% of the interval.
func jitter(interval time.Duration) time.Duration {
	spread := int64(interval / 10)
	if spread <= 0 {
		return interval
	}
	return interval - time.Duration(spread) + time.Duration(rand.Int64N(2*spread+1))
}
