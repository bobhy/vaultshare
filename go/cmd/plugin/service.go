//go:build js && wasm

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncengine"
)

type jsEventSink struct{}

func (jsEventSink) EmitGlobalStatus(ev settings.GlobalStatusEvent) {
	emitHostJSON("globalStatus", ev)
}

func (jsEventSink) EmitLog(entry settings.LogEntry) {
	emitHostJSON("logEntry", entry)
}

func (jsEventSink) EmitNotice(message string) {
	emitHostJSON("notice", struct {
		Message string `json:"message"`
	}{Message: message})
}

func emitHostJSON(kind string, payload any) {
	h, err := getHostHandles()
	if err != nil {
		return
	}
	fn := h.host.Get("emitEvent")
	if fn.IsNull() || fn.IsUndefined() {
		return
	}
	b, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return
	}
	fn.Invoke(kind, string(b))
}

// syncService owns the initialized Store, SecretPort, Google Drive client, and
// syncengine.Engine exposed across the window.__vaultshare RPC boundary.
type syncService struct {
	mu       sync.Mutex
	store    *idbStore
	secret   *jsSecretPort
	engine   *syncengine.Engine
	starting chan struct{}
	closed   bool
	ctx      context.Context
	cancel   context.CancelFunc
}

func newSyncService() *syncService {
	ctx, cancel := context.WithCancel(context.Background())
	return &syncService{
		ctx:    ctx,
		cancel: cancel,
	}
}

func (s *syncService) shutdown() {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	eng := s.engine
	st := s.store
	startCh := s.starting
	s.engine = nil
	s.store = nil
	s.mu.Unlock()

	if startCh != nil {
		<-startCh
	}
	if eng != nil {
		eng.Close()
	}
	if st != nil {
		_ = st.Close()
	}
}

func (s *syncService) getEngine() (*syncengine.Engine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.engine == nil {
		return nil, errors.New("sync engine has not started")
	}
	return s.engine, nil
}

func (s *syncService) handleStart(payload string) (settings.GlobalStatusEvent, error) {
	var cfg settings.PluginSettings
	if err := json.Unmarshal([]byte(payload), &cfg); err != nil {
		return settings.GlobalStatusEvent{}, err
	}
	var startMeta struct {
		PrevQuitLogs  []settings.LogEntry `json:"prevQuitLogs"`
		PluginVersion string              `json:"pluginVersion"`
	}
	_ = json.Unmarshal([]byte(payload), &startMeta)
	cfg = settings.NormalizeSettings(cfg)

	h, err := getHostHandles()
	if err != nil {
		return settings.GlobalStatusEvent{}, err
	}
	vaultName := h.vault.Call("getName").String()

	for {
		s.mu.Lock()
		if s.closed || s.ctx.Err() != nil {
			s.mu.Unlock()
			return settings.GlobalStatusEvent{}, errors.New("sync service is shut down")
		}
		if s.engine != nil {
			eng := s.engine
			s.mu.Unlock()
			if err := eng.UpdateSettings(s.ctx, cfg); err != nil {
				return settings.GlobalStatusEvent{}, err
			}
			return globalStatusFromEngine(eng), nil
		}
		if s.starting != nil {
			ch := s.starting
			s.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-s.ctx.Done():
				return settings.GlobalStatusEvent{}, s.ctx.Err()
			}
		}
		startCh := make(chan struct{})
		s.starting = startCh
		s.mu.Unlock()

		finishFailedStart := func(err error) (settings.GlobalStatusEvent, error) {
			s.mu.Lock()
			s.starting = nil
			close(startCh)
			s.mu.Unlock()
			return settings.GlobalStatusEvent{}, err
		}

		vaultID, idErr := getOrCreateVaultID(h)
		if idErr != nil {
			return finishFailedStart(idErr)
		}

		store := newIDBStore(vaultID)
		secret := newJSSecretPort(vaultID)
		authTransport := gdrive.NewTransport(jsRequestUrlDo, 0)
		driveTransport := gdrive.NewTransport(jsRequestUrlDo, settings.MaxHTTPRequests(cfg))
		noRedirects := func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		authClient := &http.Client{
			Transport:     authTransport,
			Timeout:       30 * time.Second,
			CheckRedirect: noRedirects,
		}
		driveClient := &http.Client{
			Transport:     driveTransport,
			Timeout:       60 * time.Second,
			CheckRedirect: noRedirects,
		}
		tokenMgr := gdrive.NewTokenManager(authClient, secret, gdrive.DefaultRelayBaseURL)
		driveClientSvc := gdrive.NewClient(driveClient, tokenMgr, gdrive.DefaultRetryOptions())

		eng := syncengine.NewEngine(syncengine.EngineDeps{
			Vault:     jsVaultPort{},
			Drive:     driveClientSvc,
			Auth:      tokenMgr,
			Store:     store,
			Transport: driveTransport,
			Sink:      jsEventSink{},
		})

		eng.ReplayLogs(startMeta.PrevQuitLogs)
		eng.LogWelcome(startMeta.PluginVersion)

		startErr := eng.Start(s.ctx, cfg, vaultName, true)

		s.mu.Lock()
		shuttingDown := s.closed || s.ctx.Err() != nil
		if startErr != nil || shuttingDown {
			s.starting = nil
			close(startCh)
			s.mu.Unlock()
			eng.Close()
			_ = store.Close()
			if startErr != nil {
				return settings.GlobalStatusEvent{}, startErr
			}
			return settings.GlobalStatusEvent{}, errors.New("sync service stopped during startup")
		}
		s.store = store
		s.secret = secret
		s.engine = eng
		s.starting = nil
		close(startCh)
		s.mu.Unlock()
		return globalStatusFromEngine(eng), nil
	}
}

