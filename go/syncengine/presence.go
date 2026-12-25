package syncengine

import (
	"context"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Mechanism A presence protocol constants (dev-docs/sync-engine-design.md §2).
const (
	presenceKeyPrefix   = "vsp_"
	presenceClientIDLen = 8
	presenceMaxViews    = 16
	presencePruneKeyCap = 25
	presenceMaxClobbers = 5
	clobberWindow       = time.Minute

	tMin          = 10 * time.Second
	tOneAndDone   = 2 * time.Second
	tViewDebounce = 10 * time.Second
	tRenew        = 2 * time.Minute
	tLease        = 5 * time.Minute
	tPrune        = 10 * time.Minute

	clobberJitterLo = 1 * time.Second
	clobberJitterHi = 2 * time.Second

	pollAloneClean = 60 * time.Second
	pollAloneDirty = 30 * time.Second
	pollPeer       = 30 * time.Second
	pollOverlap    = 10 * time.Second

	quietAlone   = 60 * time.Second
	quietPeer    = 15 * time.Second
	quietOverlap = 10 * time.Second

	streamAlone   = 300 * time.Second
	streamPeer    = 30 * time.Second
	streamOverlap = 15 * time.Second
)

// presenceKey returns the 12-byte Drive appProperties key ("vsp_<8-char-client>")
// for clientID, or "" when clientID has no usable characters.
func presenceKey(clientID string) string {
	stripped := strings.ReplaceAll(clientID, "-", "")
	if stripped == "" {
		return ""
	}
	if len(stripped) > presenceClientIDLen {
		stripped = stripped[:presenceClientIDLen]
	}
	return presenceKeyPrefix + stripped
}

// encodePresenceValue formats "<unix-sec>:<h1><h2>..." with active-first,
// deduplicated 6-char ViewHash entries capped at presenceMaxViews (16).
//
// Future direction: add explicit overflow handling (e.g., a trailing "+" marker
// or falling back to a Mechanism C sentinel folder) if >16 simultaneous visible
// views per client ever matter in practice.
func encodePresenceValue(unixSec int64, hashes []string) string {
	seen := make(map[string]bool, min(len(hashes), presenceMaxViews))
	var b strings.Builder
	b.WriteString(strconv.FormatInt(unixSec, 10))
	b.WriteByte(':')
	count := 0
	for _, h := range hashes {
		if count >= presenceMaxViews {
			break
		}
		if len(h) != syncstate.ViewHashLen || seen[h] {
			continue
		}
		seen[h] = true
		b.WriteString(h)
		count++
	}
	return b.String()
}

// parsePresenceValue decodes "<unix-sec>:<h1><h2>..." into its timestamp and
// 6-char view hashes.
func parsePresenceValue(raw string) (updatedAtSec int64, hashes []string, ok bool) {
	tsStr, hashPart, found := strings.Cut(raw, ":")
	if !found || tsStr == "" {
		return 0, nil, false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || ts <= 0 {
		return 0, nil, false
	}
	if len(hashPart)%syncstate.ViewHashLen != 0 {
		return 0, nil, false
	}
	if len(hashPart) > 0 {
		hashes = make([]string, 0, len(hashPart)/syncstate.ViewHashLen)
		for i := 0; i < len(hashPart); i += syncstate.ViewHashLen {
			hashes = append(hashes, hashPart[i:i+syncstate.ViewHashLen])
		}
	}
	return ts, hashes, true
}

// presenceJob is one asynchronous PatchAppProperties call executed by presenceWorker.
type presenceJob struct {
	rootID string
	props  map[string]*string
	active bool
	hashes string
	sentAt time.Time
}

// presenceState holds all coordinator-owned presence tracking and timers.
type presenceState struct {
	userActive        bool
	visiblePaths      []string
	rootVersion       int64
	rootAppProperties map[string]string
	myLastPatchVer    int64
	lastWrittenActive bool
	lastWrittenHashes string
	lastWriteAt       time.Time

	taker        chan *presenceJob
	inFlight     bool
	pendingWrite bool
	pendingClear bool
	forceWrite   bool
	idleWaiters  []chan struct{}

	viewDebounceTimer *time.Timer
	viewDebounceGen   uint64
	renewTimer        *time.Timer
	renewGen          uint64
	leaseExpiryTimer  *time.Timer
	leaseExpiryGen    uint64
	clobberTimer      *time.Timer
	clobberGen        uint64
	clobberCount      int
	clobberWindowAt   time.Time
}

func newPresenceState() presenceState {
	return presenceState{
		userActive: true,
	}
}

func (p *presenceState) stopViewDebounce() {
	if p.viewDebounceTimer != nil {
		p.viewDebounceTimer.Stop()
		p.viewDebounceTimer = nil
	}
	p.viewDebounceGen++
}

func (p *presenceState) stopRenew() {
	if p.renewTimer != nil {
		p.renewTimer.Stop()
		p.renewTimer = nil
	}
	p.renewGen++
}

func (p *presenceState) stopLeaseExpiry() {
	if p.leaseExpiryTimer != nil {
		p.leaseExpiryTimer.Stop()
		p.leaseExpiryTimer = nil
	}
	p.leaseExpiryGen++
}

func (p *presenceState) stopClobber() {
	if p.clobberTimer != nil {
		p.clobberTimer.Stop()
		p.clobberTimer = nil
	}
	p.clobberGen++
}

func (p *presenceState) stopAllTimers() {
	p.stopViewDebounce()
	p.stopRenew()
	p.stopLeaseExpiry()
	p.stopClobber()
}

func (p *presenceState) releaseIdleWaiters() {
	for _, w := range p.idleWaiters {
		close(w)
	}
	p.idleWaiters = nil
}

// resetDriveState clears Drive-scoped presence state on epoch/scope reset while
// preserving local UI state (userActive and visiblePaths).
func (p *presenceState) resetDriveState() {
	p.stopAllTimers()
	p.rootVersion = 0
	p.rootAppProperties = nil
	p.myLastPatchVer = 0
	p.lastWrittenActive = false
	p.lastWrittenHashes = ""
	p.lastWriteAt = time.Time{}
	p.pendingWrite = false
	p.pendingClear = false
	p.forceWrite = false
	p.clobberCount = 0
	p.clobberWindowAt = time.Time{}
	p.releaseIdleWaiters()
}

// Messages handled by handlePresence.
type (
	msgSetUserActive struct {
		active bool
		reply  chan ack
	}
	msgObserveRootPresence struct {
		version  int64
		appProps map[string]string
		reply    chan ack
	}
	msgTakePresenceJob struct {
		block bool
		reply chan *presenceJob
	}
	msgPresenceJobDone struct {
		job      *presenceJob
		version  int64
		appProps map[string]string
		err      error
		reply    chan ack
	}
	msgPresenceSnapshot struct {
		reply chan settings.PresenceStatus
	}
	msgWaitPresenceClear struct {
		reply chan struct{}
	}
	msgPresenceViewDebounceFired struct{ gen uint64 }
	msgPresenceRenewFired        struct{ gen uint64 }
	msgPresenceLeaseExpired      struct{ gen uint64 }
	msgPresenceClobberFired      struct{ gen uint64 }
)

func (c *coState) handlePresence(m any) bool {
	p := &c.presence
	switch m := m.(type) {
	case msgSetUserActive:
		wasActive := c.localActive()
		p.userActive = m.active
		nowActive := c.localActive()
		if !wasActive && nowActive {
			c.rearmDirtyLocalTimer()
			c.onBecameLocalActive()
			c.requestPoll()
			c.adjustPollTimer()
			c.dispatchSystem()
		} else if wasActive && !nowActive {
			c.onBecameLocalInactive()
		}
		m.reply <- ack{}

	case msgObserveRootPresence:
		c.observeRootPresence(m.version, m.appProps)
		m.reply <- ack{}

	case msgTakePresenceJob:
		if !m.block {
			m.reply <- c.popPresenceJob()
			break
		}
		if !c.h.loopsActive {
			m.reply <- nil
			break
		}
		p.taker = m.reply
		c.dispatchPresence()

	case msgPresenceJobDone:
		c.presenceJobDone(m.job, m.version, m.appProps, m.err)
		m.reply <- ack{}

	case msgPresenceSnapshot:
		m.reply <- c.buildPresenceSnapshot()

	case msgWaitPresenceClear:
		if c.localActive() || (!p.pendingClear && !p.inFlight) {
			close(m.reply)
		} else {
			p.idleWaiters = append(p.idleWaiters, m.reply)
		}

	case msgPresenceViewDebounceFired:
		if m.gen == p.viewDebounceGen {
			p.viewDebounceTimer = nil
			if c.localActive() && c.presenceCanWrite() {
				hashesStr := strings.Join(c.localVisibleHashes(), "")
				if hashesStr != p.lastWrittenHashes || !p.lastWrittenActive {
					p.pendingWrite = true
					c.dispatchPresence()
				}
			}
		}

	case msgPresenceRenewFired:
		if m.gen == p.renewGen {
			p.renewTimer = nil
			if c.localActive() && c.presenceCanWrite() {
				p.pendingWrite = true
				p.forceWrite = true
				c.dispatchPresence()
			}
		}

	case msgPresenceLeaseExpired:
		if m.gen == p.leaseExpiryGen {
			p.leaseExpiryTimer = nil
			c.onPeerStateChanged()
		}

	case msgPresenceClobberFired:
		if m.gen == p.clobberGen {
			p.clobberTimer = nil
			if c.localActive() && c.presenceCanWrite() {
				p.pendingWrite = true
				p.forceWrite = true
				c.dispatchPresence()
			}
		}

	default:
		return false
	}
	return true
}

func (c *coState) serverNow() time.Time {
	now := c.now()
	if c.serverClockOffset != nil {
		return now.Add(c.serverClockOffset())
	}
	return now
}

func (c *coState) localActive() bool {
	return !c.hidden && c.presence.userActive
}

func (c *coState) presenceCanWrite() bool {
	return !c.h.blocked() && !c.h.offline && !c.h.syncRootTrashed && !c.h.syncRootMissing &&
		c.cache.SyncRoot().RootFolderID != "" && c.cache.ClientID().ID != ""
}

// localVisibleHashes returns active-first, deduplicated 6-char ViewHashes for
// locally visible paths that have a known Drive file ID.
func (c *coState) localVisibleHashes() []string {
	if len(c.presence.visiblePaths) == 0 {
		return nil
	}
	seen := make(map[string]bool, min(len(c.presence.visiblePaths), presenceMaxViews))
	out := make([]string, 0, min(len(c.presence.visiblePaths), presenceMaxViews))
	for _, path := range c.presence.visiblePaths {
		if len(out) >= presenceMaxViews {
			break
		}
		rec, ok := c.cache.GetFile(path)
		if !ok {
			continue
		}
		driveID := ""
		if rec.LastSynced != nil && rec.LastSynced.DriveFileID != "" {
			driveID = rec.LastSynced.DriveFileID
		} else {
			for _, v := range rec.DriveVersions {
				if v.FileID != "" && !v.Trashed {
					driveID = v.FileID
					break
				}
			}
		}
		if driveID == "" {
			continue
		}
		h := syncstate.ViewHash(driveID)
		if len(h) != syncstate.ViewHashLen || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// computePeerTier evaluates the current peer tier from rootAppProperties using
// the server-adjusted clock.
func (c *coState) computePeerTier() (mode string, livePeers int, earliestExpiry time.Time) {
	if len(c.presence.rootAppProperties) == 0 {
		return settings.PeerModeAlone, 0, time.Time{}
	}
	myKey := presenceKey(c.cache.ClientID().ID)
	serverNowSec := c.serverNow().Unix()
	leaseSec := int64(tLease / time.Second)

	localHashes := c.localVisibleHashes()
	localSet := make(map[string]bool, len(localHashes))
	for _, h := range localHashes {
		localSet[h] = true
	}

	overlap := false
	for k, v := range c.presence.rootAppProperties {
		if !strings.HasPrefix(k, presenceKeyPrefix) || k == myKey {
			continue
		}
		ts, hashes, ok := parsePresenceValue(v)
		if !ok {
			continue
		}
		if serverNowSec-ts > leaseSec {
			continue
		}
		livePeers++
		exp := time.Unix(ts, 0).Add(tLease + time.Second)
		if earliestExpiry.IsZero() || exp.Before(earliestExpiry) {
			earliestExpiry = exp
		}
		if !overlap && len(localSet) > 0 {
			for _, h := range hashes {
				if localSet[h] {
					overlap = true
					break
				}
			}
		}
	}

	switch {
	case overlap:
		return settings.PeerModeOverlap, livePeers, earliestExpiry
	case livePeers > 0:
		return settings.PeerModePeer, livePeers, earliestExpiry
	default:
		return settings.PeerModeAlone, 0, earliestExpiry
	}
}

func tierTimings(mode string, dirty bool) (poll, quiet, stream time.Duration) {
	switch mode {
	case settings.PeerModeOverlap:
		return pollOverlap, quietOverlap, streamOverlap
	case settings.PeerModePeer:
		return pollPeer, quietPeer, streamPeer
	default:
		p := pollAloneClean
		if dirty {
			p = pollAloneDirty
		}
		return p, quietAlone, streamAlone
	}
}

func (c *coState) clampPoll(p time.Duration) time.Duration {
	if p <= 0 {
		return p
	}
	if minSec := c.h.cfg.MinPollIntervalSec; minSec > 0 {
		if minD := time.Duration(minSec) * time.Second; p < minD {
			p = minD
		}
	}
	if maxSec := c.h.cfg.MaxPollIntervalSec; maxSec > 0 {
		if maxD := time.Duration(maxSec) * time.Second; p > maxD {
			p = maxD
		}
	}
	return p
}

func (c *coState) cadenceForState() (poll, quiet, stream time.Duration) {
	if !c.localActive() || c.h.blocked() {
		return 0, 0, 0
	}
	mode, _, _ := c.computePeerTier()
	poll, quiet, stream = tierTimings(mode, len(c.local.dirtyLocal) > 0)
	return c.clampPoll(poll), quiet, stream
}

func (c *coState) pollInterval() time.Duration {
	if !c.localActive() || !c.h.loopsActive || c.h.blocked() {
		return 0
	}
	mode, _, _ := c.computePeerTier()
	p, _, _ := tierTimings(mode, len(c.local.dirtyLocal) > 0)
	return c.clampPoll(p)
}

func (c *coState) armRenewTimer() {
	p := &c.presence
	p.stopRenew()
	if !c.localActive() || !c.presenceCanWrite() {
		return
	}
	gen := p.renewGen
	co := c.co
	p.renewTimer = time.AfterFunc(tRenew, func() {
		sendTo(co, msgPresenceRenewFired{gen: gen})
	})
}

func (c *coState) armViewDebounceTimer() {
	p := &c.presence
	p.stopViewDebounce()
	gen := p.viewDebounceGen
	co := c.co
	p.viewDebounceTimer = time.AfterFunc(tViewDebounce, func() {
		sendTo(co, msgPresenceViewDebounceFired{gen: gen})
	})
}

func (c *coState) armLeaseExpiryTimer(earliestExpiry time.Time) {
	p := &c.presence
	p.stopLeaseExpiry()
	if earliestExpiry.IsZero() {
		return
	}
	wait := earliestExpiry.Sub(c.serverNow())
	if wait <= 0 {
		wait = time.Second
	}
	gen := p.leaseExpiryGen
	co := c.co
	p.leaseExpiryTimer = time.AfterFunc(wait, func() {
		sendTo(co, msgPresenceLeaseExpired{gen: gen})
	})
}

func (c *coState) armClobberTimer() {
	p := &c.presence
	now := c.now()
	if p.clobberWindowAt.IsZero() || now.Sub(p.clobberWindowAt) >= clobberWindow {
		p.clobberWindowAt = now
		p.clobberCount = 0
	}
	if p.clobberCount >= presenceMaxClobbers {
		return
	}
	p.clobberCount++
	p.stopClobber()
	jitter := clobberJitterLo + time.Duration(rand.Int64N(int64(clobberJitterHi-clobberJitterLo+1)))
	gen := p.clobberGen
	co := c.co
	p.clobberTimer = time.AfterFunc(jitter, func() {
		sendTo(co, msgPresenceClobberFired{gen: gen})
	})
}

func (c *coState) onBecameLocalActive() {
	p := &c.presence
	p.stopClobber()
	p.stopViewDebounce()
	p.pendingClear = false
	if c.presenceCanWrite() {
		p.pendingWrite = true
		c.dispatchPresence()
	}
}

func (c *coState) onBecameLocalInactive() {
	p := &c.presence
	p.stopViewDebounce()
	p.stopRenew()
	p.stopClobber()
	c.flushLocalChanges()
	c.stopPeriodicPollTimer()
	p.pendingWrite = false
	p.forceWrite = false
	myKey := presenceKey(c.cache.ClientID().ID)
	_, selfInRoot := p.rootAppProperties[myKey]
	if c.presenceCanWrite() && (p.lastWrittenActive || selfInRoot || p.inFlight) {
		p.pendingClear = true
		c.dispatchPresence()
	} else if !p.inFlight {
		p.releaseIdleWaiters()
	}
}

func (c *coState) onPresenceHoldEntered() {
	p := &c.presence
	p.stopViewDebounce()
	p.stopRenew()
	p.stopClobber()
	p.lastWrittenActive = false
	p.pendingWrite = false
	p.pendingClear = false
	p.forceWrite = false
	p.releaseIdleWaiters()
}

func (c *coState) onPresenceBecameEligible() {
	if c.localActive() && c.presenceCanWrite() && !c.presence.lastWrittenActive {
		c.presence.stopClobber()
		c.presence.pendingWrite = true
		c.dispatchPresence()
	}
	c.adjustPollTimer()
}

func (c *coState) onVisiblePathsChanged() {
	c.onPeerStateChanged()
	p := &c.presence
	if !c.localActive() || !c.presenceCanWrite() {
		return
	}
	hashesStr := strings.Join(c.localVisibleHashes(), "")
	if hashesStr != p.lastWrittenHashes {
		c.armViewDebounceTimer()
	} else {
		p.stopViewDebounce()
	}
}

// onVisibleFileSynced re-evaluates peer overlap and schedules a debounced
// presence publish if a newly synced/replaced/removed visible file changed
// the local view-hash list (without pushing back an already-armed debounce
// or emitting any write when hashes are unchanged).
func (c *coState) onVisibleFileSynced() {
	p := &c.presence
	hashesStr := strings.Join(c.localVisibleHashes(), "")
	if hashesStr == p.lastWrittenHashes {
		return
	}
	c.onPeerStateChanged()
	if c.localActive() && c.presenceCanWrite() && p.viewDebounceTimer == nil {
		c.armViewDebounceTimer()
	}
}

func (c *coState) onPeerStateChanged() {
	_, _, earliestExpiry := c.computePeerTier()
	c.armLeaseExpiryTimer(earliestExpiry)
	c.adjustPollTimer()
	c.rearmDirtyLocalTimer()
}

func (c *coState) observeRootPresence(version int64, appProps map[string]string) {
	p := &c.presence
	if version > 0 && (version <= p.myLastPatchVer || version < p.rootVersion) {
		return
	}
	if version > 0 {
		p.rootVersion = version
	}
	p.rootAppProperties = maps.Clone(appProps)
	c.onPeerStateChanged()

	if c.localActive() && c.presenceCanWrite() && p.lastWrittenActive && version > 0 && version > p.myLastPatchVer {
		myKey := presenceKey(c.cache.ClientID().ID)
		if myKey != "" {
			if _, ok := p.rootAppProperties[myKey]; !ok {
				p.lastWrittenActive = false
				c.armClobberTimer()
			}
		}
	}
}

type pruneCandidate struct {
	key string
	age int64
}

func (c *coState) buildActivePresencePatch(myKey, val string) map[string]*string {
	v := val
	props := map[string]*string{myKey: &v}
	if len(c.presence.rootAppProperties) == 0 {
		return props
	}
	serverNowSec := c.serverNow().Unix()
	pruneSec := int64(tPrune / time.Second)
	leaseSec := int64(tLease / time.Second)

	pruned := 0
	survivors := make([]pruneCandidate, 0, len(c.presence.rootAppProperties))
	for k, raw := range c.presence.rootAppProperties {
		if k == myKey || !strings.HasPrefix(k, presenceKeyPrefix) {
			continue
		}
		ts, _, ok := parsePresenceValue(raw)
		if !ok {
			continue
		}
		age := serverNowSec - ts
		if age > pruneSec {
			props[k] = nil
			pruned++
			continue
		}
		survivors = append(survivors, pruneCandidate{key: k, age: age})
	}

	remaining := len(c.presence.rootAppProperties) - pruned
	if _, exists := c.presence.rootAppProperties[myKey]; !exists {
		remaining++
	}
	if remaining >= presencePruneKeyCap {
		slices.SortFunc(survivors, func(a, b pruneCandidate) int {
			if a.age > b.age {
				return -1
			}
			if a.age < b.age {
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		for _, s := range survivors {
			if remaining < presencePruneKeyCap || s.age <= leaseSec {
				break
			}
			props[s.key] = nil
			remaining--
		}
	}
	return props
}

func (c *coState) popPresenceJob() *presenceJob {
	p := &c.presence
	if p.inFlight {
		return nil
	}
	myKey := presenceKey(c.cache.ClientID().ID)
	rootID := c.cache.SyncRoot().RootFolderID

	if p.pendingClear {
		p.pendingClear = false
		if !c.presenceCanWrite() || myKey == "" || rootID == "" {
			p.releaseIdleWaiters()
			return nil
		}
		_, selfInRoot := p.rootAppProperties[myKey]
		if !p.lastWrittenActive && !selfInRoot {
			p.releaseIdleWaiters()
			return nil
		}
		p.inFlight = true
		return &presenceJob{
			rootID: rootID,
			props:  map[string]*string{myKey: nil},
			active: false,
			sentAt: c.now(),
		}
	}

	if p.pendingWrite {
		force := p.forceWrite
		p.pendingWrite = false
		p.forceWrite = false
		if !c.localActive() || !c.presenceCanWrite() || myKey == "" || rootID == "" {
			return nil
		}
		hashes := c.localVisibleHashes()
		hashesStr := strings.Join(hashes, "")
		if !force && p.lastWrittenActive && hashesStr == p.lastWrittenHashes && c.now().Sub(p.lastWriteAt) < tRenew {
			return nil
		}
		val := encodePresenceValue(c.serverNow().Unix(), hashes)
		p.inFlight = true
		return &presenceJob{
			rootID: rootID,
			props:  c.buildActivePresencePatch(myKey, val),
			active: true,
			hashes: hashesStr,
			sentAt: c.now(),
		}
	}

	return nil
}

func (c *coState) dispatchPresence() {
	p := &c.presence
	if p.taker == nil || p.inFlight {
		return
	}
	job := c.popPresenceJob()
	if job == nil {
		return
	}
	p.taker <- job
	p.taker = nil
}

func (c *coState) presenceJobDone(job *presenceJob, version int64, appProps map[string]string, err error) {
	p := &c.presence
	p.inFlight = false
	if err == nil {
		if version > p.myLastPatchVer {
			p.myLastPatchVer = version
		}
		if version >= p.rootVersion && version > 0 {
			p.rootVersion = version
			p.rootAppProperties = maps.Clone(appProps)
		}
		if job.active {
			p.stopClobber()
			p.lastWrittenActive = true
			p.lastWrittenHashes = job.hashes
			p.lastWriteAt = c.now()
			c.armRenewTimer()
		} else {
			p.lastWrittenActive = false
			p.lastWrittenHashes = ""
			p.stopRenew()
		}
		c.onPeerStateChanged()
	} else if job.active && c.localActive() && c.presenceCanWrite() {
		// Re-arm renewal on transient non-offline failures (e.g. 5xx/429/403
		// key-cap) so the client does not stay silently absent from Drive.
		c.armRenewTimer()
	}
	if !p.pendingClear {
		p.releaseIdleWaiters()
	}
	if c.h.loopsActive && p.taker != nil {
		c.dispatchPresence()
	}
}

func (c *coState) buildPresenceSnapshot() settings.PresenceStatus {
	p := &c.presence
	poll, quiet, stream := c.cadenceForState()
	mode, _, _ := c.computePeerTier()
	visible := make([]string, len(p.visiblePaths))
	copy(visible, p.visiblePaths)

	myKey := presenceKey(c.cache.ClientID().ID)
	serverNowSec := c.serverNow().Unix()
	leaseSec := int64(tLease / time.Second)

	entries := make([]settings.PresencePeerEntry, 0, len(p.rootAppProperties))
	selfPresent := false
	for k, raw := range p.rootAppProperties {
		if !strings.HasPrefix(k, presenceKeyPrefix) {
			continue
		}
		ts, hashes, ok := parsePresenceValue(raw)
		if !ok {
			continue
		}
		age := serverNowSec - ts
		if age < 0 {
			age = 0
		}
		fresh := age <= leaseSec
		isSelf := myKey != "" && k == myKey
		if isSelf && fresh {
			selfPresent = true
		}
		views := make([]string, 0, len(hashes))
		for _, h := range hashes {
			if path, found := c.cache.PathByViewHash(h); found {
				views = append(views, path)
			} else {
				views = append(views, h)
			}
		}
		entries = append(entries, settings.PresencePeerEntry{
			ClientKey:    k,
			IsSelf:       isSelf,
			UpdatedAtSec: ts,
			AgeSec:       age,
			Fresh:        fresh,
			Views:        views,
		})
	}
	slices.SortFunc(entries, func(a, b settings.PresencePeerEntry) int {
		return strings.Compare(a.ClientKey, b.ClientKey)
	})

	return settings.PresenceStatus{
		LocalActive:        c.localActive(),
		PeerMode:           mode,
		PollIntervalSec:    int(poll / time.Second),
		QuietDelaySec:      int(quiet / time.Second),
		StreamCapSec:       int(stream / time.Second),
		VisiblePaths:       visible,
		RootVersion:        p.rootVersion,
		SelfPresentOnDrive: selfPresent,
		Entries:            entries,
	}
}

// Engine-side presence helpers.

// presenceWorker runs asynchronous PatchAppProperties calls on its own goroutine
// so presence writes never block the coordinator or wait behind a Full Scan.
func (e *Engine) presenceWorker(ctx context.Context) {
	for {
		reply := make(chan *presenceJob, 1)
		if !e.send(msgTakePresenceJob{block: true, reply: reply}) {
			return
		}
		var job *presenceJob
		select {
		case job = <-reply:
		case <-ctx.Done():
			select {
			case job = <-reply:
				if job != nil {
					call(e, func(r chan ack) any {
						return msgPresenceJobDone{job: job, err: ctx.Err(), reply: r}
					})
				}
			default:
			}
			return
		case <-e.co.done:
			return
		}
		if job == nil {
			return
		}
		e.executePresenceJob(ctx, job)
	}
}

func (e *Engine) executePresenceJob(ctx context.Context, job *presenceJob) {
	updated, err := e.drive.PatchAppProperties(ctx, job.rootID, job.props)
	if err != nil {
		e.handleIOError(err, "PatchAppProperties")
	} else {
		e.setOffline(false)
	}
	call(e, func(r chan ack) any {
		return msgPresenceJobDone{
			job:      job,
			version:  updated.Version,
			appProps: updated.AppProperties,
			err:      err,
			reply:    r,
		}
	})
}

func (e *Engine) observeSyncRootPresence(version int64, appProps map[string]string) {
	call(e, func(r chan ack) any {
		return msgObserveRootPresence{version: version, appProps: appProps, reply: r}
	})
}

// FlushPresenceOnce pops and executes at most one pending presence PATCH
// synchronously (for step-driven multi-device harness tests with runLoops=false).
func (e *Engine) FlushPresenceOnce(ctx context.Context) bool {
	job := call(e, func(r chan *presenceJob) any {
		return msgTakePresenceJob{block: false, reply: r}
	})
	if job == nil {
		return false
	}
	e.executePresenceJob(ctx, job)
	return true
}

func (e *Engine) waitPresenceClear(ctx context.Context) {
	if !e.loopsActive() {
		return
	}
	reply := make(chan struct{})
	if !e.send(msgWaitPresenceClear{reply: reply}) {
		return
	}
	select {
	case <-reply:
	case <-ctx.Done():
	case <-e.co.done:
	}
}
