package syncengine

import (
	"context"
	"errors"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Holds and settings: reads use the coordinator's published holdState and cost
// no message; every change is a message, answered once the new state is
// published, so a caller that changes a hold sees it at once.

// syncBlocked reports whether workers, the Drive poll, and Full Scan must hold
// off: paused, needing login, or a login whose Google account is being confirmed.
func (e *Engine) syncBlocked() bool {
	return e.holds().blocked()
}

// IsPaused reports whether conflict resolution is currently paused by the user.
func (e *Engine) IsPaused() bool {
	return e.holds().paused
}

// NeedsLogin reports whether OAuth authorization is missing or expired.
func (e *Engine) NeedsLogin() bool {
	return e.holds().needsLogin
}

func (e *Engine) isOffline() bool {
	return e.holds().offline
}

func (e *Engine) getSettings() settings.PluginSettings {
	return e.holds().cfg
}

func (e *Engine) loopsActive() bool {
	return e.holds().loopsActive
}

func (e *Engine) setPaused(v bool) {
	call(e, func(r chan ack) any { return msgSetPaused{v: v, reply: r} })
}

func (e *Engine) setNeedsLogin(v bool) {
	call(e, func(r chan ack) any { return msgSetNeedsLogin{v: v, reply: r} })
}

func (e *Engine) setOffline(v bool) {
	call(e, func(r chan ack) any { return msgSetOffline{v: v, reply: r} })
}

func (e *Engine) setLoginPending(v bool) {
	call(e, func(r chan ack) any { return msgSetLoginPending{v: v, reply: r} })
}

func (e *Engine) setSyncRootVerified(v bool) {
	call(e, func(r chan ack) any { return msgSetSyncRootVerified{v: v, reply: r} })
}

// setSyncRootTrashed records whether the Drive sync-root folder is in the Drive
// trash; the coordinator logs each transition and shows a persistent Notice when
// it becomes trashed.
func (e *Engine) setSyncRootTrashed(trashed bool) {
	call(e, func(r chan ack) any { return msgSetSyncRootTrashed{v: trashed, reply: r} })
}

// setSyncRootMissing sets the flag and returns its previous value. With notify,
// a newly missing root is logged and announced once.
func (e *Engine) setSyncRootMissing(v, notify bool) bool {
	return call(e, func(r chan bool) any { return msgSetSyncRootMissing{v: v, notify: notify, reply: r} })
}

func (e *Engine) emitGlobalStatusIfChanged() {
	call(e, func(r chan ack) any { return msgEmitStatus{reply: r} })
}

// notice shows a persistent Notice in Obsidian.
func (e *Engine) notice(text string) {
	call(e, func(r chan ack) any { return msgNotice{text: text, reply: r} })
}

func (e *Engine) wakePoller() {
	e.send(msgWakePoll{})
}

// SetVisible tells the engine whether the Obsidian window is visible. While
// hidden no timer polls or periodic scans run; becoming visible wakes idle-expired
// dirtyLocal edits and waiting retries and asks for a poll.
func (e *Engine) SetVisible(visible bool) {
	call(e, func(r chan ack) any { return msgSetVisible{visible: visible, reply: r} })
}

// SetUserActive reports whether the user is actively interacting with Obsidian.
// Going inactive flushes dirty edits, stops periodic polling, and clears this
// device's Drive presence lease; returning active writes presence and polls ASAP.
func (e *Engine) SetUserActive(active bool) {
	call(e, func(r chan ack) any { return msgSetUserActive{active: active, reply: r} })
}

// ReturnToForeground marks the window visible and, after a long absence when
// initial sync is complete, diffs local stats against the cache and closes the
// drain gate before polling.
func (e *Engine) ReturnToForeground(ctx context.Context, longAbsence bool) {
	if longAbsence && !e.syncBlocked() && e.cache.Session().State == syncstate.SessionStateDone {
		if err := e.StartupLocalDiff(ctx); err != nil {
			e.log(settings.LogWarning, "Local diff on foreground return failed", err.Error())
		}
		call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
	}
	e.SetVisible(true)
}

// RequestFullScan asks for a Full Scan on the system worker (never concurrently
// with a poll).
func (e *Engine) RequestFullScan() {
	e.send(msgRequestFullScan{})
}

func (e *Engine) log(sev, msg, detail string) {
	e.logs.Log(sev, msg, detail, e.now())
}

func (e *Engine) handleIOError(err error, op string) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errSyncRootMissing) {
		return
	}
	if gdrive.IsAuthError(err) {
		e.setNeedsLogin(true)
		e.log(settings.LogError, "Google Drive authorization error ("+op+")", err.Error())
		e.emitGlobalStatusIfChanged()
		return
	}
	if errors.Is(err, gdrive.ErrOffline) {
		e.setOffline(true)
		e.log(settings.LogWarning, "Network offline during "+op, err.Error())
		return
	}
	e.log(settings.LogWarning, "Drive I/O error during "+op, err.Error())
}
