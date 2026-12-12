package main

import (
	"math/bits"
	"time"
)

// A frame is a 4-byte header, then one block of packet data. Header: byte 0 tags the packet; then 12 bits give the
// packet's block count n and 12 bits the frame's id. Frames 0 to n-1 carry blocks 0 to n-1 as they are. A frame with
// id n or more is a repair frame: the XOR of the blocks its row picks. Any n frames that are independent rebuild the
// packet, so the app can miss any frames and still read it. Transport.lua builds the same frames and rows.
const (
	headerBytes   = 4
	blockBytes    = frameBytes - headerBytes
	rowModulus    = 2147483647 // the MINSTD generator: Lua's doubles hold its products exactly
	rowMultiplier = 48271
	// From a start below rowModulus/rowMultiplier the first products wouldn't wrap, and their high bits would be 0.
	rowStart = 1 << 30
	// A top-up follows the payload the addon loads 2 s after a message's frames, and a tag comes back only after 255
	// other packets of 10 frames or more (over 100 s). A packet with no frame for this long is over.
	packetIdle = 10 * time.Second
)

type block [blockBytes]byte

// repairRow sets bit i when repair frame id includes block i. A packet's rows are consecutive runs of one generator
// stream, 16 bits a step: frame n takes the first steps, frame n+1 the next ones. The addon walks the stream in order;
// the app jumps to a frame's run. Rows seeded apart by id would be related and stop adding rank.
func repairRow(id, n int) []uint64 {
	row := make([]uint64, (n+63)/64)
	x := int64(rowStart)
	for base, skip := int64(rowMultiplier), (id-n)*((n+15)/16); skip > 0; skip >>= 1 {
		if skip&1 == 1 {
			x = x * base % rowModulus
		}
		base = base * base % rowModulus
	}
	for i := 0; i < n; i += 16 {
		x = x * rowMultiplier % rowModulus
		v := uint64(x >> 15)
		if i+16 > n {
			v &= 1<<(n-i) - 1
		}
		row[i/64] |= v << (i % 64)
	}
	return row
}

type pivot struct {
	row  []uint64 // nil for a block received as it is
	data block
}

// fountain rebuilds one packet by Gaussian elimination over GF(2): each frame becomes the pivot of the lowest block it
// still includes, and once there are n pivots, back-substitution leaves each one holding its block.
type fountain struct {
	n, rank, direct int
	tag             byte
	last            time.Time
	done            bool
	ids             map[int]bool
	pivots          []*pivot
}

func newFountain(n int) *fountain {
	return &fountain{n: n, ids: map[int]bool{}, pivots: make([]*pivot, n)}
}

// add takes one frame and returns the packet's data once every block is known.
func (f *fountain) add(id int, data block) []byte {
	if f.done || f.ids[id] {
		return nil
	}
	f.ids[id] = true
	if id < f.n {
		f.direct++
		row := make([]uint64, (f.n+63)/64)
		row[id/64] = 1 << (id % 64)
		f.reduce(row, data)
	} else {
		f.reduce(repairRow(id, f.n), data)
	}
	if f.rank < f.n {
		return nil
	}
	f.done = true
	out := make([]byte, f.n*blockBytes)
	for c := f.n - 1; c >= 0; c-- {
		p := f.pivots[c]
		if p.row != nil {
			for i := next(p.row, c+1); i >= 0; i = next(p.row, i+1) {
				xorBlock(&p.data, &f.pivots[i].data)
			}
			p.row = nil
		}
		copy(out[c*blockBytes:], p.data[:])
	}
	return out
}

// belongs reports whether a frame fits the rebuilt packet. One that doesn't is a new packet with the same tag and
// size, as after a Reload UI.
func (f *fountain) belongs(id int, data block) bool {
	var want block
	if id < f.n {
		want = f.pivots[id].data
	} else {
		row := repairRow(id, f.n)
		for i := next(row, 0); i >= 0; i = next(row, i+1) {
			xorBlock(&want, &f.pivots[i].data)
		}
	}
	return want == data
}

// reduce clears the row's bits that have pivots, lowest first, and makes the rest a pivot. A pivot's row has no bit
// below its own column, so clearing one bit never sets a lower one.
func (f *fountain) reduce(row []uint64, data block) {
	for c := next(row, 0); c >= 0; c = next(row, c) {
		p := f.pivots[c]
		if p == nil {
			if collapsed(row, c) {
				row = nil
			}
			f.pivots[c] = &pivot{row: row, data: data}
			f.rank++
			return
		}
		xorBlock(&data, &p.data)
		if p.row == nil {
			row[c/64] &^= 1 << (c % 64)
		} else {
			xorRow(row, p.row)
		}
	}
}

func collapsed(row []uint64, c int) bool {
	for w, word := range row {
		if w == c/64 {
			word &^= 1 << (c % 64)
		}
		if word != 0 {
			return false
		}
	}
	return true
}

// next returns the row's lowest set bit at or after column from, or -1.
func next(row []uint64, from int) int {
	for w := from / 64; w < len(row); w++ {
		word := row[w]
		if w == from/64 {
			word &^= 1<<(from%64) - 1
		}
		if word != 0 {
			return w*64 + bits.TrailingZeros64(word)
		}
	}
	return -1
}

func xorRow(dst, src []uint64) {
	for i := range dst {
		dst[i] ^= src[i]
	}
}

func xorBlock(dst, src *block) {
	for i := range dst {
		dst[i] ^= src[i]
	}
}