func (s *syncService) invoke(method, payload string) (any, error) {
	if method == "start" {
		return s.handleStart(payload)
	}

	eng, err := s.getEngine()
	if err != nil {
		return nil, err
	}

	switch method {
	case "updateSettings":
		var cfg settings.PluginSettings
		if err := json.Unmarshal([]byte(payload), &cfg); err != nil {
			return nil, err
		}
		if err := eng.UpdateSettings(s.ctx, cfg); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "setRefreshToken":
		var req settings.SetRefreshTokenRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if err := eng.SetRefreshToken(s.ctx, req.Token); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "logout":
		if err := eng.Logout(s.ctx); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "onVaultEvent":
		var req settings.VaultEventPayload
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if err := eng.OnVaultEvent(s.ctx, req); err != nil {
			return nil, err
		}
		return struct{}{}, nil

	case "setOpenPaths":
		var req settings.SetOpenPathsRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		eng.SetOpenPaths(req.Paths, req.Active)
		return struct{}{}, nil

	case "triggerEventSync":
		var req settings.TriggerEventSyncRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		eng.TriggerEventSync(s.ctx, req.Reason, req.Path)
		return struct{}{}, nil

	case "setVisible":
		var req settings.SetVisibleRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if req.Visible {
			eng.ReturnToForeground(s.ctx, req.LongAbsence)
		} else {
			eng.SetVisible(false)
		}
		return struct{}{}, nil

	case "setUserActive":
		var req settings.SetUserActiveRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		eng.SetUserActive(req.Active)
		return struct{}{}, nil

	case "flushPending":
		var req settings.FlushPendingRequest
		if payload != "" && payload != "{}" {
			if err := json.Unmarshal([]byte(payload), &req); err != nil {
				return nil, err
			}
		}
		timeout := 15 * time.Second
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}
		flushCtx, cancel := context.WithTimeout(s.ctx, timeout)
		defer cancel()
		return eng.FlushPending(flushCtx, req.Poll), nil

	case "getInitialSyncSummary":
		return eng.GetInitialSyncSummary(s.ctx)

	case "confirmInitialSync":
		var req settings.ConfirmInitialSyncRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if err := eng.ConfirmInitialSync(s.ctx, req); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "resolveInitialDeleteGuard":
		var req settings.ResolveInitialDeleteGuardRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if err := eng.ResolveInitialDeleteGuard(s.ctx, req.ConfirmDelete); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "pause":
		if err := eng.Pause(s.ctx); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "resume":
		if err := eng.Resume(s.ctx); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	case "startFullScan":
		eng.RequestFullScan()
		return struct{}{}, nil

	case "getStatusSnapshot":
		return eng.GetStatusSnapshot(), nil

	case "getLogs":
		var req settings.GetLogsRequest
		if payload != "" && payload != "{}" {
			if err := json.Unmarshal([]byte(payload), &req); err != nil {
				return nil, err
			}
		}
		return eng.GetLogs(req.MinSeverity), nil

	case "setLogStream":
		var req settings.SetLogStreamRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		eng.SetLogStream(req.Enabled)
		return struct{}{}, nil

	case "listConflicts":
		return eng.ListConflicts(), nil

	case "getConflictContent":
		var req settings.GetConflictContentRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		return eng.GetConflictContent(s.ctx, req)

	case "resolveVersionConflict":
		var req settings.ResolveVersionConflictRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if err := eng.ResolveVersionConflict(s.ctx, req); err != nil {
			return nil, err
		}
		return struct{}{}, nil

	case "clearMarkerConflict":
		var req settings.PathRequest
		if err := json.Unmarshal([]byte(payload), &req); err != nil {
			return nil, err
		}
		if err := eng.ClearMarkerConflict(s.ctx, req.Path); err != nil {
			return nil, err
		}
		return struct{}{}, nil

	case "clearAllState":
		if err := eng.ClearAllState(s.ctx); err != nil {
			return nil, err
		}
		return globalStatusFromEngine(eng), nil

	default:
		return nil, errors.New("unknown bridge method: " + method)
	}
}

func globalStatusFromEngine(eng *syncengine.Engine) settings.GlobalStatusEvent {
	return eng.GlobalStatus()
}
