package main

import (
	"context"
	mathrand "math/rand"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// An expired account token is a condition of the whole provider that one slot
// happens to see first. A slot never exits the process for it: the slot parks
// until a new token is on disk. Only the startup check below exits, and only
// when no slot could run at all.

const (
	accountTokenPollInterval  = 30 * time.Second
	accountTokenNoticeSeconds = 10 * 60
)

const accountTokenAction = "sign in again as the user that runs the provider " +
	"('urnetwork auth -f'; in a container set USER_AUTH and PASSWORD or a new auth code). " +
	"No restart is needed"

var accountTokenNoticeAt atomic.Int64

// claimAccountTokenNotice limits the operator message to one per interval for
// the whole process, however many slots see the expired token.
func claimAccountTokenNotice(last *atomic.Int64, now time.Time) bool {
	prev := last.Load()
	if prev != 0 && now.Unix()-prev < accountTokenNoticeSeconds {
		return false
	}
	return last.CompareAndSwap(prev, now.Unix())
}

func logAccountTokenExpired() {
	if claimAccountTokenNotice(&accountTokenNoticeAt, time.Now()) {
		const notice = "[auth] account token expired: new and renewing slots are parked, " +
			"slots with a valid client token keep running until it expires. ACTION: %s"
		tlog(notice+"\n", accountTokenAction)
		critLog(notice, accountTokenAction)
	}
}

// waitForAccountToken blocks until the account token on disk is no longer
// expired. A token that cannot be read also ends the wait, so the normal auth
// path reports that error. tick returns the channel for the next look.
func waitForAccountToken(ctx context.Context, tick func() <-chan time.Time) error {
	for {
		logAccountTokenExpired()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick():
		}
		byJwt, err := readAccountJWT()
		if err != nil || validateJWTExpiry(byJwt) == nil {
			return nil
		}
	}
}

// accountTokenPoll spreads parked slots so they do not all wake together.
func accountTokenPoll() <-chan time.Time {
	return time.After(accountTokenPollInterval + time.Duration(mathrand.Int63n(int64(accountTokenPollInterval/3))))
}

// usableClientEntry reports whether a stored client token can serve under this
// account token without any server call. The account token may be expired: only
// its network_id claim is read.
func usableClientEntry(entry clientJWTEntry, accountJwt string) (connect.Id, bool) {
	networkId, ok := jwtNetworkId(accountJwt)
	if !ok {
		networkId = entry.NetworkID
		if networkId == "" {
			networkId = currentProviderNetworkID()
		}
		if networkId == "" {
			return connect.Id{}, false
		}
	}
	if entry.NetworkID != "" && entry.NetworkID != networkId {
		return connect.Id{}, false
	}
	if network := accountNetworkId(entry.ByClientJWT); network != "" && network != networkId {
		return connect.Id{}, false
	}
	claim := jwtClientId(entry.ByClientJWT)
	if validateJWTExpiry(entry.ByClientJWT) != nil || !jwtContainsClientId(entry.ByClientJWT) || claim != entry.ClientID {
		return connect.Id{}, false
	}
	clientId, err := connect.ParseId(entry.ClientID)
	if err != nil || clientId == (connect.Id{}) {
		return connect.Id{}, false
	}
	return clientId, true
}

// launchClientJWTKeys lists the stored-token keys for the slots this start
// launches: the direct slot only when direct is enabled, plus every proxy that
// survived the startup cap. A saved token for a removed or held proxy is not a
// slot that can serve, so it must not hold the startup exit open.
func launchClientJWTKeys(launchSettings []*connect.ProxySettings, noDirect bool) []string {
	keys := make([]string, 0, len(launchSettings)+1)
	if !noDirect {
		keys = append(keys, directProxyKey)
	}
	for _, proxySettings := range launchSettings {
		keys = append(keys, jwtStoreKey(proxySettings))
	}
	return keys
}

// nothingCanRun reports the one case that still ends the process: the account
// token is expired and no stored client token can serve. A missing token is not
// this case, because the slots wait for the first sign-in.
func nothingCanRun(store *clientJWTStore, launchKeys []string) bool {
	byJwt, err := readAccountJWT()
	if err != nil || validateJWTExpiry(byJwt) == nil {
		return false
	}
	if !hotRestartEnabled() {
		return true
	}
	for _, key := range launchKeys {
		entry, ok := store.Get(key)
		if !ok {
			continue
		}
		if _, ok := usableClientEntry(entry, byJwt); ok {
			return false
		}
	}
	return true
}

// exitIfNothingCanRun keeps the startup exit that supervisors act on (the
// container scripts delete the token and sign in again on status 78).
func exitIfNothingCanRun(launchKeys []string) {
	if nothingCanRun(globalClientJWTStore, launchKeys) {
		shmLogFatal(78, "account token expired and no stored client token can be used, so nothing can run. ACTION: %s", accountTokenAction)
	}
}
