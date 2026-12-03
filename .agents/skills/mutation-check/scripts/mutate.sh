#!/usr/bin/env bash
# mutate.sh: break a fix on purpose, run its tests, restore the file.
#
# Usage:
#   mutate.sh LABEL FILE OLD NEW -- TEST_COMMAND...
#
# OLD must occur exactly once in FILE; it is replaced by NEW (either may be
# @path to read the text from a file, for multi-line snippets). The file is
# always restored, even on Ctrl-C or error.
#
# Prints one line:
#   LABEL: CAUGHT    (failing tests listed)  the tests detect the mutation
#   LABEL: SURVIVED                          tests pass with the fix broken
#   LABEL: INVALID   (reason)                pattern missing, or the mutation
#                                            doesn't compile: rewrite it
# Exit status: 0 for CAUGHT, 1 for SURVIVED, 2 for INVALID.
set -uo pipefail

if [[ $# -lt 6 || $5 != "--" ]]; then
	echo "usage: $0 LABEL FILE OLD NEW -- TEST_COMMAND..." >&2
	exit 2
fi
label=$1 file=$2 old=$3 new=$4
shift 5

backup=$(mktemp "${TMPDIR:-/tmp}/mutate.XXXXXX")
cp -p -- "$file" "$backup"
restore() { cp -p -- "$backup" "$file" && rm -f -- "$backup"; }
trap restore EXIT INT TERM

if ! python3 -I - "$file" "$old" "$new" <<'PY'
import pathlib, sys
path, old, new = sys.argv[1:4]
def text(arg):
    return pathlib.Path(arg[1:]).read_text() if arg.startswith("@") else arg
old, new = text(old), text(new)
p = pathlib.Path(path)
s = p.read_text()
n = s.count(old)
if n != 1:
    sys.exit(f"pattern found {n} times, want exactly 1")
p.write_text(s.replace(old, new, 1))
PY
then
	echo "$label: INVALID (pattern)"
	exit 2
fi

out=$("$@" 2>&1)
status=$?

if [[ $status -eq 0 ]]; then
	echo "$label: SURVIVED"
	exit 1
fi
# Compile and transform errors mean the mutation itself is broken, not caught.
if grep -qE '\[build failed\]|\[setup failed\]|^# [a-z0-9_./-]+$|vet: |Transform failed|SyntaxError|error TS[0-9]+' <<<"$out"; then
	echo "$label: INVALID (does not compile)"
	grep -m3 -E 'vet: |\.go:[0-9]+:[0-9]+|Transform failed|SyntaxError|error TS[0-9]+' <<<"$out" | sed 's/^/    /'
	exit 2
fi
failed=$(grep -E '^(--- FAIL|    --- FAIL)|^ *(×|FAIL) ' <<<"$out" | sed -E 's/ \([0-9.]+m?s\)$//; s/^ +//' | sort -u | head -8 | tr '\n' ';')
echo "$label: CAUGHT ${failed:+($failed)}"
exit 0
