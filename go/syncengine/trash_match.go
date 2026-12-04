package syncengine

import (
	"path"
	"strconv"
	"strings"
)

// TrashBaseName returns the flat filename Obsidian uses inside .trash/ for a
// vault-relative path, or "" if relPath is empty.
func TrashBaseName(relPath string) string {
	p := normalizeRelPath(relPath)
	if p == "" {
		return ""
	}
	return path.Base(p)
}

// splitTrashStemExt splits a filename into stem and extension, treating
// extensionless dotfiles (e.g. ".env") as having no extension.
func splitTrashStemExt(base string) (stem, ext string) {
	ext = path.Ext(base)
	if len(ext) == len(base) {
		ext = ""
	}
	return strings.TrimSuffix(base, ext), ext
}

// MatchesTrashBase reports whether candBase (a filename inside Obsidian's flat
// .trash/ folder) matches targetBase either exactly or with Obsidian's positive
// integer collision suffix (" 1", " 2", ... before the extension).
func MatchesTrashBase(candBase, targetBase string) bool {
	if candBase == "" || targetBase == "" {
		return false
	}
	if candBase == targetBase {
		return true
	}
	stem, ext := splitTrashStemExt(targetBase)
	mid, ok := strings.CutPrefix(candBase, stem+" ")
	if !ok {
		return false
	}
	mid, ok = strings.CutSuffix(mid, ext)
	if !ok {
		return false
	}
	n, err := strconv.Atoi(mid)
	return err == nil && n > 0 && strconv.Itoa(n) == mid
}
