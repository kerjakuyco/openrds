package main

// A small QR code encoder, enough for the otpauth:// link an authenticator app
// scans: byte mode, error correction level M, versions 1 to 10 (up to 213
// bytes). It follows ISO/IEC 18004, the way Project Nayuki's reference
// encoder lays it out; the console draws the modules as SVG.

import (
	"errors"
	"fmt"
	"strings"
)

// How a version splits its codewords at level M: error correction codewords
// per block, and groups of {blocks, data codewords per block}.
type qrBlocks struct {
	ecc    int
	groups [][2]int
}

func (b qrBlocks) data() int {
	n := 0
	for _, g := range b.groups {
		n += g[0] * g[1]
	}
	return n
}

var qrLevelM = [...]qrBlocks{
	1:  {10, [][2]int{{1, 16}}},
	2:  {16, [][2]int{{1, 28}}},
	3:  {26, [][2]int{{1, 44}}},
	4:  {18, [][2]int{{2, 32}}},
	5:  {24, [][2]int{{2, 43}}},
	6:  {16, [][2]int{{4, 27}}},
	7:  {18, [][2]int{{4, 31}}},
	8:  {22, [][2]int{{2, 38}, {2, 39}}},
	9:  {22, [][2]int{{3, 36}, {2, 37}}},
	10: {26, [][2]int{{4, 43}, {1, 44}}},
}

// The centres of alignment patterns, along each axis.
var qrAlignment = [...][]int{
	2: {6, 18}, 3: {6, 22}, 4: {6, 26}, 5: {6, 30}, 6: {6, 34},
	7: {6, 22, 38}, 8: {6, 24, 42}, 9: {6, 26, 46}, 10: {6, 28, 50},
}

type qrCode struct {
	version  int
	size     int
	mask     int
	modules  [][]bool // [y][x]; true is dark
	function [][]bool // finder, timing, alignment, format and version modules
}

// encodeQR makes the smallest code at level M that holds data.
func encodeQR(data []byte) (*qrCode, error) {
	version := 0
	for v := 1; v < len(qrLevelM); v++ {
		if 4+qrCountBits(v)+8*len(data) <= 8*qrLevelM[v].data() {
			version = v
			break
		}
	}
	if version == 0 {
		return nil, errors.New("too long for a QR code")
	}
	q := &qrCode{version: version, size: 17 + 4*version}
	q.modules = make([][]bool, q.size)
	q.function = make([][]bool, q.size)
	for y := range q.size {
		q.modules[y] = make([]bool, q.size)
		q.function[y] = make([]bool, q.size)
	}
	q.drawFunctions()
	q.drawCodewords(qrCodewords(version, data))

	// The mask with the lowest penalty: fewest long runs, boxes, finder
	// look-alikes and the most even balance of dark and light.
	best, lowest := 0, -1
	for mask := range 8 {
		q.applyMask(mask)
		q.drawFormat(mask)
		if p := q.penalty(); lowest < 0 || p < lowest {
			best, lowest = mask, p
		}
		q.applyMask(mask) // XOR again undoes it
	}
	q.mask = best
	q.applyMask(best)
	q.drawFormat(best)
	return q, nil
}

func qrCountBits(version int) int {
	if version < 10 {
		return 8
	}
	return 16
}

// The data in byte mode, padded, split into blocks with error correction,
// and interleaved.
func qrCodewords(version int, data []byte) []byte {
	spec := qrLevelM[version]
	capacity := 8 * spec.data()
	var bits []bool
	put := func(v, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, v>>i&1 == 1)
		}
	}
	put(0b0100, 4)
	put(len(data), qrCountBits(version))
	for _, c := range data {
		put(int(c), 8)
	}
	put(0, min(4, capacity-len(bits))) // terminator
	put(0, (8-len(bits)%8)%8)
	for pad := 0xEC; len(bits) < capacity; pad ^= 0xEC ^ 0x11 {
		put(pad, 8)
	}
	codewords := make([]byte, len(bits)/8)
	for i, b := range bits {
		if b {
			codewords[i/8] |= 0x80 >> (i % 8)
		}
	}

	var blocks, eccs [][]byte
	divisor := rsDivisor(spec.ecc)
	for k, g := 0, 0; g < len(spec.groups); g++ {
		for range spec.groups[g][0] {
			block := codewords[k : k+spec.groups[g][1]]
			k += spec.groups[g][1]
			blocks = append(blocks, block)
			eccs = append(eccs, rsRemainder(block, divisor))
		}
	}
	var out []byte
	for i := range len(blocks[len(blocks)-1]) { // the last group has the longest blocks
		for _, b := range blocks {
			if i < len(b) {
				out = append(out, b[i])
			}
		}
	}
	for i := range spec.ecc {
		for _, e := range eccs {
			out = append(out, e[i])
		}
	}
	return out
}

