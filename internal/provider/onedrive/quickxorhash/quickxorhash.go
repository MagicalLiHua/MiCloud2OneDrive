// Package quickxorhash implements Microsoft OneDrive's non-cryptographic
// quickXorHash checksum. Ported from the BSD-0 licensed C implementation by
// namazso (https://github.com/namazso/QuickXorHash) via rclone.
package quickxorhash

import (
	"crypto/subtle"
	"hash"
)

const (
	BlockSize   = 64
	Size        = 20
	shift       = 11
	widthInBits = 8 * Size
	dataSize    = shift * widthInBits
)

type quickXorHash struct {
	data [dataSize]byte
	size uint64
}

func New() hash.Hash { return &quickXorHash{} }

func xorBytes(dst, src []byte) int {
	return subtle.XORBytes(dst, src, dst)
}

func (q *quickXorHash) Write(p []byte) (int, error) {
	var i int
	lastRemain := q.size % dataSize
	if lastRemain != 0 {
		i += xorBytes(q.data[lastRemain:], p)
	}
	if i != len(p) {
		for len(p)-i >= dataSize {
			i += xorBytes(q.data[:], p[i:])
		}
		xorBytes(q.data[:], p[i:])
	}
	q.size += uint64(len(p))
	return len(p), nil
}

func (q *quickXorHash) checkSum() (h [Size + 1]byte) {
	for i := range dataSize {
		sh := (i * 11) % 160
		sb := sh / 8
		bits := sh % 8
		shifted := int(q.data[i]) << bits
		h[sb] ^= byte(shifted)
		h[sb+1] ^= byte(shifted >> 8)
	}
	h[0] ^= h[20]
	d := q.size
	for k := range 8 {
		h[Size-8+k] ^= byte(d >> (8 * k))
	}
	return h
}

func (q *quickXorHash) Sum(b []byte) []byte {
	s := q.checkSum()
	return append(b, s[:Size]...)
}

func (q *quickXorHash) Reset()         { *q = quickXorHash{} }
func (q *quickXorHash) Size() int      { return Size }
func (q *quickXorHash) BlockSize() int { return BlockSize }

func Sum(data []byte) (h [Size]byte) {
	var d quickXorHash
	_, _ = d.Write(data)
	s := d.checkSum()
	copy(h[:], s[:])
	return h
}
