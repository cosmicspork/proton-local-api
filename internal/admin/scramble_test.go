package admin

import (
	"strings"
	"testing"
)

func TestScramble(t *testing.T) {
	labels := []string{"Log in", "Continue", "Cancel", "Unseal", "Seal", "Wipe cache", "Revoke session", "Open Proton's verification page", "x", ""}

	for _, label := range labels {
		s := scramble(label)
		if s.Label != label {
			t.Fatalf("label %q came back as %q", label, s.Label)
		}

		want := []rune(label)
		prevKeep := -1

		for k, f := range s.Frames {
			got := []rune(f)
			if len(got) != len(want) {
				t.Fatalf("%q frame %d: %d runes, want %d", label, k, len(got), len(want))
			}

			// keep is the resolved prefix: everything before it matches the label.
			keep := 0
			for keep < len(got) && got[keep] == want[keep] {
				keep++
			}

			for i, c := range got {
				switch {
				case want[i] == ' ':
					if c != ' ' {
						t.Errorf("%q frame %d: space at %d became %q", label, k, i, c)
					}
				case i >= keep && c == want[i]:
					t.Errorf("%q frame %d: %q at %d resolved out of order", label, k, c, i)
				case i >= keep && !strings.ContainsRune(scrambleGlyphs, c):
					t.Errorf("%q frame %d: %q at %d is not a scramble glyph", label, k, c, i)
				}
			}

			if keep < prevKeep {
				t.Errorf("%q frame %d resolves %d runes, fewer than the frame before (%d)", label, k, keep, prevKeep)
			}

			prevKeep = keep
		}

		if len(want) > 3 && prevKeep >= len(want) {
			t.Errorf("%q: last frame is already the label, so nothing scrambles", label)
		}

		if scramble(label) != s {
			t.Errorf("%q: scramble is not deterministic", label)
		}
	}
}
