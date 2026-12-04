package syncengine

import "testing"

func TestTrashBaseName(t *testing.T) {
	cases := []struct {
		relPath string
		want    string
	}{
		{"note.md", "note.md"},
		{"folder/sub/note.md", "note.md"},
		{"/folder/note.md", "note.md"},
		{"", ""},
		{"/", ""},
	}
	for _, tc := range cases {
		if got := TrashBaseName(tc.relPath); got != tc.want {
			t.Errorf("TrashBaseName(%q) = %q, want %q", tc.relPath, got, tc.want)
		}
	}
}

func TestMatchesTrashBase(t *testing.T) {
	cases := []struct {
		name       string
		candBase   string
		targetBase string
		want       bool
	}{
		{"exact match", "note.md", "note.md", true},
		{"collision 1", "note 1.md", "note.md", true},
		{"collision 12", "note 12.md", "note.md", true},
		{"non-numeric space suffix rejected", "note draft.md", "note.md", false},
		{"partial word suffix rejected", "note 1a.md", "note.md", false},
		{"zero suffix rejected", "note 0.md", "note.md", false},
		{"negative suffix rejected", "note -1.md", "note.md", false},
		{"plus sign suffix rejected", "note +1.md", "note.md", false},
		{"leading zero suffix rejected", "note 01.md", "note.md", false},
		{"wrong extension rejected", "note 1.txt", "note.md", false},
		{"empty suffix after space rejected", "note .md", "note.md", false},
		{"different stem rejected", "other 1.md", "note.md", false},
		{"extensionless exact", "README", "README", true},
		{"extensionless collision", "README 2", "README", true},
		{"extensionless non-numeric rejected", "README copy", "README", false},
		{"multi-dot filename collision", "archive.tar 3.gz", "archive.tar.gz", true},
		{"dotfile exact", ".env", ".env", true},
		{"dotfile collision", ".env 1", ".env", true},
		{"dotfile with extension collision", ".env 2.local", ".env.local", true},
		{"empty candidate rejected", "", "note.md", false},
		{"empty target rejected", "note.md", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MatchesTrashBase(tc.candBase, tc.targetBase); got != tc.want {
				t.Fatalf("MatchesTrashBase(%q, %q) = %v, want %v", tc.candBase, tc.targetBase, got, tc.want)
			}
		})
	}
}
