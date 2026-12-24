package merge

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestReconcileTextCleanAndShortCircuits(t *testing.T) {
	tests := []struct {
		name        string
		base        string
		local       string
		remote      string
		wantKind    string
		wantChanged bool
		wantContent string
	}{
		{
			name:        "local equals remote no-op",
			base:        "a\nb\nc",
			local:       "a\nx\nc",
			remote:      "a\nx\nc",
			wantKind:    "clean",
			wantChanged: false,
			wantContent: "a\nx\nc",
		},
		{
			name:        "local unchanged takes remote without pushing",
			base:        "a\nb\nc",
			local:       "a\nb\nc",
			remote:      "a\nb\nd",
			wantKind:    "clean",
			wantChanged: false,
			wantContent: "a\nb\nd",
		},
		{
			name:        "remote unchanged pushes local",
			base:        "a\nb\nc",
			local:       "x\nb\nc",
			remote:      "a\nb\nc",
			wantKind:    "clean",
			wantChanged: true,
			wantContent: "x\nb\nc",
		},
		{
			name:        "disjoint edits merge cleanly",
			base:        "line 1\nline 2\nline 3\nline 4",
			local:       "local 1\nline 2\nline 3\nline 4",
			remote:      "line 1\nline 2\nline 3\nremote 4",
			wantKind:    "clean",
			wantChanged: true,
			wantContent: "local 1\nline 2\nline 3\nremote 4",
		},
		{
			name:        "deletion and disjoint edit merge cleanly",
			base:        "one\ntwo\nthree\nfour",
			local:       "one\nthree\nfour",
			remote:      "one\ntwo\nthree\nfour-updated",
			wantKind:    "clean",
			wantChanged: true,
			wantContent: "one\nthree\nfour-updated",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ReconcileText(tc.base, tc.local, tc.remote)
			if got.Kind != tc.wantKind || got.Changed != tc.wantChanged || got.Content != tc.wantContent {
				t.Fatalf("ReconcileText() = %+v, want kind=%q changed=%v content=%q", got, tc.wantKind, tc.wantChanged, tc.wantContent)
			}
		})
	}
}

func TestReconcileVersionsNWayAndPlainMarkers(t *testing.T) {
	base := "header\noriginal\nfooter"
	v1 := "header\nv1\nfooter"
	v2 := "header\nv2\nfooter"
	v3 := "header\nv3\nfooter"

	mdRes := ReconcileVersions(base, true, []string{v1, v2, v3}, StyleForPath("Notes/Test.md"))
	if mdRes.Kind != "folded" {
		t.Fatalf("expected folded markdown, got %+v", mdRes)
	}
	if !strings.Contains(mdRes.Content, MarkerOpen) || !strings.Contains(mdRes.Content, "`===== A3`") {
		t.Fatalf("expected backtick A3 marker in:\n%s", mdRes.Content)
	}

	txtRes := ReconcileVersions(base, true, []string{v1, v2}, StyleForPath("Notes/Test.txt"))
	if txtRes.Kind != "folded" {
		t.Fatalf("expected folded plain text, got %+v", txtRes)
	}
	if !strings.Contains(txtRes.Content, PlainMarkerOpen) || strings.Contains(txtRes.Content, "`<<<<<") {
		t.Fatalf("expected plain markers without backticks in:\n%s", txtRes.Content)
	}
	if parsed, ok := ParseConflictFileWith(txtRes.Content, MarkerStylePlain); !ok || EmitConflictFileWith(parsed, MarkerStylePlain) != txtRes.Content {
		t.Fatalf("plain marker round-trip failed:\n%s", txtRes.Content)
	}

	// 2-way fallback without base keeps matching prefix/suffix lines outside conflict region.
	twoWay := ReconcileVersions("", false, []string{v1, v2}, MarkerStyleBacktick)
	if twoWay.Kind != "folded" {
		t.Fatalf("expected folded 2-way result, got %+v", twoWay)
	}
	if !strings.HasPrefix(twoWay.Content, "header\n"+MarkerOpen) || !strings.HasSuffix(twoWay.Content, MarkerClose+"\nfooter") {
		t.Fatalf("2-way fallback wrapped stable lines:\n%s", twoWay.Content)
	}
}

