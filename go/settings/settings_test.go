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
				def.OpenLockTimeoutSec = 0
				def.QuitFlushTimeoutSec = 0
				if !reflect.DeepEqual(got, def) {
					t.Fatalf("got %+v, want %+v", got, def)
				}
			},
		},
		{
			name: "clamps concurrency, log horizon, collaboration mode, timers below min, and full scan below min",
			in: PluginSettings{
				CollaborationMode:   "bogus",
				IdleSyncDelaySec:    1,
				LocalEditLatencySec: 0,
				DriveSyncLatencySec: 2,
				FullScanIntervalMin: 1,
				MaxPendingRequests:  99,
				LogMinSeverity:      "BOGUS",
				LogHorizon:          5,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.CollaborationMode != CollaborationSingle {
					t.Errorf("CollaborationMode = %q, want %q", got.CollaborationMode, CollaborationSingle)
				}
				if got.IdleSyncDelaySec != MinIdleSyncDelaySec {
					t.Errorf("IdleSyncDelaySec = %d, want %d", got.IdleSyncDelaySec, MinIdleSyncDelaySec)
				}
				if got.LocalEditLatencySec != DefaultSettings().LocalEditLatencySec {
					t.Errorf("LocalEditLatencySec = %d, want %d", got.LocalEditLatencySec, DefaultSettings().LocalEditLatencySec)
				}
				if got.DriveSyncLatencySec != MinDriveSyncLatencySec {
					t.Errorf("DriveSyncLatencySec = %d, want %d", got.DriveSyncLatencySec, MinDriveSyncLatencySec)
				}
				if got.FullScanIntervalMin != MinFullScanIntervalMin {
					t.Errorf("FullScanIntervalMin = %d, want %d", got.FullScanIntervalMin, MinFullScanIntervalMin)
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
			name: "clamps timers and full scan above max and preserves multi collaboration mode",
			in: PluginSettings{
				CollaborationMode:   CollaborationMulti,
				IdleSyncDelaySec:    MaxIdleSyncDelaySec + 10,
				LocalEditLatencySec: MaxLocalEditLatencySec + 10,
				DriveSyncLatencySec: MaxDriveSyncLatencySec + 10,
				FullScanIntervalMin: MaxFullScanIntervalMin + 10,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.CollaborationMode != CollaborationMulti {
					t.Errorf("CollaborationMode = %q, want %q", got.CollaborationMode, CollaborationMulti)
				}
				if got.IdleSyncDelaySec != MaxIdleSyncDelaySec {
					t.Errorf("IdleSyncDelaySec = %d, want %d", got.IdleSyncDelaySec, MaxIdleSyncDelaySec)
				}
				if got.LocalEditLatencySec != MaxLocalEditLatencySec {
					t.Errorf("LocalEditLatencySec = %d, want %d", got.LocalEditLatencySec, MaxLocalEditLatencySec)
				}
				if got.DriveSyncLatencySec != MaxDriveSyncLatencySec {
					t.Errorf("DriveSyncLatencySec = %d, want %d", got.DriveSyncLatencySec, MaxDriveSyncLatencySec)
				}
				if got.FullScanIntervalMin != MaxFullScanIntervalMin {
					t.Errorf("FullScanIntervalMin = %d, want %d", got.FullScanIntervalMin, MaxFullScanIntervalMin)
				}
			},
		},
		{
			name: "preserves independent IdleSyncDelaySec and LocalEditLatencySec within bounds",
			in: PluginSettings{
				CollaborationMode:   CollaborationMulti,
				IdleSyncDelaySec:    10,
				LocalEditLatencySec: 45,
				DriveSyncLatencySec: 15,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.IdleSyncDelaySec != 10 {
					t.Errorf("IdleSyncDelaySec = %d, want 10", got.IdleSyncDelaySec)
				}
				if got.LocalEditLatencySec != 45 {
					t.Errorf("LocalEditLatencySec = %d, want 45", got.LocalEditLatencySec)
				}
				if got.DriveSyncLatencySec != 15 {
					t.Errorf("DriveSyncLatencySec = %d, want 15", got.DriveSyncLatencySec)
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
		{"default kept", 5, 5},
		{"zero means off and stays zero", 0, 0},
		{"negative gets the default", -1, DefaultSettings().OpenLockTimeoutSec},
		{"maximum kept", MaxOpenLockTimeoutSec, MaxOpenLockTimeoutSec},
		{"above the maximum is clamped", MaxOpenLockTimeoutSec + 1, MaxOpenLockTimeoutSec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultSettings()
			cfg.OpenLockTimeoutSec = tc.in
			if got := NormalizeSettings(cfg).OpenLockTimeoutSec; got != tc.want {
				t.Fatalf("OpenLockTimeoutSec %d normalizes to %d, want %d", tc.in, got, tc.want)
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
		{"default kept", 5, 5},
		{"zero means off and stays zero", 0, 0},
		{"negative gets the default", -1, DefaultSettings().QuitFlushTimeoutSec},
		{"maximum kept", MaxQuitFlushTimeoutSec, MaxQuitFlushTimeoutSec},
		{"above the maximum is clamped", MaxQuitFlushTimeoutSec + 1, MaxQuitFlushTimeoutSec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultSettings()
			cfg.QuitFlushTimeoutSec = tc.in
			if got := NormalizeSettings(cfg).QuitFlushTimeoutSec; got != tc.want {
				t.Fatalf("QuitFlushTimeoutSec %d normalizes to %d, want %d", tc.in, got, tc.want)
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

func TestPresenceTypesAndLegacyKeyIgnore(t *testing.T) {
	t.Run("SyncStatusSnapshot with Presence round-trips JSON", func(t *testing.T) {
		want := SyncStatusSnapshot{
			Presence: PresenceStatus{
				LocalActive:        true,
				PeerMode:           PeerModeOverlap,
				PollIntervalSec:    10,
				QuietDelaySec:      10,
				StreamCapSec:       15,
				VisiblePaths:       []string{"Notes/a.md"},
				RootVersion:        42,
				SelfPresentOnDrive: true,
				Entries: []PresencePeerEntry{
					{
						ClientKey:    "vsp_abcd1234",
						IsSelf:       true,
						UpdatedAtSec: 1700000000,
						AgeSec:       5,
						Fresh:        true,
						Views:        []string{"Notes/a.md"},
					},
				},
			},
		}
		data, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("json.Marshal snapshot: %v", err)
		}
		var got SyncStatusSnapshot
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("json.Unmarshal snapshot: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("snapshot round-trip mismatch:\ngot  %+v\nwant %+v", got, want)
		}
	})

	t.Run("SetUserActiveRequest round-trips JSON", func(t *testing.T) {
		want := SetUserActiveRequest{Active: true}
		data, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("json.Marshal SetUserActiveRequest: %v", err)
		}
		var got SetUserActiveRequest
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("json.Unmarshal SetUserActiveRequest: %v", err)
		}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("PluginSettings ignores unknown legacy keys on unmarshal and normalize", func(t *testing.T) {
		raw := []byte(`{"syncRootFolder":"MyVault","legacyUnknownKey":123,"oldMode":"foo"}`)
		var cfg PluginSettings
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("json.Unmarshal with unknown keys failed: %v", err)
		}
		got := NormalizeSettings(cfg)
		if got.SyncRootFolder != "MyVault" {
			t.Fatalf("SyncRootFolder = %q, want %q", got.SyncRootFolder, "MyVault")
		}
	})
}
