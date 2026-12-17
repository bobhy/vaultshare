package settings

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestDefaultSettingsJSONRoundTrip(t *testing.T) {
	want := DefaultSettings()
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var got PluginSettings
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got, want)
	}
}

func TestNormalizeSettings(t *testing.T) {
	tests := []struct {
		name  string
		in    PluginSettings
		check func(t *testing.T, got PluginSettings)
	}{
		{
			name: "zero values receive defaults, except open lock and quit flush timeouts where 0 means off",
			in:   PluginSettings{},
			check: func(t *testing.T, got PluginSettings) {
				def := DefaultSettings()
				def.OpenLockTimeoutMs = 0
				def.QuitFlushTimeoutMs = 0
				if !reflect.DeepEqual(got, def) {
					t.Fatalf("got %+v, want %+v", got, def)
				}
			},
		},
		{
			name: "clamps concurrency, log horizon, continuous mode, poll interval, and maxWait >= debounce",
			in: PluginSettings{
				ContinuousSyncMode:  "bogus",
				LocalDebounceMs:     5000,
				LocalMaxWaitMs:      1000,
				DrivePollIntervalMs: 0,
				MaxPendingRequests:  99,
				LogMinSeverity:      "BOGUS",
				LogHorizon:          5,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.ContinuousSyncMode != ContinuousSyncSingle {
					t.Errorf("ContinuousSyncMode = %q, want %q", got.ContinuousSyncMode, ContinuousSyncSingle)
				}
				if got.LocalMaxWaitMs != 5000 {
					t.Errorf("LocalMaxWaitMs = %d, want 5000", got.LocalMaxWaitMs)
				}
				if got.DrivePollIntervalMs != DefaultSettings().DrivePollIntervalMs {
					t.Errorf("DrivePollIntervalMs = %d, want %d", got.DrivePollIntervalMs, DefaultSettings().DrivePollIntervalMs)
				}
				if got.MaxPendingRequests != MaxPendingRequestsLimit {
					t.Errorf("MaxPendingRequests = %d, want %d", got.MaxPendingRequests, MaxPendingRequestsLimit)
				}
				if got.LogMinSeverity != LogInfo {
					t.Errorf("LogMinSeverity = %q, want %q", got.LogMinSeverity, LogInfo)
				}
				if got.LogHorizon != MinLogHorizon {
					t.Errorf("LogHorizon = %d, want %d", got.LogHorizon, MinLogHorizon)
				}
			},
		},
		{
			name: "preserves multi continuous mode and positive poll interval",
			in: PluginSettings{
				ContinuousSyncMode:  ContinuousSyncMulti,
				DrivePollIntervalMs: 15000,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.ContinuousSyncMode != ContinuousSyncMulti {
					t.Errorf("ContinuousSyncMode = %q, want %q", got.ContinuousSyncMode, ContinuousSyncMulti)
				}
				if got.DrivePollIntervalMs != 15000 {
					t.Errorf("DrivePollIntervalMs = %d, want 15000", got.DrivePollIntervalMs)
				}
			},
		},
		{
			name: "clamps upper LogHorizon and lower MaxPendingRequests",
			in: PluginSettings{
				MaxPendingRequests: -3,
				LogHorizon:         MaxLogHorizon + 500,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.MaxPendingRequests != DefaultSettings().MaxPendingRequests {
					t.Errorf("MaxPendingRequests = %d, want default %d", got.MaxPendingRequests, DefaultSettings().MaxPendingRequests)
				}
				if got.LogHorizon != MaxLogHorizon {
					t.Errorf("LogHorizon = %d, want %d", got.LogHorizon, MaxLogHorizon)
				}
			},
		},
		{
			name: "sync resolution enforces Merge first, dedup, max middle, Manual last",
			in: PluginSettings{
				SyncResolution: []string{
					ResolutionManual,
					ResolutionKeepDrive,
					ResolutionMerge,
					ResolutionKeepDrive,
					ResolutionKeepNewest,
					ResolutionKeepOldest,
					"invalid",
				},
			},
			check: func(t *testing.T, got PluginSettings) {
				want := []string{ResolutionMerge, ResolutionKeepDrive, ResolutionKeepNewest, ResolutionManual}
				if !reflect.DeepEqual(got.SyncResolution, want) {
					t.Errorf("SyncResolution = %v, want %v", got.SyncResolution, want)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, NormalizeSettings(tc.in))
		})
	}
}

func TestNormalizeOpenLockTimeout(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{"default kept", 5000, 5000},
		{"zero means off and stays zero", 0, 0},
		{"negative gets the default", -1, DefaultSettings().OpenLockTimeoutMs},
		{"maximum kept", MaxOpenLockTimeoutMs, MaxOpenLockTimeoutMs},
		{"above the maximum is clamped", MaxOpenLockTimeoutMs + 1, MaxOpenLockTimeoutMs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultSettings()
			cfg.OpenLockTimeoutMs = tc.in
			if got := NormalizeSettings(cfg).OpenLockTimeoutMs; got != tc.want {
				t.Fatalf("OpenLockTimeoutMs %d normalizes to %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestNormalizeQuitFlushTimeout(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{"default kept", 5000, 5000},
		{"zero means off and stays zero", 0, 0},
		{"negative gets the default", -1, DefaultSettings().QuitFlushTimeoutMs},
		{"maximum kept", MaxQuitFlushTimeoutMs, MaxQuitFlushTimeoutMs},
		{"above the maximum is clamped", MaxQuitFlushTimeoutMs + 1, MaxQuitFlushTimeoutMs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultSettings()
			cfg.QuitFlushTimeoutMs = tc.in
			if got := NormalizeSettings(cfg).QuitFlushTimeoutMs; got != tc.want {
				t.Fatalf("QuitFlushTimeoutMs %d normalizes to %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestResolveSyncRootFolder(t *testing.T) {
	cases := []struct {
		name      string
		vaultName string
		custom    string
		want      string
	}{
		{name: "sanitizes vault name", vaultName: "My: Vault/1?", custom: "", want: "My- Vault-1-"},
		{name: "uses custom root", vaultName: "Ignored", custom: "CustomRoot", want: "CustomRoot"},
		{name: "falls back to Vault", vaultName: "...", custom: "", want: "Vault"},
		{name: "sanitizes custom root too", vaultName: "Ignored", custom: "A\\B|C<D>", want: "A-B-C-D-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveSyncRootFolder(tc.vaultName, tc.custom); got != tc.want {
				t.Errorf("ResolveSyncRootFolder(%q, %q) = %q, want %q", tc.vaultName, tc.custom, got, tc.want)
			}
		})
	}
}

func TestSanitizeDriveFolderName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty falls back to Vault", "", "Vault"},
		{"whitespace only falls back to Vault", "   \t\n ", "Vault"},
		{"dots and spaces only fall back to Vault", " . . . ", "Vault"},
		{"replaces forbidden Drive/FS punctuation", `a/b\c:d*e?f"g<h>i|j`, "a-b-c-d-e-f-g-h-i-j"},
		{"strips ASCII control characters", "My\x00\x07\x1fVault", "MyVault"},
		{"trims leading and trailing dots and spaces", " ..Notes.. ", "Notes"},
		{"preserves unicode names", "研究ノート 2026", "研究ノート 2026"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeDriveFolderName(tc.in); got != tc.want {
				t.Fatalf("SanitizeDriveFolderName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