func TestDiff3MergeInsertionAtEditAndDeleteBoundary(t *testing.T) {
	t.Run("multi-line delete vs insertion at same start index does not panic and is symmetric", func(t *testing.T) {
		o := []string{"L0", "L1", "L2", "L3", "L4"}
		a := []string{"L0", "L4"}
		b := []string{"L0", "INS", "L1", "L2", "L3", "L4"}

		regAB := Diff3Merge(a, o, b)
		regBA := Diff3Merge(b, o, a)
		if len(regAB) != 3 || regAB[1].Conflict == nil {
			t.Fatalf("expected [OK(L0), Conflict, OK(L4)], got %+v", regAB)
		}
		if len(regBA) != 3 || regBA[1].Conflict == nil {
			t.Fatalf("expected symmetric [OK(L0), Conflict, OK(L4)], got %+v", regBA)
		}
		if !slices.Equal(regAB[1].Conflict.O, []string{"L1", "L2", "L3"}) ||
			!slices.Equal(regAB[1].Conflict.A, []string{}) ||
			!slices.Equal(regAB[1].Conflict.B, []string{"INS", "L1", "L2", "L3"}) {
			t.Fatalf("unexpected conflict hunk AB: %+v", regAB[1].Conflict)
		}
		if !slices.Equal(regBA[1].Conflict.O, regAB[1].Conflict.O) ||
			!slices.Equal(regBA[1].Conflict.A, regAB[1].Conflict.B) ||
			!slices.Equal(regBA[1].Conflict.B, regAB[1].Conflict.A) {
			t.Fatalf("asymmetric conflict hunks: AB=%+v BA=%+v", regAB[1].Conflict, regBA[1].Conflict)
		}
	})

	t.Run("single-line edit vs insertion at same start index conflicts instead of duplicating base", func(t *testing.T) {
		o := []string{"L0", "L1", "L2"}
		a := []string{"L0", "L1_mod", "L2"}
		b := []string{"L0", "INS", "L1", "L2"}

		resAB := ReconcileText(joinLines(o), joinLines(a), joinLines(b))
		resBA := ReconcileText(joinLines(o), joinLines(b), joinLines(a))
		if resAB.Kind != "folded" || resBA.Kind != "folded" {
			t.Fatalf("expected folded conflict in both orders, got AB=%+v BA=%+v", resAB, resBA)
		}
		if !strings.Contains(resAB.Content, "L1_mod") || !strings.Contains(resAB.Content, "INS\nL1") {
			t.Fatalf("missing expected alternatives in:\n%s", resAB.Content)
		}
	})
}

func TestReconcileVersionsThreeWayAndTwoWayInsertions(t *testing.T) {
	t.Run("3 versions without base preserves all 3 alternatives", func(t *testing.T) {
		versions := []string{"header\nA\nfooter", "header\nB\nfooter", "header\nC\nfooter"}
		res := ReconcileVersions("", false, versions, MarkerStyleBacktick)
		if res.Kind != "folded" {
			t.Fatalf("expected folded, got %+v", res)
		}
		// Alternatives are labelled in canonical (content MD5) order, not input
		// order: md5 of A < C < B.
		for _, want := range []string{"`===== A1`\nA", "`===== A2`\nC", "`===== A3`\nB"} {
			if !strings.Contains(res.Content, want) {
				t.Fatalf("missing %q in:\n%s", want, res.Content)
			}
		}
	})

	t.Run("3 versions with pure-insertion base preserves all 3 alternatives", func(t *testing.T) {
		versions := []string{"header\nA\nfooter", "header\nB\nfooter", "header\nC\nfooter"}
		res := ReconcileVersions("header\nfooter", true, versions, MarkerStyleBacktick)
		if res.Kind != "folded" {
			t.Fatalf("expected folded, got %+v", res)
		}
		for _, want := range []string{"`===== A1`\nA", "`===== A2`\nC", "`===== A3`\nB"} {
			if !strings.Contains(res.Content, want) {
				t.Fatalf("missing %q in:\n%s", want, res.Content)
			}
		}
	})

	t.Run("ReconcileText folds 3rd insertion into existing empty-base conflict", func(t *testing.T) {
		base := "header\nfooter"
		step1 := ReconcileText(base, "header\nA\nfooter", "header\nB\nfooter")
		if step1.Kind != "folded" {
			t.Fatalf("expected step1 folded, got %+v", step1)
		}
		step2 := ReconcileText(base, step1.Content, "header\nC\nfooter")
		if step2.Kind != "folded" || !strings.Contains(step2.Content, "`===== A3`\nC") {
			t.Fatalf("expected A3 folded into empty-base region, got:\n%s", step2.Content)
		}
	})
}

