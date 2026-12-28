package syncengine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/settings"
)

func TestWaitForStableBinaryCreate(t *testing.T) {
	t.Run("old non-text file skips probe immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			eng, _, vault, _ := virtualEngine(t, cfg, nil)
			oldMtime := eng.now().Add(-binaryCreateStabilityWindow).UnixMilli()
			vault.SetFile("old.png", "pngbytes", oldMtime)
			st, ok, err := vault.Stat(context.Background(), "old.png")
			if err != nil || !ok {
				t.Fatalf("Stat old.png: ok=%v err=%v", ok, err)
			}

			start := time.Now()
			stable, err := eng.waitForStableBinaryCreate(context.Background(), "old.png", st)
			if err != nil {
				t.Fatalf("waitForStableBinaryCreate: %v", err)
			}
			if !stable {
				t.Fatal("expected old non-text file to be immediately stable")
			}
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("expected 0 delay for old file, got %v", elapsed)
			}
		})
	})

	t.Run("fresh non-text file waits and proceeds when unchanged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			eng, _, vault, _ := virtualEngine(t, cfg, nil)
			nowMs := eng.now().UnixMilli()
			vault.SetFile("stable.png", "pngbytes", nowMs)
			st, ok, err := vault.Stat(context.Background(), "stable.png")
			if err != nil || !ok {
				t.Fatalf("Stat stable.png: ok=%v err=%v", ok, err)
			}

			start := time.Now()
			stable, err := eng.waitForStableBinaryCreate(context.Background(), "stable.png", st)
			if err != nil {
				t.Fatalf("waitForStableBinaryCreate: %v", err)
			}
			if !stable {
				t.Fatal("expected unchanged fresh non-text file to be stable")
			}
			if elapsed := time.Since(start); elapsed != binaryCreateStabilityDelay {
				t.Fatalf("expected delay %v, got %v", binaryCreateStabilityDelay, elapsed)
			}
		})
	})

	t.Run("fresh non-text file changing mid-probe defers upload and re-enqueues", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			eng, _, vault, _ := virtualEngine(t, cfg, nil)
			nowMs := eng.now().UnixMilli()
			vault.SetFile("growing.bin", "part1", nowMs)
			st, ok, err := vault.Stat(context.Background(), "growing.bin")
			if err != nil || !ok {
				t.Fatalf("Stat growing.bin: ok=%v err=%v", ok, err)
			}

			done := make(chan struct{})
			var (
				stable bool
				wErr   error
			)
			go func() {
				defer close(done)
				stable, wErr = eng.waitForStableBinaryCreate(context.Background(), "growing.bin", st)
			}()

			synctest.Wait()
			// Simulate the file still being written 100 ms into the stability window.
			time.Sleep(100 * time.Millisecond)
			vault.SetFile("growing.bin", "part1-and-part2", eng.now().UnixMilli())
			synctest.Wait()

			<-done
			if wErr != nil {
				t.Fatalf("waitForStableBinaryCreate: %v", wErr)
			}
			if stable {
				t.Fatal("expected changing non-text file to be deferred (stable=false)")
			}
		})
	})

	t.Run("fresh non-text file deleted mid-probe returns false without error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			eng, _, vault, _ := virtualEngine(t, cfg, nil)
			nowMs := eng.now().UnixMilli()
			vault.SetFile("temp.bin", "partial", nowMs)
			st, ok, err := vault.Stat(context.Background(), "temp.bin")
			if err != nil || !ok {
				t.Fatalf("Stat temp.bin: ok=%v err=%v", ok, err)
			}

			done := make(chan struct{})
			var (
				stable bool
				wErr   error
			)
			go func() {
				defer close(done)
				stable, wErr = eng.waitForStableBinaryCreate(context.Background(), "temp.bin", st)
			}()

			synctest.Wait()
			_ = vault.Trash(context.Background(), "temp.bin")
			synctest.Wait()

			<-done
			if wErr != nil {
				t.Fatalf("waitForStableBinaryCreate: %v", wErr)
			}
			if stable {
				t.Fatal("expected deleted non-text file to return stable=false")
			}
		})
	})
}
