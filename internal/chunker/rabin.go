package chunker

import "math/bits"

// Rabin fingerprint parameters, ported from Seafile's common/cdc/rabin-checksum.c
// so that block boundaries match the official client byte for byte.
const (
	rabinPoly = 0xbfe6b8a5bf378d83
	msb64     = 1 << 63

	// BlockSize is the target (average) block size: the break condition keeps
	// only the low log2(BlockSize) bits of the fingerprint.
	BlockSize = 1 << 20
	// BlockMinSize is the minimum block size.
	BlockMinSize = 256 << 10
	// BlockMaxSize is the maximum block size; a block is force-cut here.
	BlockMaxSize = 4 << 20
	// WindowSize is the rolling window length in bytes.
	WindowSize = 48
	// breakValue is compared against the low bits of the fingerprint.
	breakValue = 0x0013

	blockMask = BlockSize - 1
)

// Rabin is the rolling fingerprint used by Seafile's content-defined chunking.
type Rabin struct {
	t     [256]uint64
	u     [256]uint64
	shift uint
}

var defaultRabin = newRabin()

func newRabin() *Rabin {
	r := &Rabin{}
	r.calcT(rabinPoly)
	r.calcU(WindowSize, rabinPoly)
	return r
}

func fls64(v uint64) int { return bits.Len64(v) }

func polymod(nh, nl, d uint64) uint64 {
	k := fls64(d) - 1
	d <<= uint(63 - k)

	if nh != 0 {
		if nh&msb64 != 0 {
			nh ^= d
		}
		for i := 62; i >= 0; i-- {
			if nh&(1<<uint(i)) != 0 {
				nh ^= d >> uint(63-i)
				nl ^= d << uint(i+1)
			}
		}
	}
	for i := 63; i >= k; i-- {
		if nl&(1<<uint(i)) != 0 {
			nl ^= d >> uint(63-i)
		}
	}
	return nl
}

func polymult(x, y uint64) (ph, pl uint64) {
	if x&1 != 0 {
		pl = y
	}
	for i := 1; i < 64; i++ {
		if x&(1<<uint(i)) != 0 {
			ph ^= y >> uint(64-i)
			pl ^= y << uint(i)
		}
	}
	return ph, pl
}

func polymmult(x, y, d uint64) uint64 {
	ph, pl := polymult(x, y)
	return polymod(ph, pl, d)
}

func (r *Rabin) calcT(poly uint64) {
	xshift := fls64(poly) - 1
	r.shift = uint(xshift - 8)
	t1 := polymod(0, 1<<uint(xshift), poly)
	for j := 0; j < 256; j++ {
		r.t[j] = polymmult(uint64(j), t1, poly) | (uint64(j) << uint(xshift))
	}
}

func (r *Rabin) calcU(size int, poly uint64) {
	sizeshift := uint64(1)
	for i := 1; i < size; i++ {
		sizeshift = r.append8(sizeshift, 0)
	}
	for i := 0; i < 256; i++ {
		r.u[i] = polymmult(uint64(i), sizeshift, poly)
	}
}

func (r *Rabin) append8(p uint64, m byte) uint64 {
	return ((p << 8) | uint64(m)) ^ r.t[p>>r.shift]
}

// Checksum computes the fingerprint of a whole window.
func (r *Rabin) Checksum(w []byte) uint32 {
	var sum uint32
	for _, b := range w {
		sum = r.roll(sum, 0, b)
	}
	return sum
}

// Roll slides the window: drop byte out, append byte in.
func (r *Rabin) Roll(csum uint32, out, in byte) uint32 {
	return r.roll(csum, out, in)
}

func (r *Rabin) roll(csum uint32, c1, c2 byte) uint32 {
	return uint32(r.append8(uint64(csum)^r.u[c1], c2))
}

// testTableIndexMax reports the largest T index reachable for a given state,
// used to prove the table access stays in bounds.
func (r *Rabin) testTableIndexMax(csum uint32, c1 byte) uint64 {
	return (uint64(csum) ^ r.u[c1]) >> r.shift
}
