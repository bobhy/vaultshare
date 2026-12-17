//go:build js && wasm

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"syscall/js"
)

const (
	hostNamespace     = "__vaultshareHost"
	vaultIDStorageKey = "vaultshare:vaultId"
)

type hostHandles struct {
	host           js.Value
	app            js.Value
	obsidian       js.Value
	vault          js.Value
	fileManager    js.Value
	secretStorage  js.Value
	requestUrlFn   js.Value
	noticeCtor     js.Value
	uint8ArrayCtor js.Value
	objectCtor     js.Value
	jsonObj        js.Value
}

var (
	hostMu          sync.Mutex
	cachedHost      *hostHandles
	pendingPromises sync.WaitGroup
)

func resetHostCache() {
	hostMu.Lock()
	cachedHost = nil
	hostMu.Unlock()
}

func getHostHandles() (*hostHandles, error) {
	hostMu.Lock()
	defer hostMu.Unlock()

	host := js.Global().Get(hostNamespace)
	if host.IsUndefined() || host.IsNull() {
		cachedHost = nil
		return nil, errors.New("vaultshare host bridge is not initialized")
	}
	if cachedHost != nil && cachedHost.host.Equal(host) {
		return cachedHost, nil
	}

	app := host.Get("app")
	if app.IsUndefined() || app.IsNull() {
		return nil, errors.New("vaultshare host app is missing")
	}
	obs := host.Get("obsidian")
	if obs.IsUndefined() || obs.IsNull() {
		return nil, errors.New("vaultshare host obsidian module is missing")
	}
	reqFn := obs.Get("requestUrl")
	if reqFn.Type() != js.TypeFunction {
		return nil, errors.New("obsidian.requestUrl is missing on host bridge")
	}

	cachedHost = &hostHandles{
		host:           host,
		app:            app,
		obsidian:       obs,
		vault:          app.Get("vault"),
		fileManager:    app.Get("fileManager"),
		secretStorage:  app.Get("secretStorage"),
		requestUrlFn:   reqFn,
		noticeCtor:     obs.Get("Notice"),
		uint8ArrayCtor: js.Global().Get("Uint8Array"),
		objectCtor:     js.Global().Get("Object"),
		jsonObj:        js.Global().Get("JSON"),
	}
	return cachedHost, nil
}

func callJSSafe(fn func() js.Value) (val js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			if recErr, ok := r.(error); ok {
				err = recErr
			} else {
				err = fmt.Errorf("JavaScript panic: %v", r)
			}
			val = js.Undefined()
		}
	}()
	return fn(), nil
}

// awaitPromise parks the calling goroutine until the JS Promise settles or ctx is canceled.
// Releases both js.Func callbacks once via sync.Once to prevent _values table leaks.
func awaitPromise(ctx context.Context, promise js.Value) (js.Value, error) {
	if promise.Type() != js.TypeObject && promise.Type() != js.TypeFunction {
		return js.Undefined(), errors.New("awaitPromise: expected thenable object/function")
	}
	thenFn := promise.Get("then")
	if thenFn.Type() != js.TypeFunction {
		return js.Undefined(), errors.New("awaitPromise: value does not have a callable then method")
	}

	resCh := make(chan js.Value, 1)
	errCh := make(chan error, 1)

	var resolveFn, rejectFn js.Func
	var once sync.Once
	pendingPromises.Add(1)
	release := func() {
		once.Do(func() {
			resolveFn.Release()
			rejectFn.Release()
			pendingPromises.Done()
		})
	}

	resolveFn = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer release()
		if len(args) > 0 {
			resCh <- args[0]
		} else {
			resCh <- js.Undefined()
		}
		return nil
	})

	rejectFn = js.FuncOf(func(_ js.Value, args []js.Value) any {
		defer release()
		msg := "JavaScript promise rejected"
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			reason := args[0]
			if reason.Type() == js.TypeObject || reason.Type() == js.TypeFunction {
				if m := reason.Get("message"); m.Type() == js.TypeString && m.String() != "" {
					msg = m.String()
				} else {
					msg = js.Global().Get("String").Invoke(reason).String()
				}
			} else {
				msg = js.Global().Get("String").Invoke(reason).String()
			}
		}
		errCh <- errors.New(msg)
		return nil
	})

	if _, callErr := callJSSafe(func() js.Value {
		return promise.Call("then", resolveFn, rejectFn)
	}); callErr != nil {
		release()
		return js.Undefined(), callErr
	}

	select {
	case <-ctx.Done():
		return js.Undefined(), ctx.Err()
	case err := <-errCh:
		return js.Undefined(), err
	case val := <-resCh:
		return val, nil
	}
}

// getOrCreateVaultID returns the stable per-vault random identifier stored in
// Obsidian's vault-scoped localStorage, generating and saving one if absent.
func getOrCreateVaultID(h *hostHandles) (string, error) {
	if h == nil || h.app.IsUndefined() || h.app.IsNull() {
		return "", errors.New("vaultshare host app is unavailable")
	}
	if loaded, err := callJSSafe(func() js.Value {
		return h.app.Call("loadLocalStorage", vaultIDStorageKey)
	}); err == nil && loaded.Type() == js.TypeString {
		if existing := strings.TrimSpace(loaded.String()); existing != "" {
			return existing, nil
		}
	}

	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate vault id: %w", err)
	}
	id := hex.EncodeToString(buf[:])
	if _, err := callJSSafe(func() js.Value {
		return h.app.Call("saveLocalStorage", vaultIDStorageKey, id)
	}); err != nil {
		return "", fmt.Errorf("persist vault id: %w", err)
	}
	return id, nil
}