func TestReconcileVersionsDisjointCleanEditsAndMultiRegion(t *testing.T) {
	base := "line 1\nline 2\nline 3\nline 4"
	v1 := "v1_line1\nline 2\nline 3\nline 4"
	v2 := "v2_line1\nline 2\nline 3\nline 4"
	v3 := "line 1\nline 2\nline 3\nv3_line4"

	for _, order := range [][]string{
		{v1, v2, v3},
		{v1, v3, v2},
		{v3, v1, v2},
	} {
		res := ReconcileVersions(base, true, order, MarkerStyleBacktick)
		if res.Kind != "folded" {
			t.Fatalf("expected folded for order %v, got %+v", order, res)
		}
		if !strings.Contains(res.Content, "v1_line1") ||
			!strings.Contains(res.Content, "v2_line1") ||
			!strings.HasSuffix(res.Content, "\nline 2\nline 3\nv3_line4") {
			t.Fatalf("expected conflict on line 1 + clean edit on line 4, got:\n%s", res.Content)
		}
	}

	// Multiple distinct conflict regions across 3 versions.
	v4 := "line 1\nline 2\nline 3\nv4_line4"
	multi := ReconcileVersions(base, true, []string{v1, v2, v3, v4}, MarkerStyleBacktick)
	if multi.Kind != "folded" {
		t.Fatalf("expected folded multi-region result, got %+v", multi)
	}
	parsed, ok := ParseConflictFile(multi.Content)
	if !ok || len(regionsOf(parsed)) != 2 {
		t.Fatalf("expected 2 conflict regions, got ok=%v content:\n%s", ok, multi.Content)
	}
}

func TestPlainTextDividersAndInlineBacktickProse(t *testing.T) {
	t.Run("plain text files with ===== dividers merge cleanly", func(t *testing.T) {
		base := "Title\n================\nBody line 1\nBody line 2"
		local := "Title\n================\nBody line 1 edited\nBody line 2"
		remote := "Title\n================\nBody line 1\nBody line 2 edited"

		res := ReconcileTextWith(base, local, remote, MarkerStylePlain)
		if res.Kind != "clean" {
			t.Fatalf("expected clean merge on plain text with ===== divider, got %+v", res)
		}
		want := "Title\n================\nBody line 1 edited\nBody line 2 edited"
		if res.Content != want {
			t.Fatalf("got:\n%s\nwant:\n%s", res.Content, want)
		}
		if HasConflictMarkersWith(res.Content, MarkerStylePlain) {
			t.Fatalf("plain divider falsely detected as conflict marker")
		}
	})

	t.Run("inline backtick marker mentions in prose do not trigger conflict detection", func(t *testing.T) {
		prose := "Notes about VaultShare:\nInline mention of `<<<<< conflict` and `>>>>> conflict` in a sentence.\nEnd."
		if HasConflictMarkers(prose) {
			t.Fatalf("inline prose mention falsely flagged by HasConflictMarkers")
		}
		res := ReconcileText(prose, prose+"\nAdded local", prose)
		if res.Kind != "clean" {
			t.Fatalf("expected clean merge for prose mentioning markers inline, got %+v", res)
		}
	})

	t.Run("orphan whole-line marker is still flagged and rejected by parser", func(t *testing.T) {
		corrupt := "Header\n`<<<<< conflict`\n Orphaned body"
		if !HasConflictMarkers(corrupt) {
			t.Fatalf("expected orphan whole-line marker to be detected")
		}
		if _, ok := ParseConflictFile(corrupt); ok {
			t.Fatalf("expected ParseConflictFile to reject unclosed marker")
		}
	})
}