// ---------- Reed–Solomon over GF(256), modulo x⁸ + x⁴ + x³ + x² + 1

func gfMultiply(x, y byte) byte {
	z := 0
	for i := 7; i >= 0; i-- {
		z = z<<1 ^ (z>>7)*0x11D
		z ^= int(y>>i&1) * int(x)
	}
	return byte(z)
}

// The generator polynomial (x − α⁰)(x − α¹)…(x − α^(degree−1)), without its
// leading 1, highest power first.
func rsDivisor(degree int) []byte {
	result := make([]byte, degree)
	result[degree-1] = 1
	root := byte(1)
	for range degree {
		for j := range result {
			result[j] = gfMultiply(result[j], root)
			if j+1 < len(result) {
				result[j] ^= result[j+1]
			}
		}
		root = gfMultiply(root, 2)
	}
	return result
}

// The error correction codewords: the remainder of data × x^degree divided
// by the generator.
func rsRemainder(data, divisor []byte) []byte {
	result := make([]byte, len(divisor))
	for _, b := range data {
		factor := b ^ result[0]
		copy(result, result[1:])
		result[len(result)-1] = 0
		for i := range result {
			result[i] ^= gfMultiply(divisor[i], factor)
		}
	}
	return result
}

// ---------- layout

func (q *qrCode) set(x, y int, dark bool) {
	q.modules[y][x] = dark
	q.function[y][x] = true
}

