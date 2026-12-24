package merge

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// propAlphabet is the small line vocabulary for random bases; the repeats and the
// empty line exercise LCS ties and blank-line handling.
var propAlphabet = []string{"a", "b", "c", "d", "e", "f", "g", ""}

// propIterations is the number of random cases TestPropMerge checks.
const propIterations = 20_000

// randText returns n random lines from propAlphabet joined with LF.
func randText(r *rand.Rand, n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = propAlphabet[r.IntN(len(propAlphabet))]
	}
	return strings.Join(lines, "\n")
}

// mutate applies 1–3 random line edits to base: inserting or replacing with a line
// unique to tag (so added lines are traceable), or deleting a line.
func mutate(r *rand.Rand, base string, tag string) string {
	lines := strings.Split(base, "\n")
	edits := 1 + r.IntN(3)
	for k := range edits {
		switch op := r.IntN(3); {
		case op == 0 || len(lines) == 0:
			pos := r.IntN(len(lines) + 1)
			ins := tag + "-" + string(rune('0'+k))
			lines = append(lines[:pos], append([]string{ins}, lines[pos:]...)...)
		case op == 1:
			pos := r.IntN(len(lines))
			lines = append(lines[:pos], lines[pos+1:]...)
		default:
			pos := r.IntN(len(lines))
			lines[pos] = tag + "-r" + string(rune('0'+k))
		}
	}
	return strings.Join(lines, "\n")
}

// lineSet returns the set of lines in s.
func lineSet(s string) map[string]bool {
	m := map[string]bool{}
	for l := range strings.SplitSeq(s, "\n") {
		m[l] = true
	}
	return m
}

// TestPropMerge checks merge invariants over random base/local/remote triples:
// identity merges are exact, lines added by any version survive 3-way and N-way
// merges, every line survives a 2-way merge, re-merging a result with itself is a
// no-op, and CRLF inputs merge to exactly the LF result (merges always emit LF).
func TestPropMerge(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	style := MarkerStylePlain
	fails := map[string]int{}
	example := map[string][3]string{}
	note := func(kind, b, l, rm string) {
		fails[kind]++
		if _, ok := example[kind]; !ok {
			example[kind] = [3]string{b, l, rm}
		}
	}
	addedLinesKept := func(kind string, res ReconcileResult, base string, versions ...string) {
		if res.Kind == "keepBoth" {
			return
		}
		out := lineSet(res.Content)
		baseSet := lineSet(base)
		for _, v := range versions {
			for l := range lineSet(v) {
				if !baseSet[l] && !out[l] {
					note(kind, base, versions[0], strings.Join(versions[1:], "\n----next----\n"))
					return
				}
			}
		}
	}

	hasSharedAltBounds := func(res ReconcileResult) bool {
		if res.Kind != "folded" {
			return false
		}
		parsed, ok := ParseConflictFileWith(res.Content, style)
		if !ok {
			return false
		}
		for _, reg := range regionsOf(parsed) {
			var alts [][]string
			for _, seg := range reg.Segments {
				if seg.Label != BaseLabel {
					alts = append(alts, seg.Lines)
				}
			}
			if pre, suf, _ := trimCommonConflictBounds(alts); len(pre) > 0 || len(suf) > 0 {
				return true
			}
		}
		return false
	}

	for range propIterations {
		base := randText(r, 2+r.IntN(8))
		local := mutate(r, base, "L")
		remote := mutate(r, base, "R")

		if got := ReconcileVersions(base, true, []string{local, base}, style); got.Content != local || HasConflictMarkersWith(got.Content, style) {
			note("local-vs-unchanged-base", base, local, base)
		}
		if got := ReconcileVersions(base, true, []string{base, remote}, style); got.Content != remote || HasConflictMarkersWith(got.Content, style) {
			note("unchanged-local-vs-remote", base, base, remote)
		}

		res := ReconcileVersions(base, true, []string{local, remote}, style)
		addedLinesKept("3way-added-line-lost", res, base, local, remote)
		if hasSharedAltBounds(res) {
			note("3way-shared-alt-bounds", base, local, remote)
		}
		if res.Kind != "keepBoth" {
			if again := ReconcileVersions(base, true, []string{res.Content, res.Content}, style); again.Content != res.Content {
				note("self-merge-not-idempotent", base, local, remote)
			}
		}
		if res.Kind == "clean" {
			if again := ReconcileVersions(local, true, []string{res.Content, local}, style); again.Content != res.Content {
				note("clean-merge-fast-forward-from-local", base, local, remote)
			}
		}

		crlf := ReconcileVersions(toCRLF(base), true, []string{toCRLF(local), toCRLF(remote)}, style)
		if crlf.Kind != res.Kind || crlf.Content != res.Content {
			note("crlf-input-not-merged-to-lf", base, local, remote)
		}

		res2 := ReconcileVersions("", false, []string{local, remote}, style)
		if hasSharedAltBounds(res2) {
			note("2way-shared-alt-bounds", "", local, remote)
		}
		if res2.Kind != "keepBoth" {
			out2 := lineSet(res2.Content)
			for _, v := range []string{local, remote} {
				for l := range lineSet(v) {
					if !out2[l] {
						note("2way-line-lost", "", local, remote)
					}
				}
			}
		}

		third := mutate(r, base, "T")
		res3 := ReconcileVersions(base, true, []string{local, remote, third}, style)
		addedLinesKept("nway3-added-line-lost", res3, base, local, remote, third)
		if hasSharedAltBounds(res3) {
			note("nway3-shared-alt-bounds", base, local, remote)
		}
	}

	for k, n := range fails {
		ex := example[k]
		t.Errorf("%s: %d failures; example:\nBASE:\n%q\nLOCAL:\n%q\nREMOTE:\n%q", k, n, ex[0], ex[1], ex[2])
	}
}