func TestCRLFNormalizationDuplicateLabelsAndNonUTF8(t *testing.T) {
	t.Run("CRLF and LF cross-platform disjoint edits merge cleanly", func(t *testing.T) {
		base := "a\r\nb\r\nc"
		local := "a_mod\nb\nc"
		remote := "a\r\nb\r\nc_mod"

		res := ReconcileText(base, local, remote)
		if res.Kind != "clean" || res.Content != "a_mod\nb\nc_mod" {
			t.Fatalf("expected clean cross-platform CRLF/LF merge, got %+v", res)
		}
	})

	t.Run("duplicate alternative labels in a conflict block are rejected", func(t *testing.T) {
		dup := strings.Join([]string{
			MarkerOpen,
			"`===== base`",
			"orig",
			"`===== A1`",
			"first",
			"`===== A1`",
			"second",
			MarkerClose,
		}, "\n")
		if _, ok := ParseConflictFile(dup); ok {
			t.Fatalf("expected ParseConflictFile to reject duplicate A1 labels")
		}
	})

	t.Run("distinct invalid UTF-8 byte sequences do not collide in normKey", func(t *testing.T) {
		base := "header\norig\nfooter"
		v1 := "header\nbyte-\xe8\nfooter"
		v2 := "header\nbyte-\xe9\nfooter"
		v3 := "header\nbyte-\xea\nfooter"

		res := ReconcileVersions(base, true, []string{v1, v2, v3}, MarkerStyleBacktick)
		if res.Kind != "folded" || !strings.Contains(res.Content, "`===== A3`") {
			t.Fatalf("expected all 3 non-UTF-8 alternatives preserved, got:\n%q", res.Content)
		}
	})
}

func TestLargeFileDiffMemoryAndSpeed(t *testing.T) {
	const totalLines = 10_000
	baseLines := make([]string, totalLines)
	for i := range totalLines {
		baseLines[i] = fmt.Sprintf("line-%05d: original content", i)
	}
	localLines := slices.Clone(baseLines)
	remoteLines := slices.Clone(baseLines)

	localLines[5] = "line-00005: local edit near top"
	localLines[5000] = "line-05000: local edit in middle"
	remoteLines[9990] = "line-09990: remote edit near bottom"

	res := ReconcileText(joinLines(baseLines), joinLines(localLines), joinLines(remoteLines))
	if res.Kind != "clean" {
		t.Fatalf("expected clean merge on 10,000-line file, got kind=%s", res.Kind)
	}
	outLines := splitLines(res.Content)
	if len(outLines) != totalLines ||
		outLines[5] != localLines[5] ||
		outLines[5000] != localLines[5000] ||
		outLines[9990] != remoteLines[9990] {
		t.Fatalf("unexpected merged lines on 10,000-line file (len=%d)", len(outLines))
	}

	// Exercise Hirschberg fallback on a 1,000-line repetitive un-anchorable span (1M cells > maxExactDPCells).
	repA := make([]string, 1000)
	repB := make([]string, 1000)
	for i := range 1000 {
		repA[i] = fmt.Sprintf("rep-%d", i%7)
		repB[i] = fmt.Sprintf("rep-%d", (i+1)%7)
	}
	blocks := DiffIndices(repA, repB)
	if len(blocks) == 0 {
		t.Fatalf("expected non-empty diff blocks on repetitive span")
	}
}

// toCRLF converts every LF line break in s to CRLF.
func toCRLF(s string) string {
	return strings.ReplaceAll(s, "\n", "\r\n")
}

