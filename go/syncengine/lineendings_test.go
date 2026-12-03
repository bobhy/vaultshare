package syncengine

import (
	"strings"
	"testing"
)

// TestCRLFOnDiskSettles covers P5.9 as decided (2026-12-02): the engine doesn't
// normalize line endings, and a CRLF file on disk must still never cause
// endless sync cycles. A merge always gives LF and treats versions differing
// only in line endings as one, so every scenario ends at a fixed point; Settle
// fails the test if the devices don't. Plain copies keep their bytes (the
// accepted gap: CRLF stays CRLF until a merge or an Obsidian edit).
func TestCRLFOnDiskSettles(t *testing.T) {
	cases := []struct {
		name   string
		act    func(h *harness, a, b *device)
		want   string // the content every device and Drive end with
		wantCR bool   // whether that content keeps CR line breaks
	}{
		{
			name: "concurrent edits, one side CRLF",
			act: func(h *harness, a, b *device) {
				h.Edit(a, "n.md", "1\n2\n3\n4\n5\n")
				h.Settle()
				h.Offline(a)
				h.Edit(a, "n.md", "1-A\r\n2\r\n3\r\n4\r\n5\r\n")
				h.Edit(b, "n.md", "1\n2\n3\n4\n5-B\n")
				h.Settle()
				h.Online(a)
			},
			want: "1-A\n2\n3\n4\n5-B\n",
		},
		{
			name: "same text created on both, CRLF and LF",
			act: func(h *harness, a, b *device) {
				h.Offline(a)
				h.Edit(a, "n.md", "same\r\ntext\r\n")
				h.Edit(b, "n.md", "same\ntext\n")
				h.Settle()
				h.Online(a)
			},
			want: "same\ntext\n",
		},
		{
			name: "CRLF edit over a synced LF note",
			act: func(h *harness, a, b *device) {
				h.Edit(b, "n.md", "one\n")
				h.Settle()
				h.Edit(a, "n.md", "one\r\ntwo\r\n")
			},
			want: "one\r\ntwo\r\n", wantCR: true,
		},
		{
			name: "CRLF note copied as is",
			act: func(h *harness, a, b *device) {
				h.Edit(a, "n.md", "x\r\ny\r\n")
			},
			want: "x\r\ny\r\n", wantCR: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			tc.act(h, a, b)
			h.Settle() // fails the test if the devices keep changing
			for _, dev := range []*device{a, b} {
				got, _ := dev.vault.GetText("n.md")
				if got != tc.want {
					t.Fatalf("%s holds %q, want %q", dev.name, got, tc.want)
				}
				if strings.Contains(got, "\r") != tc.wantCR {
					t.Fatalf("%s: CR line breaks = %v, want %v", dev.name, !tc.wantCR, tc.wantCR)
				}
			}
			h.assertAgree()
		})
	}
}
