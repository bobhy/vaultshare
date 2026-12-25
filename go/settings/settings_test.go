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

func TestMaxHTTPRequests(t *testing.T) {
	tests := []struct {
		name    string
		workers int
		want    int
	}{
		{name: "zero falls back to default", workers: 0, want: DefaultSettings().MaxConcurrentWorkers + DriveRequestHeadroom},
		{name: "default 3 workers allows 6 HTTP requests", workers: 3, want: 6},
		{name: "max 10 workers allows 13 HTTP requests", workers: 10, want: 13},
		{name: "over-limit clamped to max", workers: 99, want: MaxConcurrentWorkersLimit + DriveRequestHeadroom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MaxHTTPRequests(PluginSettings{MaxConcurrentWorkers: tc.workers})
			if got != tc.want {
				t.Fatalf("MaxHTTPRequests(%d) = %d, want %d", tc.workers, got, tc.want)
			}
		})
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
			name: "clamps concurrency, log horizon, and full scan below min",
			in: PluginSettings{
				FullScanIntervalMin:  1,
				MaxConcurrentWorkers: 99,
				LogMinSeverity:       "BOGUS",
				LogHorizon:           5,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.FullScanIntervalMin != MinFullScanIntervalMin {
					t.Errorf("FullScanIntervalMin = %d, want %d", got.FullScanIntervalMin, MinFullScanIntervalMin)
				}
				if got.MaxConcurrentWorkers != MaxConcurrentWorkersLimit {
					t.Errorf("MaxConcurrentWorkers = %d, want %d", got.MaxConcurrentWorkers, MaxConcurrentWorkersLimit)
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
			name: "clamps full scan above max",
			in: PluginSettings{
				FullScanIntervalMin: MaxFullScanIntervalMin + 10,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.FullScanIntervalMin != MaxFullScanIntervalMin {
					t.Errorf("FullScanIntervalMin = %d, want %d", got.FullScanIntervalMin, MaxFullScanIntervalMin)
				}
			},
		},
		{
			name: "clamps upper LogHorizon and lower MaxConcurrentWorkers",
			in: PluginSettings{
				MaxConcurrentWorkers: -3,
				LogHorizon:           MaxLogHorizon + 500,
			},
			check: func(t *testing.T, got PluginSettings) {
				if got.MaxConcurrentWorkers != DefaultSettings().MaxConcurrentWorkers {
					t.Errorf("MaxConcurrentWorkers = %d, want default %d", got.MaxConcurrentWorkers, DefaultSettings().MaxConcurrentWorkers)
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

func TestNormalizeSchemaVersionAndPollBounds(t *testing.T) {
	cases := []struct {
		name       string
		schemaIn   int
		minIn      int
		maxIn      int
		wantSchema int
		wantMin    int
		wantMax    int
	}{
		{"defaults when zero", 0, 0, 0, SettingsSchemaVersion, 10, 60},
		{"negative schema defaults to 1", -2, 10, 60, SettingsSchemaVersion, 10, 60},
		{"preserves positive schema", 3, 10, 60, 3, 10, 60},
		{"accepts minimum 2 seconds", 1, 2, 2, 1, 2, 2},
		{"clamps below min and above max", 1, 1, MaxPollIntervalSec + 10, 1, MinPollIntervalSec, MaxPollIntervalSec},
		{"clamps max below min up to min", 1, 120, 30, 1, 120, 120},
		{"clamps min above max and max below min", 1, MaxPollIntervalSec + 5, 1, 1, MaxPollIntervalSec, MaxPollIntervalSec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultSettings()
			cfg.SchemaVersion = tc.schemaIn
			cfg.MinPollIntervalSec = tc.minIn
			cfg.MaxPollIntervalSec = tc.maxIn
			got := NormalizeSettings(cfg)
			if got.SchemaVersion != tc.wantSchema || got.MinPollIntervalSec != tc.wantMin || got.MaxPollIntervalSec != tc.wantMax {
				t.Fatalf("got schema=%d min=%d max=%d, want schema=%d min=%d max=%d",
					got.SchemaVersion, got.MinPollIntervalSec, got.MaxPollIntervalSec,
					tc.wantSchema, tc.wantMin, tc.wantMax)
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
		raw := []byte(`{"syncRootFolder":"MyVault","collaborationMode":"multi","idleSyncDelaySec":120,"localEditLatencySec":15,"driveSyncLatencySec":30,"legacyUnknownKey":123,"oldMode":"foo"}`)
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