func TestReconcileLineEndings(t *testing.T) {
	tests := []struct {
		name        string
		run         func() ReconcileResult
		wantKind    string
		wantContent string
	}{
		{
			name: "CRLF disjoint edits stay CRLF",
			run: func() ReconcileResult {
				return ReconcileText("a\r\nb\r\nc\r\n", "a2\r\nb\r\nc\r\n", "a\r\nb\r\nc2\r\n")
			},
			wantKind:    "clean",
			wantContent: "a2\r\nb\r\nc2\r\n",
		},
		{
			name: "LF local keeps LF when remote is CRLF",
			run: func() ReconcileResult {
				return ReconcileText("a\nb\nc", "a2\nb\nc", "a\r\nb\r\nc2")
			},
			wantKind:    "clean",
			wantContent: "a2\nb\nc2",
		},
		{
			name: "CRLF local keeps CRLF when remote and base are LF",
			run: func() ReconcileResult {
				return ReconcileText("a\nb\nc", "a2\r\nb\r\nc", "a\nb\nc2")
			},
			wantKind:    "clean",
			wantContent: "a2\r\nb\r\nc2",
		},
		{
			name: "conflict markers use the local CRLF line ending",
			run: func() ReconcileResult {
				return ReconcileText("a\r\nb\r\nc", "a\r\nL\r\nc", "a\r\nR\r\nc")
			},
			wantKind:    "folded",
			wantContent: toCRLF(ReconcileText("a\nb\nc", "a\nL\nc", "a\nR\nc").Content),
		},
		{
			name: "local equal to remote apart from line endings returns local bytes",
			run: func() ReconcileResult {
				return ReconcileText("a\nb", "a\r\nb2", "a\nb2")
			},
			wantKind:    "clean",
			wantContent: "a\r\nb2",
		},
		{
			name: "local without line breaks takes the remote line ending",
			run: func() ReconcileResult {
				return ReconcileText("x", "x", "x\r\ny")
			},
			wantKind:    "clean",
			wantContent: "x\r\ny",
		},
		{
			name: "mostly-CRLF local is re-emitted as uniform CRLF",
			run: func() ReconcileResult {
				return ReconcileText("a\nb\nc\nd", "a2\r\nb\r\nc\nd", "a\nb\nc\nd2")
			},
			wantKind:    "clean",
			wantContent: "a2\r\nb\r\nc\r\nd2",
		},
		{
			name: "ReconcileVersions emits LF when a CRLF version is passed first",
			run: func() ReconcileResult {
				return ReconcileVersions("a\nb\nc\nd\ne", true, []string{"a2\r\nb\r\nc\r\nd\r\ne", "a\nb\nc2\nd\ne", "a\nb\nc\nd\ne2"}, MarkerStylePlain)
			},
			wantKind:    "clean",
			wantContent: "a2\nb\nc2\nd\ne2",
		},
		{
			name: "ReconcileVersions emits LF when every version and the base are CRLF",
			run: func() ReconcileResult {
				return ReconcileVersions("a\r\nb\r\nc", true, []string{"a2\r\nb\r\nc", "a\r\nb\r\nc2"}, MarkerStylePlain)
			},
			wantKind:    "clean",
			wantContent: "a2\nb\nc2",
		},
		{
			name: "ReconcileVersions: copies differing only in line endings count as one, emitted LF",
			run: func() ReconcileResult {
				return ReconcileVersions("x", true, []string{"a\r\nb", "a\nb"}, MarkerStylePlain)
			},
			wantKind:    "clean",
			wantContent: "a\nb",
		},
		{
			name: "ReconcileVersions without base, mixed line endings, emits LF markers",
			run: func() ReconcileResult {
				return ReconcileVersions("", false, []string{"a\nR", "a\r\nL"}, MarkerStylePlain)
			},
			wantKind: "folded",
			// md5("a\nL") < md5("a\nR"), so L is A1 whichever order they come in.
			wantContent: "a\n<<<<< conflict\n===== base\n===== A1\nL\n===== A2\nR\n>>>>> conflict",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run()
			if got.Kind != tc.wantKind || got.Content != tc.wantContent {
				t.Fatalf("got kind=%s content=%q; want kind=%s content=%q", got.Kind, got.Content, tc.wantKind, tc.wantContent)
			}
		})
	}
}

