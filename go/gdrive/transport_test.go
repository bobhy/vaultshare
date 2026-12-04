package gdrive

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

func TestTransportConcurrencyCap(t *testing.T) {
	var inFlight atomic.Int32
	var maxObserved atomic.Int32
	var reachedCapOnce sync.Once
	reachedCap := make(chan struct{})
	releaseCh := make(chan struct{})

	tr := NewTransport(func(ctx context.Context, _ *HTTPRequest) (*HTTPResponse, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur == 2 {
			reachedCapOnce.Do(func() { close(reachedCap) })
		}
		select {
		case <-releaseCh:
		case <-ctx.Done():
			inFlight.Add(-1)
			return nil, ctx.Err()
		}
		inFlight.Add(-1)
		return &HTTPResponse{StatusCode: http.StatusOK}, nil
	}, 2)

	client := &http.Client{Transport: tr}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, "https://example.test/files", nil)
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("Do failed: %v", err)
				return
			}
			_ = resp.Body.Close()
		}()
	}

	<-reachedCap
	if got := maxObserved.Load(); got > 2 {
		t.Fatalf("maxObserved = %d, want <= 2", got)
	}
	close(releaseCh)
	wg.Wait()
	if got := maxObserved.Load(); got != 2 {
		t.Fatalf("maxObserved = %d, want 2", got)
	}
}

func TestTransportWrapsNetworkErrorAsOffline(t *testing.T) {
	t.Run("wraps network error as ErrOffline", func(t *testing.T) {
		tr := NewTransport(func(_ context.Context, _ *HTTPRequest) (*HTTPResponse, error) {
			return nil, errors.New("dns failure")
		}, 1)
		client := &http.Client{Transport: tr}
		req, _ := http.NewRequest(http.MethodGet, "https://example.test/files", nil)
		_, err := client.Do(req)
		if !errors.Is(err, ErrOffline) {
			t.Fatalf("err = %v, want ErrOffline", err)
		}
	})

	t.Run("passes context.Canceled through without ErrOffline", func(t *testing.T) {
		tr := NewTransport(func(_ context.Context, _ *HTTPRequest) (*HTTPResponse, error) {
			return nil, context.Canceled
		}, 1)
		client := &http.Client{Transport: tr}
		req, _ := http.NewRequest(http.MethodGet, "https://example.test/files", nil)
		_, err := client.Do(req)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrOffline) {
			t.Fatalf("err = %v, want context.Canceled (not ErrOffline)", err)
		}
	})
}

func TestTransportSetMaxPendingWakesWaiter(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	tr := NewTransport(func(ctx context.Context, _ *HTTPRequest) (*HTTPResponse, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return &HTTPResponse{StatusCode: http.StatusOK}, nil
	}, 1)
	client := &http.Client{Transport: tr}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req, _ := http.NewRequest(http.MethodGet, "https://example.test/1", nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started

	secondDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "https://example.test/2", nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		secondDone <- err
	}()

	tr.SetMaxPending(2)
	if err := <-secondDone; err != nil {
		t.Fatalf("second request after SetMaxPending(2) failed: %v", err)
	}
	close(release)
	wg.Wait()
}
