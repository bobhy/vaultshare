---
name: mutation-check
description: >-
  Prove that new or changed tests actually guard a fix: revert or break the fix on purpose (a
  "mutation"), run its tests, confirm they fail, and restore the file. Use after writing a bug
  fix or feature with tests, before reporting it done, and when asked to "mutation-check" or
  to confirm a test would catch a regression. Works for Go tests and Vitest.
---

# Mutation check

A test that passes with the fix removed guards nothing. For each fix, break it in the smallest
way that undoes its effect, run only the tests meant to cover it, and confirm they fail.

## Script

`scripts/mutate.sh LABEL FILE OLD NEW -- TEST_COMMAND...` replaces `OLD` (must occur exactly
once) with `NEW` in `FILE`, runs the command, always restores the file, and prints one line:

| Result | Meaning | Action |
| :--- | :--- | :--- |
| `CAUGHT (...)` | tests fail; failing tests listed | good |
| `SURVIVED` | tests pass with the fix broken | add or sharpen a test, re-check |
| `INVALID (pattern)` | `OLD` not found exactly once | widen or correct the snippet |
| `INVALID (does not compile)` | the mutation broke the build | rewrite it to compile |

`OLD` / `NEW` may be `@path` to read a multi-line snippet from a file (keep such files in the
agent's scratch directory, not the repo). Run from the repo root. Examples (bash):

```sh
S=.agents/skills/mutation-check/scripts/mutate.sh
$S "poll order" go/syncengine/coordinator.go \
  'flushWaits := c.sys.pollDue && len(c.pollWaiters) > 0' 'flushWaits := false' \
  -- go test ./go/syncengine -run 'TestFlushPoll' -count=1 -v
$S "paused notice" src/ui/flush-pending.ts '	if (status.paused) {' '	if (false as boolean) {' \
  -- npx vitest run src/ui/flush-pending.test.ts
```

## Writing good mutations

- **Undo the behavior, keep it compiling.** Prefer changing a value or condition
  (`x := cond` → `x := false`, `add(t.Path)` → `add(p)` with the loop variable still bound) over
  deleting lines that leave unused variables or imports: Go rejects those, which shows up as
  `INVALID`, not as a caught mutation.
- **TypeScript constant conditions**: write `false as boolean`, or the linter/type checker may
  flag unreachable code.
- **One mutation per fix**, and one per distinct branch when a fix has several (e.g. each
  notice of a multi-outcome function).
- **Narrow test runs** (`-run`, a single test file) keep each check to seconds; use `-count=1`
  for Go so results aren't cached.
- Run mutations **sequentially**: each edits the working tree. After a batch, confirm
  `git diff --stat` shows only your intended changes.

## Reporting

List each mutation with its result (e.g. in the plan's notes: "each fix mutation-checked").
A `SURVIVED` result is a finding: fix the test, or explain why the code path can't be tested.