func TestIsTextMergePathAndStyleForPath(t *testing.T) {
	cases := []struct {
		path      string
		wantText  bool
		wantStyle MarkerStyle
	}{
		{"note.md", true, MarkerStyleBacktick},
		{"folder/NOTE.MD", true, MarkerStyleBacktick},
		{"  notes.md  ", true, MarkerStyleBacktick},
		{"readme.txt", true, MarkerStylePlain},
		{"data.json", true, MarkerStylePlain},
		{"config.yaml", true, MarkerStylePlain},
		{"diagram.svg", true, MarkerStylePlain},
		{"image.png", false, MarkerStylePlain},
		{"doc.pdf", false, MarkerStylePlain},
		{"README", false, MarkerStylePlain},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := IsTextMergePath(tc.path); got != tc.wantText {
				t.Errorf("IsTextMergePath(%q) = %v, want %v", tc.path, got, tc.wantText)
			}
			if got := StyleForPath(tc.path); got != tc.wantStyle {
				t.Errorf("StyleForPath(%q) = %v, want %v", tc.path, got, tc.wantStyle)
			}
		})
	}
}

func TestKeepBothMalformedFallbackAndConflictedBase(t *testing.T) {
	t.Run("malformed conflict markers fall back to keepBoth", func(t *testing.T) {
		base := "intro\nbody\nend"
		malformed := "intro\n" + MarkerOpen + "\n`===== base`\nbody\n`===== A1`\nunclosed"
		remote := "intro\nremote edit\nend"

		res := ReconcileText(base, malformed, remote)
		if res.Kind != "keepBoth" {
			t.Fatalf("ReconcileText with malformed markers = %+v, want kind=keepBoth", res)
		}
	})

	t.Run("conflicted base with clean edits preserves all alternatives", func(t *testing.T) {
		baseConflict := strings.Join([]string{
			"top",
			MarkerOpen,
			"`===== base`",
			"orig",
			"`===== A1`",
			"branch1",
			"`===== A2`",
			"branch2",
			MarkerClose,
			"bottom",
		}, "\n")
		local := strings.Replace(baseConflict, "top", "top-local", 1)
		remote := strings.Replace(baseConflict, "bottom", "bottom-remote", 1)

		res := ReconcileText(baseConflict, local, remote)
		if res.Kind != "folded" {
			t.Fatalf("ReconcileText on conflicted base = %+v, want kind=folded", res)
		}
		for _, want := range []string{"top-local", "branch1", "branch2", "bottom-remote"} {
			if !strings.Contains(res.Content, want) {
				t.Errorf("reconciled content missing %q:\n%s", want, res.Content)
			}
		}
	})
}