func (q *qrCode) drawFunctions() {
	for i := range q.size { // timing patterns
		q.set(6, i, i%2 == 0)
		q.set(i, 6, i%2 == 0)
	}
	// Finder patterns with their light separators.
	for _, c := range [][2]int{{3, 3}, {q.size - 4, 3}, {3, q.size - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := c[0]+dx, c[1]+dy
				if x >= 0 && x < q.size && y >= 0 && y < q.size {
					d := max(abs(dx), abs(dy))
					q.set(x, y, d != 2 && d != 4)
				}
			}
		}
	}
	// Alignment patterns, except where the finders are.
	pos := qrAlignment[q.version]
	for i, cx := range pos {
		for j, cy := range pos {
			if i == 0 && j == 0 || i == 0 && j == len(pos)-1 || i == len(pos)-1 && j == 0 {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					q.set(cx+dx, cy+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	q.drawFormat(0) // reserves the format modules; the chosen mask's bits replace these
	if q.version >= 7 {
		bits := qrVersionBits(q.version)
		for i := range 18 {
			dark := bits>>i&1 == 1
			a, b := q.size-11+i%3, i/3
			q.set(a, b, dark)
			q.set(b, a, dark)
		}
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// The 15 format bits for level M and a mask: BCH(15,5), then XOR 0x5412.
func qrFormatBits(mask int) int {
	data := 0b00<<3 | mask // level M is 00
	rem := data
	for range 10 {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	return (data<<10 | rem) ^ 0x5412
}

// The 18 version bits from version 7 on: BCH(18,6).
func qrVersionBits(version int) int {
	rem := version
	for range 12 {
		rem = rem<<1 ^ (rem>>11)*0x1F25
	}
	return version<<12 | rem
}

func (q *qrCode) drawFormat(mask int) {
	bits := qrFormatBits(mask)
	bit := func(i int) bool { return bits>>i&1 == 1 }
	// Beside the top-left finder.
	for i := 0; i <= 5; i++ {
		q.set(8, i, bit(i))
	}
	q.set(8, 7, bit(6))
	q.set(8, 8, bit(7))
	q.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		q.set(14-i, 8, bit(i))
	}
	// The copy beside the other two finders.
	for i := range 8 {
		q.set(q.size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		q.set(8, q.size-15+i, bit(i))
	}
	q.set(8, q.size-8, true) // the dark module
}

// Data bits go up and down two-module columns from the bottom right,
// around the function patterns.
func (q *qrCode) drawCodewords(data []byte) {
	i := 0
	for right := q.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5 // skip the vertical timing pattern
		}
		for vert := range q.size {
			for j := range 2 {
				x := right - j
				y := vert
				if (right+1)&2 == 0 {
					y = q.size - 1 - vert // upward
				}
				if !q.function[y][x] && i < len(data)*8 {
					q.modules[y][x] = data[i>>3]>>(7-i&7)&1 == 1
					i++
				}
			}
		}
	}
}

func (q *qrCode) applyMask(mask int) {
	for y := range q.size {
		for x := range q.size {
			var invert bool
			switch mask {
			case 0:
				invert = (x+y)%2 == 0
			case 1:
				invert = y%2 == 0
			case 2:
				invert = x%3 == 0
			case 3:
				invert = (x+y)%3 == 0
			case 4:
				invert = (x/3+y/2)%2 == 0
			case 5:
				invert = x*y%2+x*y%3 == 0
			case 6:
				invert = (x*y%2+x*y%3)%2 == 0
			case 7:
				invert = ((x+y)%2+x*y%3)%2 == 0
			}
			if invert && !q.function[y][x] {
				q.modules[y][x] = !q.modules[y][x]
			}
		}
	}
}

// ---------- the mask penalty (ISO/IEC 18004 section 7.8.3)

const (
	penaltyRun    = 3  // N1, for a run of five, plus one per module longer
	penaltyBox    = 3  // N2, per 2×2 block of one colour
	penaltyFinder = 40 // N3, per pattern that looks like a finder
	penaltyTone   = 10 // N4, per 5% away from half dark
)

func (q *qrCode) penalty() int {
	result := 0
	line := func(at func(i int) bool) {
		color, run := false, 0
		var history [7]int
		for i := range q.size {
			if at(i) == color {
				run++
				if run == 5 {
					result += penaltyRun
				} else if run > 5 {
					result++
				}
				continue
			}
			q.pushRun(run, &history)
			if !color {
				result += q.finderLike(&history) * penaltyFinder
			}
			color, run = at(i), 1
		}
		if color { // end a dark run
			q.pushRun(run, &history)
			run = 0
		}
		q.pushRun(run+q.size, &history) // the light border after the line
		result += q.finderLike(&history) * penaltyFinder
	}
	for y := range q.size {
		line(func(x int) bool { return q.modules[y][x] })
	}
	for x := range q.size {
		line(func(y int) bool { return q.modules[y][x] })
	}
	for y := range q.size - 1 {
		for x := range q.size - 1 {
			c := q.modules[y][x]
			if c == q.modules[y][x+1] && c == q.modules[y+1][x] && c == q.modules[y+1][x+1] {
				result += penaltyBox
			}
		}
	}
	dark := 0
	for _, row := range q.modules {
		for _, c := range row {
			if c {
				dark++
			}
		}
	}
	total := q.size * q.size
	k := (abs(dark*20-total*10)+total-1)/total - 1
	return result + k*penaltyTone
}

func (q *qrCode) pushRun(run int, history *[7]int) {
	if history[0] == 0 {
		run += q.size // the light border before the line
	}
	copy(history[1:], history[:6])
	history[0] = run
}

// 1:1:3:1:1 dark and light runs with four light modules on one side. Called
// right after a light run ends.
func (q *qrCode) finderLike(h *[7]int) int {
	n := h[1]
	core := n > 0 && h[2] == n && h[3] == n*3 && h[4] == n && h[5] == n
	count := 0
	if core && h[0] >= n*4 && h[6] >= n {
		count++
	}
	if core && h[6] >= n*4 && h[0] >= n {
		count++
	}
	return count
}

// ---------- output

// The dark modules as an SVG path in module units, one rectangle per run.
func (q *qrCode) path() string {
	var b strings.Builder
	for y, row := range q.modules {
		for x := 0; x < q.size; {
			if !row[x] {
				x++
				continue
			}
			start := x
			for x < q.size && row[x] {
				x++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", start, y, x-start, x-start)
		}
	}
	return b.String()
}

// What the console draws: the size in modules and the dark modules.
type qrImage struct {
	Size int    `json:"size"`
	Path string `json:"path"`
}

func qrFor(text string) (qrImage, error) {
	q, err := encodeQR([]byte(text))
	if err != nil {
		return qrImage{}, err
	}
	return qrImage{Size: q.size, Path: q.path()}, nil
}