// permutations returns every ordering of vs.
func permutations(vs []string) [][]string {
	if len(vs) <= 1 {
		return [][]string{slices.Clone(vs)}
	}
	var out [][]string
	for i := range vs {
		rest := append(slices.Clone(vs[:i]), vs[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]string{vs[i]}, p...))
		}
	}
	return out
}

// TestPropOrderIndependent checks that ReconcileVersions gives identical bytes
// for every ordering of the same versions (rewrite plan P3.2): with and without a
// base, with 2–4 versions, with some versions in CRLF, and with a version that
// already holds conflict markers from an earlier merge. Two clients that hold
// different copies locally must reach the same result.
func TestPropOrderIndependent(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	style := MarkerStylePlain
	const iterations = 3_000
	failures := 0
	for range iterations {
		base := randText(r, 2+r.IntN(8))
		n := 2 + r.IntN(3)
		versions := make([]string, n)
		for i := range versions {
			versions[i] = mutate(r, base, string(rune('A'+i)))
			if r.IntN(4) == 0 {
				versions[i] = toCRLF(versions[i])
			}
		}
		if r.IntN(4) == 0 {
			// Replace one version with an earlier merge that may hold markers.
			prior := ReconcileVersions(base, true, []string{mutate(r, base, "P"), mutate(r, base, "Q")}, style)
			if prior.Kind != "keepBoth" {
				versions[0] = prior.Content
			}
		}
		hasBase := r.IntN(3) != 0

		want := ReconcileVersions(base, hasBase, versions, style)
		for _, perm := range permutations(versions) {
			got := ReconcileVersions(base, hasBase, perm, style)
			if got != want {
				failures++
				if failures <= 3 {
					t.Errorf("order changed the result (hasBase=%v)\nBASE: %q\nORDER A: %q\n -> %+v\nORDER B: %q\n -> %+v",
						hasBase, base, versions, want, perm, got)
				}
				break
			}
		}
	}
	if failures > 0 {
		t.Errorf("%d of %d cases depended on version order", failures, iterations)
	}
}
