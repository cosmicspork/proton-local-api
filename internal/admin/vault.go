package admin

import (
	"html/template"
	"slices"
	"strconv"
	"strings"
)

// The vault at the top of the page: a pixel padlock and the state spelled in
// 5x7 block letters, drawn as inline SVG (the CSP allows no images or fonts).
// Every view's markup is built once from the constant pixel maps below.

// font holds the 5x7 glyphs the state words need.
var font = map[rune][7]string{
	'A': {".###.", "#...#", "#...#", "#####", "#...#", "#...#", "#...#"},
	'D': {"####.", "#...#", "#...#", "#...#", "#...#", "#...#", "####."},
	'E': {"#####", "#....", "#....", "####.", "#....", "#....", "#####"},
	'F': {"#####", "#....", "#....", "####.", "#....", "#....", "#...."},
	'G': {".###.", "#...#", "#....", "#.###", "#...#", "#...#", ".###."},
	'I': {".###.", "..#..", "..#..", "..#..", "..#..", "..#..", ".###."},
	'L': {"#....", "#....", "#....", "#....", "#....", "#....", "#####"},
	'N': {"#...#", "##..#", "#.#.#", "#..##", "#...#", "#...#", "#...#"},
	'O': {".###.", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."},
	'R': {"####.", "#...#", "#...#", "####.", "#.#..", "#..#.", "#...#"},
	'S': {".####", "#....", "#....", ".###.", "....#", "....#", "####."},
	'T': {"#####", "..#..", "..#..", "..#..", "..#..", "..#..", "..#.."},
	'U': {"#...#", "#...#", "#...#", "#...#", "#...#", "#...#", ".###."},
	'V': {"#...#", "#...#", "#...#", "#...#", "#...#", ".#.#.", "..#.."},
	'Y': {"#...#", "#...#", ".#.#.", "..#..", "..#..", "..#..", "..#.."},
	'2': {".###.", "#...#", "....#", "...#.", "..#..", ".#...", "#####"},
	' ': {".....", ".....", ".....", ".....", ".....", ".....", "....."},
}

// shackle is drawn open: lifted two rows, with a long left leg. Moved down two
// rows (CSS) it is the closed shackle, the long leg hidden in the body. Closed
// finishes use only the first five rows, so the leg's outline stays out of the body.
var shackle = []string{
	"...#####...",
	"..##...##..",
	"..#.....#..",
	"..#.....#..",
	"..#.....#..",
	"..#........",
	"..#........",
}

var lockBody = []string{
	"###########",
	"###########",
	"####...####",
	"####...####",
	"#####.#####",
	"#####.#####",
	"###########",
	"###########",
}

var keyhole = []cell{{4, 9}, {5, 9}, {6, 9}, {4, 10}, {5, 10}, {6, 10}, {5, 11}, {5, 12}}

type cell struct{ x, y int }

type finish int

const (
	finishGhost   finish = iota // logged out: outline only
	finishPending               // verifying or 2FA: half-filled, single line
	finishSealed                // dithered plate with a double-line rim
	finishOpen                  // unsealed: solid blocks with a dithered shadow
)

type vaultArt struct {
	Lock template.HTML
	Text template.HTML
}

var views = map[string]struct {
	word   string
	finish finish
}{
	"logged_out":   {"LOGGED OUT", finishGhost},
	"verify":       {"VERIFY", finishPending},
	"awaiting_2fa": {"2FA", finishPending},
	"sealed":       {"SEALED", finishSealed},
	"unsealed":     {"UNSEALED", finishOpen},
}

var vaults = func() map[string]vaultArt {
	m := make(map[string]vaultArt, len(views))
	for name, v := range views {
		m[name] = vaultArt{Lock: lockSVG(v.finish), Text: wordSVG(v.word, v.finish)}
	}

	return m
}()

// vaultFor returns the vault art for a view, falling back to the logged-out one.
func vaultFor(view string) vaultArt {
	if a, ok := vaults[view]; ok {
		return a
	}

	return vaults["logged_out"]
}

func cells(rows []string, dx, dy int) map[cell]bool {
	m := map[cell]bool{}

	for y, r := range rows {
		for x, c := range r {
			if c == '#' {
				m[cell{x + dx, y + dy}] = true
			}
		}
	}

	return m
}

func union(sets ...map[cell]bool) map[cell]bool {
	m := map[cell]bool{}

	for _, s := range sets {
		for c := range s {
			m[c] = true
		}
	}

	return m
}

func sorted(px map[cell]bool) []cell {
	out := make([]cell, 0, len(px))
	for c := range px {
		out = append(out, c)
	}

	slices.SortFunc(out, func(a, b cell) int {
		if a.y != b.y {
			return a.y - b.y
		}

		return a.x - b.x
	})

	return out
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// fillPath is one square per pixel, inset on every side and shifted by d.
func fillPath(px map[cell]bool, inset, d float64) string {
	var b strings.Builder

	s := num(1 - 2*inset)
	for _, c := range sorted(px) {
		b.WriteString("M" + num(float64(c.x)+inset+d) + " " + num(float64(c.y)+inset+d))
		b.WriteString("h" + s + "v" + s + "h-" + s + "z")
	}

	return b.String()
}

// contourPath outlines a pixel set: one segment per edge that borders an empty cell.
func contourPath(px map[cell]bool) string {
	var b strings.Builder

	for _, c := range sorted(px) {
		x, y := strconv.Itoa(c.x), strconv.Itoa(c.y)
		if !px[cell{c.x, c.y - 1}] {
			b.WriteString("M" + x + " " + y + "h1")
		}

		if !px[cell{c.x, c.y + 1}] {
			b.WriteString("M" + x + " " + strconv.Itoa(c.y+1) + "h1")
		}

		if !px[cell{c.x - 1, c.y}] {
			b.WriteString("M" + x + " " + y + "v1")
		}

		if !px[cell{c.x + 1, c.y}] {
			b.WriteString("M" + strconv.Itoa(c.x+1) + " " + y + "v1")
		}
	}

	return b.String()
}

// dither is a 2x2 checker in currentColor.
func dither(id string) string {
	return `<defs><pattern id="` + id + `" width=".25" height=".25" patternUnits="userSpaceOnUse">` +
		`<rect width=".125" height=".125" fill="currentColor"/>` +
		`<rect x=".125" y=".125" width=".125" height=".125" fill="currentColor"/></pattern></defs>`
}

func plate(px map[cell]bool, f finish, id string) string {
	d, c := fillPath(px, 0, 0), contourPath(px)

	switch f {
	case finishPending:
		return `<path class="df" fill="url(#` + id + `)" d="` + d + `"/><path class="ln" d="` + c + `"/>`
	case finishSealed:
		// The double line is the contour stroked wide in the ink colour, then
		// narrow in the background colour on top.
		return `<path class="df" fill="url(#` + id + `)" d="` + d + `"/>` +
			`<path class="ln2" d="` + c + `"/><path class="ln2-gap" d="` + c + `"/>`
	default:
		return `<path class="ln" d="` + c + `"/>`
	}
}

func shadow(px map[cell]bool, id string) string {
	return `<path class="sh" fill="url(#` + id + `)" d="` + fillPath(px, 0, .5) + `"/>`
}

func wordSVG(word string, f finish) template.HTML {
	const id = "dith-word"

	var letters []map[cell]bool
	for i, r := range []rune(word) {
		g := font[r]
		letters = append(letters, cells(g[:], i*6, 0))
	}

	all := union(letters...)
	cols := float64(len(letters)*6-1) + 1.5

	var b strings.Builder
	b.WriteString(`<svg class="word" style="--cols:` + num(cols) + `" viewBox="-.5 -.5 ` + num(cols) +
		` 8.5" aria-hidden="true" focusable="false" shape-rendering="crispEdges">` + dither(id))

	if f == finishOpen {
		b.WriteString(shadow(all, id))
		b.WriteString(plate(all, finishGhost, id))

		for i, l := range letters {
			if len(l) > 0 {
				b.WriteString(`<path class="lit" style="--i:` + strconv.Itoa(i) + `" d="` + fillPath(l, 0, 0) + `"/>`)
			}
		}
	} else {
		b.WriteString(plate(all, f, id))
	}

	b.WriteString(`</svg>`)

	//nolint:gosec // G203: built only from the constant pixel maps above, never from input.
	return template.HTML(b.String())
}

func lockSVG(f finish) template.HTML {
	const id = "dith-lock"

	body := cells(lockBody, 0, 7)

	var b strings.Builder
	b.WriteString(`<svg class="lock" viewBox="-.5 -.5 12.5 16.5" aria-hidden="true" focusable="false" shape-rendering="crispEdges">` + dither(id))

	if f == finishOpen {
		sh := cells(shackle, 0, 0)
		b.WriteString(shadow(union(body, sh), id))
		b.WriteString(`<g class="shackle open"><path class="lit-lock" d="` + fillPath(sh, 0, 0) + `"/></g>`)
		b.WriteString(`<path class="lit-lock" d="` + fillPath(body, 0, 0) + `"/>`)
	} else {
		sh := cells(shackle[:5], 0, 0)
		b.WriteString(`<g class="shackle closed">` + plate(sh, f, id) + `</g>`)
		b.WriteString(plate(body, f, id))

		kh := map[cell]bool{}
		for _, c := range keyhole {
			kh[c] = true
		}

		// Blinks while a login step is pending; on a sealed vault it lights
		// while the mailbox password field has focus.
		b.WriteString(`<path class="keyhole" d="` + fillPath(kh, .0625, 0) + `"/>`)
	}

	b.WriteString(`</svg>`)

	//nolint:gosec // G203: built only from the constant pixel maps above, never from input.
	return template.HTML(b.String())
}

// brandMark is the small closed padlock in the header.
var brandMark = func() template.HTML {
	px := union(cells(lockBody, 0, 5), cells(shackle[:5], 0, 0))

	//nolint:gosec // G203: built only from the constant pixel maps above, never from input.
	return template.HTML(`<svg class="mark" viewBox="0 0 11 13" aria-hidden="true" focusable="false" shape-rendering="crispEdges"><path d="` +
		fillPath(px, 0, 0) + `"/></svg>`)
}()
