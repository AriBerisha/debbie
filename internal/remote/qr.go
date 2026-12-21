package remote

import "strings"

// QR returns a byte-mode, level L QR code in half-height terminal cells,
// with a four-module quiet zone. These versions cover the pairing and
// otpauth URIs and have equal-size Reed-Solomon blocks. An unusually long
// public origin can still be copied if it doesn't fit.
func QR(text string) []string {
	for _, spec := range []qrSpec{{4, 80, 1, 20}, {5, 108, 1, 26}, {6, 136, 2, 18}, {9, 232, 2, 30}} {
		if len(text) <= spec.data-2 {
			return spec.render(spec.encode(text))
		}
	}
	return nil
}

type qrSpec struct {
	version, data, blocks, parity int
}

// In GF(256), x^8 = x^4 + x^3 + x^2 + 1.
func qrMul(x, y byte) byte {
	var z byte
	for y != 0 {
		if y&1 != 0 {
			z ^= x
		}
		y >>= 1
		if x&128 != 0 {
			x = (x << 1) ^ 0x1d
		} else {
			x <<= 1
		}
	}
	return z
}

func (q qrSpec) encode(text string) []byte {
	// Mode 0100, eight-bit length, data and a four-bit terminator.
	data := []byte{0x40 | byte(len(text)>>4), byte(len(text) << 4)}
	for _, b := range []byte(text) {
		data[len(data)-1] |= b >> 4
		data = append(data, b<<4)
	}
	for pad := byte(0xec); len(data) < q.data; pad ^= 0xec ^ 0x11 {
		data = append(data, pad)
	}
	// Multiply out (x + 1)(x + 2)(x + 4)..., highest power first.
	gen := []byte{1}
	alpha := byte(1)
	for range q.parity {
		gen = append(gen, 0)
		for i := len(gen) - 1; i > 0; i-- {
			gen[i] ^= qrMul(gen[i-1], alpha)
		}
		alpha = qrMul(alpha, 2)
	}
	size := q.data / q.blocks
	words := make([]byte, (size+q.parity)*q.blocks)
	for block := range q.blocks {
		rem := make([]byte, q.parity)
		for i, b := range data[block*size : (block+1)*size] {
			words[i*q.blocks+block] = b
			lead := b ^ rem[0]
			copy(rem, rem[1:])
			rem[len(rem)-1] = 0
			for j := range rem {
				rem[j] ^= qrMul(lead, gen[j+1])
			}
		}
		for j, b := range rem {
			words[q.data+j*q.blocks+block] = b
		}
	}
	return words
}

func (q qrSpec) render(words []byte) []string {
	n := 17 + 4*q.version
	dark, reserved := make([]bool, n*n), make([]bool, n*n)
	set := func(x, y int, b bool) {
		if x >= 0 && x < n && y >= 0 && y < n {
			dark[y*n+x], reserved[y*n+x] = b, true
		}
	}
	for i := range n {
		set(i, 6, i%2 == 0)
		set(6, i, i%2 == 0)
	}
	target := func(cx, cy, r int) {
		for y := -r; y <= r; y++ {
			for x := -r; x <= r; x++ {
				d := max(x, -x, y, -y)
				set(cx+x, cy+y, d == r-1 && r == 4 || d <= 1 && r == 4 || r == 2 && d != 1)
			}
		}
	}
	target(3, 3, 4)
	target(n-4, 3, 4)
	target(3, n-4, 4)
	target(n-7, n-7, 2)
	if q.version == 9 {
		for _, i := range []int{6, 26, 46} {
			target(26, i, 2)
			target(i, 26, 2)
		}
		// Version 9 and its BCH check bits, repeated in both corners.
		for i := range 18 {
			b := 0x09a99>>i&1 != 0
			set(n-11+i%3, i/3, b)
			set(i/3, n-11+i%3, b)
		}
	}
	// Format bits for level L, mask 0 (alternating modules).
	for i := range 15 {
		b := 0x77c4>>i&1 != 0
		switch {
		case i < 6:
			set(8, i, b)
		case i < 8:
			set(8, i+1, b)
		case i == 8:
			set(7, 8, b)
		default:
			set(14-i, 8, b)
		}
		if i < 8 {
			set(n-1-i, 8, b)
		} else {
			set(8, n-15+i, b)
		}
	}
	set(8, n-8, true)

	bit, up := 0, true
	for right := n - 1; right > 0; right -= 2 {
		if right == 6 {
			right--
		}
		for row := range n {
			y := row
			if up {
				y = n - 1 - row
			}
			for x := right; x >= right-1; x-- {
				if reserved[y*n+x] {
					continue
				}
				b := bit < len(words)*8 && words[bit/8]>>(7-bit%8)&1 != 0
				dark[y*n+x] = b != ((x+y)%2 == 0)
				bit++
			}
		}
		up = !up
	}
	module := func(x, y int) int {
		if x >= 0 && x < n && y >= 0 && y < n && dark[y*n+x] {
			return 1
		}
		return 0
	}
	var rows []string
	for y := -4; y < n+4; y += 2 {
		var s strings.Builder
		for x := -4; x < n+4; x++ {
			s.WriteRune([4]rune{' ', '▀', '▄', '█'}[module(x, y)+2*module(x, y+1)])
		}
		rows = append(rows, s.String())
	}
	return rows
}
