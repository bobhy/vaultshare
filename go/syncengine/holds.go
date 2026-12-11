package syncengine

import (
	"context"
	"errors"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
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

// RequestPoll asks for a changes.list poll soon. reason is "visible" (the window
// was shown: also restarts the poll timer), "online" or "focus"; bursts
// coalesce, and requests while paused or logged out are ignored.
func (e *Engine) RequestPoll(reason string) {
	if reason == "visible" {
		e.SetVisible(true)
		return
	}
	e.send(msgRequestPoll{})
}

// SetVisible tells the engine whether the Obsidian window is visible. While
// hidden no timer polls run; becoming visible asks for a poll.
func (e *Engine) SetVisible(visible bool) {
	call(e, func(r chan ack) any { return msgSetVisible{visible: visible, reply: r} })
}

// ReturnToForeground marks the window visible and, after a long absence, diffs
// local stats against the cache and closes the drain gate so the incoming
// changes.list drain runs before any queued local uploads.
func (e *Engine) ReturnToForeground(ctx context.Context, longAbsence bool) {
	if longAbsence && !e.syncBlocked() {
		if err := e.StartupLocalDiff(ctx); err != nil {
			e.log(settings.LogWarning, "Local diff on foreground return failed", err.Error())
		}
		call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
	}
	e.SetVisible(true)
}

// noteActivity feeds the poll cadence (one-way: nobody waits on it).
func (e *Engine) noteActivity(kind activityKind) {
	e.send(msgActivity{kind: kind})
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
