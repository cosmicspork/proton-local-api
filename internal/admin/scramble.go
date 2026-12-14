package admin

import (
	"fmt"
	"hash/fnv"
)

// Scrambled labels for the hover effect on buttons and links. The page has no
// JavaScript, so CSS steps a hidden twin of each label through these frames
// (see .scr in page.html). They are derived from the label alone, so the page
// renders the same every time.

// scrambleGlyphs never contains a letter, so every scrambled position visibly differs.
const scrambleGlyphs = `#%*!?/\[]{}=+_~^$@0123456789<>|;:`

// scrambleFrames is how many scrambled frames precede the real label.
const scrambleFrames = 3

type scrambled struct {
	Label  string
	Frames [scrambleFrames]string
}

// scramble returns the label and its frames. Frame k keeps the first k/n of
// the label and replaces the rest with glyphs; spaces stay put, so the text
// resolves left to right.
func scramble(label string) scrambled {
	r := []rune(label)
	out := scrambled{Label: label}

	for k := range scrambleFrames {
		keep := (len(r)*k + scrambleFrames/2) / scrambleFrames
		f := make([]rune, len(r))

		for i, c := range r {
			switch {
			case i < keep || c == ' ':
				f[i] = c
			default:
				f[i] = rune(scrambleGlyphs[glyphIndex(label, k, i)])
			}
		}

		out.Frames[k] = string(f)
	}

	return out
}

func glyphIndex(label string, frame, pos int) int {
	h := fnv.New32a()
	_, _ = fmt.Fprintf(h, "%s\x00%d\x00%d", label, frame, pos)

	return int(h.Sum32() % uint32(len(scrambleGlyphs)))
}
