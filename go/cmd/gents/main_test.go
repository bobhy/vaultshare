package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"vaultshare/go/settings"
)

func TestParseJSONTag(t *testing.T) {
	type sample struct {
		Ignored    string `json:"-"`
		Untagged   string
		OmitOnly   string `json:",omitempty"`
		Renamed    string `json:"customName"`
		RenamedOpt string `json:"optName,omitempty"`
	}
	typ := reflect.TypeFor[sample]()
	cases := []struct {
		field    string
		wantName string
		wantOmit bool
	}{
		{"Ignored", "", false},
		{"Untagged", "Untagged", false},
		{"OmitOnly", "OmitOnly", true},
		{"Renamed", "customName", false},
		{"RenamedOpt", "optName", true},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			f, ok := typ.FieldByName(tc.field)
			if !ok {
				t.Fatalf("field %q not found", tc.field)
			}
			gotName, gotOmit := parseJSONTag(f)
			if gotName != tc.wantName || gotOmit != tc.wantOmit {
				t.Fatalf("parseJSONTag(%s) = (%q, %v), want (%q, %v)", tc.field, gotName, gotOmit, tc.wantName, tc.wantOmit)
			}
		})
	}
}

func TestGoTypeToTS(t *testing.T) {
	type nested struct{}
	cases := []struct {
		name    string
		typ     reflect.Type
		want    string
		wantErr bool
	}{
		{"string", reflect.TypeFor[string](), "string", false},
		{"bool", reflect.TypeFor[bool](), "boolean", false},
		{"int", reflect.TypeFor[int](), "number", false},
		{"int64", reflect.TypeFor[int64](), "number", false},
		{"float64", reflect.TypeFor[float64](), "number", false},
		{"pointer", reflect.TypeFor[*string](), "string", false},
		{"slice", reflect.TypeFor[[]int](), "number[]", false},
		{"string map", reflect.TypeFor[map[string]bool](), "Record<string, boolean>", false},
		{"struct", reflect.TypeFor[nested](), "nested", false},
		{"non-string map key", reflect.TypeFor[map[int]string](), "", true},
		{"unsupported chan", reflect.TypeFor[chan int](), "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := goTypeToTS(tc.typ)
			if (err != nil) != tc.wantErr {
				t.Fatalf("goTypeToTS(%s) err = %v, wantErr=%v", tc.typ, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("goTypeToTS(%s) = %q, want %q", tc.typ, got, tc.want)
			}
		})
	}
}

func TestTSLiteral(t *testing.T) {
	cases := []struct {
		name string
		val  any
		want string
	}{
		{"plain string", "hello", "'hello'"},
		{"escaped quotes and backslash", `a'b\c`, `'a\'b\\c'`},
		{"escaped control characters", "a\nb\rc\td", `'a\nb\rc\td'`},
		{"escaped NUL DEL and unicode line separators", "a\x00b\x1fc\x7fd\u2028e\u2029f", `'a\u0000b\u001fc\u007fd\u2028e\u2029f'`},
		{"string slice", []string{"a", "b'c"}, `['a', 'b\'c']`},
		{"int", 42, "42"},
		{"bool", true, "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tsLiteral(tc.val)
			if err != nil {
				t.Fatalf("tsLiteral(%v): %v", tc.val, err)
			}
			if got != tc.want {
				t.Fatalf("tsLiteral(%v) = %q, want %q", tc.val, got, tc.want)
			}
		})
	}
}

func TestEmitTypeTreeAndCodegenSmoke(t *testing.T) {
	t.Run("emits nested struct dependencies before parent and deduplicates", func(t *testing.T) {
		type Child struct {
			ID string `json:"id"`
		}
		type Secret struct {
			Token string `json:"token"`
		}
		type Parent struct {
			Skip   string            `json:"-"`
			hidden Secret            `json:"hidden"`
			First  Child             `json:"first"`
			List   []Child           `json:"list,omitempty"`
			Note   string            `json:"note,omitempty"`
			Meta   map[string]string `json:"meta,omitempty"`
		}
		var buf bytes.Buffer
		emitted := make(map[reflect.Type]bool)
		if err := emitTypeTree(&buf, reflect.TypeFor[Parent](), "Parent doc.", emitted); err != nil {
			t.Fatalf("emitTypeTree: %v", err)
		}
		out := buf.String()
		childIdx := strings.Index(out, "export interface Child")
		parentIdx := strings.Index(out, "export interface Parent")
		if childIdx < 0 || parentIdx < 0 || childIdx > parentIdx {
			t.Fatalf("expected Child emitted before Parent:\n%s", out)
		}
		if strings.Count(out, "export interface Child") != 1 {
			t.Fatalf("expected Child emitted once:\n%s", out)
		}
		if strings.Contains(out, "Skip") || strings.Contains(out, "hidden") || strings.Contains(out, "Secret") {
			t.Fatalf("expected json:\"-\" and unexported fields/types omitted:\n%s", out)
		}
		if !strings.Contains(out, "\tlist?: Child[];\n") ||
			!strings.Contains(out, "\tnote?: string;\n") ||
			!strings.Contains(out, "\tmeta?: Record<string, string>;\n") {
			t.Fatalf("expected optional fields for omitempty:\n%s", out)
		}
	})

	t.Run("full rootTypes, defaults, limits, and drive check smoke", func(t *testing.T) {
		var buf bytes.Buffer
		emitted := make(map[reflect.Type]bool)
		for _, spec := range rootTypes {
			if err := emitTypeTree(&buf, spec.typ, spec.doc, emitted); err != nil {
				t.Fatalf("emitTypeTree(%s): %v", spec.typ.Name(), err)
			}
		}
		if err := writeDefaults(&buf, settings.DefaultSettings()); err != nil {
			t.Fatalf("writeDefaults: %v", err)
		}
		writeLimits(&buf)
		writeDriveCheck(&buf)
		out := buf.String()
		for _, want := range []string{
			"export interface PluginSettings",
			"export interface GlobalStatusEvent",
			"export interface PresencePeerEntry",
			"export interface PresenceStatus",
			"export interface SetUserActiveRequest",
			"export interface ConflictItem",
			"export const DEFAULT_SETTINGS: PluginSettings =",
			"export const SETTINGS_LIMITS =",
			"maxMiddleResolutions: 2,",
			"minOpenLockTimeoutSec: 0,",
			"maxOpenLockTimeoutSec: 60,",
			"minQuitFlushTimeoutSec: 0,",
			"maxQuitFlushTimeoutSec: 60,",
			"minFullScanIntervalMin: 5,",
			"maxFullScanIntervalMin: 10080,",
			"minPollIntervalSec: 2,",
			"maxPollIntervalSec: 3600,",
			"export const DRIVE_CHECK =",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("generated output missing %q", want)
			}
		}
		for _, legacy := range []string{
			"collaborationMode",
			"idleSyncDelaySec",
			"localEditLatencySec",
			"driveSyncLatencySec",
		} {
			if strings.Contains(out, legacy) {
				t.Errorf("generated output unexpectedly contains legacy key %q", legacy)
			}
		}
	})
}
