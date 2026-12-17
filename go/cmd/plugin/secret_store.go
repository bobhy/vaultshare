//go:build js && wasm

package main

import (
	"context"
	"errors"
	"syscall/js"
)

// jsSecretPort reads and writes the vault-scoped OAuth refresh token directly
// in Obsidian's app.secretStorage using the injected app handle.
type jsSecretPort struct {
	vaultID string
}

func newJSSecretPort(vaultID string) *jsSecretPort {
	return &jsSecretPort{vaultID: vaultID}
}

func (s *jsSecretPort) secretKey() string {
	return "vaultshare-" + s.vaultID + "-refresh-token"
}

func (s *jsSecretPort) LoadRefreshToken(_ context.Context) (string, error) {
	h, err := getHostHandles()
	if err != nil {
		return "", err
	}
	if h.secretStorage.IsUndefined() || h.secretStorage.IsNull() {
		return "", nil
	}
	val, err := callJSSafe(func() js.Value {
		return h.secretStorage.Call("getSecret", s.secretKey())
	})
	if err != nil {
		return "", err
	}
	if val.IsUndefined() || val.IsNull() {
		return "", nil
	}
	return val.String(), nil
}

func (s *jsSecretPort) SaveRefreshToken(_ context.Context, token string) error {
	h, err := getHostHandles()
	if err != nil {
		return err
	}
	if h.secretStorage.IsUndefined() || h.secretStorage.IsNull() {
		return errors.New("Obsidian SecretStorage is unavailable")
	}
	_, err = callJSSafe(func() js.Value {
		return h.secretStorage.Call("setSecret", s.secretKey(), token)
	})
	return err
}