func TestConflictRegionSharedBoundaryLines(t *testing.T) {
	type wantSeg struct {
		stable []string   // non-nil for a stable line run (prefix, between regions, suffix, or clean output)
		region [][]string // non-nil for a conflict region: index 0 = base, index 1.. = alternatives (order-independent)
	}

	assertSegmentsMatch := func(t *testing.T, label string, got []Segment, want []wantSeg) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %d segments, want %d\ngot: %+v", label, len(got), len(want), got)
		}
		for i := range want {
			if want[i].region == nil {
				if got[i].Kind != "stable" {
					t.Errorf("%s seg[%d] kind = %q, want \"stable\"", label, i, got[i].Kind)
					continue
				}
				if !slices.Equal(got[i].Lines, want[i].stable) {
					t.Errorf("%s seg[%d] stable = %q, want %q", label, i, got[i].Lines, want[i].stable)
				}
				continue
			}

			if got[i].Kind != "region" || got[i].Region == nil {
				t.Errorf("%s seg[%d] kind = %q, want \"region\"", label, i, got[i].Kind)
				continue
			}
			gotBase := baseSegmentOf(got[i].Region)
			wantBase := want[i].region[0]
			if !slices.Equal(gotBase, wantBase) {
				t.Errorf("%s seg[%d] base = %q, want %q", label, i, gotBase, wantBase)
			}
			var gotAlts [][]string
			for _, seg := range got[i].Region.Segments {
				if seg.Label != BaseLabel {
					gotAlts = append(gotAlts, seg.Lines)
				}
			}
			wantAlts := want[i].region[1:]
			if len(gotAlts) != len(wantAlts) {
				t.Errorf("%s seg[%d] got %d alternatives (%q), want %d (%q)",
					label, i, len(gotAlts), gotAlts, len(wantAlts), wantAlts)
				continue
			}
			used := make([]bool, len(wantAlts))
			for _, ga := range gotAlts {
				matched := false
				for j, wa := range wantAlts {
					if !used[j] && slices.Equal(ga, wa) {
						used[j] = true
						matched = true
						break
					}
				}
				if !matched {
					t.Errorf("%s seg[%d] unexpected alternative %q; want %q",
						label, i, ga, wantAlts)
				}
			}
		}
	}

	tests := []struct {
		name   string
		inputs []string  // index 0 = base, index 1.. = alternative versions (\n-separated)
		want   []wantSeg // full expected output: interleaved stable line runs and conflict regions
	}{
		{
			name:   "all segments share identical last line",
			inputs: []string{"A\nX\nY", "Y", "B1\nY"},
			want: []wantSeg{
				{region: [][]string{{"A", "X"}, nil, {"B1"}}},
				{stable: []string{"Y"}},
			},
		},
		{
			name:   "all segments share identical first line",
			inputs: []string{"X\nM\nZ\nW\nZ", "X\nM\nZ\nA1", "X\nM\nZ"},
			want: []wantSeg{
				{stable: []string{"X", "M", "Z"}},
				{region: [][]string{{"W", "Z"}, {"A1"}, nil}},
			},
		},
		{
			name:   "markdown blank line shared as last line across all segments",
			inputs: []string{"# Notes\n\nold item\n\n# Footer", "# Notes\n\n# Footer", "# Notes\nnew item\n\n# Footer"},
			want: []wantSeg{
				{stable: []string{"# Notes"}},
				{region: [][]string{{"", "old item"}, nil, {"new item"}}},
				{stable: []string{"", "# Footer"}},
			},
		},
		{
			name:   "markdown code fence shared as first line across all segments",
			inputs: []string{"# Title\nIntro\n```\nold code\n```", "# Title\nIntro\n```\nnew code", "# New Title\nIntro\n```"},
			want: []wantSeg{
				{stable: []string{"# New Title", "Intro", "```"}},
				{region: [][]string{{"old code", "```"}, {"new code"}, nil}},
			},
		},
		{
			name:   "multiple shared trailing lines across all segments",
			inputs: []string{"Y1\nY2\nX\nY1\nY2", "Y1\nY2", "B1\nY1\nY2"},
			want: []wantSeg{
				{region: [][]string{{"Y1", "Y2", "X"}, nil, {"B1"}}},
				{stable: []string{"Y1", "Y2"}},
			},
		},
		{
			name:   "multiple shared leading lines across all segments",
			inputs: []string{"X\nM\nZ1\nZ2\nW\nZ1\nZ2", "X\nM\nZ1\nZ2\nA1", "X2\nM\nZ1\nZ2"},
			want: []wantSeg{
				{stable: []string{"X2", "M", "Z1", "Z2"}},
				{region: [][]string{{"W", "Z1", "Z2"}, {"A1"}, nil}},
			},
		},
		{
			name:   "3-version conflict where all segments share both first and last line",
			inputs: []string{"X\nM\nZ\nW\nZ", "X\nM\nZ", "X2\nM\nZ", "X\nM\nZ\nV3\nZ"},
			want: []wantSeg{
				{stable: []string{"X2", "M", "Z"}},
				{region: [][]string{{"W", "Z"}, nil, {"V3", "Z"}}},
			},
		},
		{
			name:   "alternatives share first and last lines while base differs",
			inputs: []string{"orig", "same-first\nv1-mid\nsame-last", "same-first\nv2-mid\nsame-last"},
			want: []wantSeg{
				{stable: []string{"same-first"}},
				{region: [][]string{{"orig"}, {"v1-mid"}, {"v2-mid"}}},
				{stable: []string{"same-last"}},
			},
		},
		{
			name:   "alternatives share first and last lines on empty base insertion",
			inputs: []string{"top\nbottom", "top\nsame-first\nv1-mid\nsame-last\nbottom", "top\nsame-first\nv2-mid\nsame-last\nbottom"},
			want: []wantSeg{
				{stable: []string{"top", "same-first"}},
				{region: [][]string{nil, {"v1-mid"}, {"v2-mid"}}},
				{stable: []string{"same-last", "bottom"}},
			},
		},
		{
			name: "alternatives share leading lines on empty base append (one alt is a prefix of the other)",
			inputs: []string{
				"- [ ] lightning to usb3?",
				"- [ ] lightning to usb3?\n- [ ] ryobi sweeper?\n- [ ] ryobi flash?\n- [ ] #print3d cable run / stand",
				"- [ ] lightning to usb3?\n- [ ] ryobi sweeper?\n- [ ] ryobi flash?",
			},
			want: []wantSeg{
				{stable: []string{"- [ ] lightning to usb3?", "- [ ] ryobi sweeper?", "- [ ] ryobi flash?"}},
				{region: [][]string{nil, {"- [ ] #print3d cable run / stand"}, nil}},
			},
		},
		{
			name:   "base shares first line with one alt and last line with the other",
			inputs: []string{"L1\nL2\nL3", "L1\nA2\nA3", "B1\nB2\nL3"},
			want: []wantSeg{
				{region: [][]string{{"L1", "L2", "L3"}, {"L1", "A2", "A3"}, {"B1", "B2", "L3"}}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.inputs[0]
			versions := tc.inputs[1:]
			wantConflict := slices.ContainsFunc(tc.want, func(s wantSeg) bool { return s.region != nil })

			res := ReconcileVersions(base, true, versions, MarkerStyleBacktick)
			t.Logf("output:\n%s", res.Content)

			if !wantConflict {
				if res.Kind != "clean" || HasConflictMarkers(res.Content) {
					t.Fatalf("ReconcileVersions() = %+v, want clean with no conflict regions", res)
				}
			} else if res.Kind != "folded" {
				t.Fatalf("ReconcileVersions() = %+v, want kind=folded", res)
			}

			parsed, ok := ParseConflictFile(res.Content)
			if !ok {
				t.Fatalf("ParseConflictFile failed:\n%s", res.Content)
			}
			assertSegmentsMatch(t, "ReconcileVersions", parsed.Segments, tc.want)

			if len(versions) == 2 && !slices.ContainsFunc(tc.inputs, HasConflictMarkers) {
				regions := Diff3Merge(splitLines(versions[0]), splitLines(base), splitLines(versions[1]))
				gotDiff3 := make([]Segment, 0, len(regions))
				for _, r := range regions {
					if r.Conflict == nil {
						gotDiff3 = append(gotDiff3, Segment{Kind: "stable", Lines: r.OK})
					} else {
						gotDiff3 = append(gotDiff3, Segment{
							Kind: "region",
							Region: &ConflictRegion{
								Segments: []RegionSegment{
									{Label: BaseLabel, Lines: r.Conflict.O},
									{Label: "A1", Lines: r.Conflict.A},
									{Label: "A2", Lines: r.Conflict.B},
								},
							},
						})
					}
				}
				assertSegmentsMatch(t, "Diff3Merge", gotDiff3, tc.want)
			}
		})
	}
}
