package stateutil

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
)

func TestArraysTreeRoot_OnlyPowerOf2(t *testing.T) {
	_, err := ArraysRoot([][]byte{}, 1)
	assert.NoError(t, err)
	_, err = ArraysRoot([][]byte{}, 4)
	assert.NoError(t, err)
	_, err = ArraysRoot([][]byte{}, 8)
	assert.NoError(t, err)
	_, err = ArraysRoot([][]byte{}, 10)
	assert.ErrorContains(t, "hash layer is a non power of 2", err)
}

func TestArraysTreeRoot_ZeroLength(t *testing.T) {
	_, err := ArraysRoot([][]byte{}, 0)
	assert.ErrorContains(t, "zero leaves provided", err)
}

// testRandaoMixes returns n distinct mixes whose two chunks both carry data.
func testRandaoMixes(n int) [][fieldparams.RandaoMixLength]byte {
	mixes := make([][fieldparams.RandaoMixLength]byte, n)
	for i := range mixes {
		binary.LittleEndian.PutUint64(mixes[i][:8], uint64(i)+1)
		binary.LittleEndian.PutUint64(mixes[i][fieldparams.RandaoMixLength-8:], ^uint64(i))
	}
	return mixes
}

// referenceRandaoMixesRoot merkleizes the mixes with the standard library
// only: every leaf is SHA-256 of a mix, missing mixes are zero.
func referenceRandaoMixesRoot(mixes [][fieldparams.RandaoMixLength]byte, length int) [32]byte {
	layer := make([][32]byte, length)
	for i := range layer {
		var mix [fieldparams.RandaoMixLength]byte
		if i < len(mixes) {
			mix = mixes[i]
		}
		layer[i] = sha256.Sum256(mix[:])
	}
	for len(layer) > 1 {
		next := make([][32]byte, len(layer)/2)
		for i := range next {
			next[i] = sha256.Sum256(append(layer[2*i][:], layer[2*i+1][:]...))
		}
		layer = next
	}
	return layer[0]
}

// The vectorized roots must equal the root of every single mix, below and
// above the size at which the vectorized hasher splits its input.
func TestRandaoMixRoots_MatchesSingleMixRoot(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 2499, 2500, 2501, 8192} {
		mixes := testRandaoMixes(n)
		roots := RandaoMixRoots(mixes)
		require.Equal(t, n, len(roots))
		for i, mix := range mixes {
			want := sha256.Sum256(mix[:])
			require.Equal(t, want, roots[i], "mix %d of %d", i, n)
			require.Equal(t, want, RandaoMixRoot(mix), "mix %d of %d", i, n)
		}
	}
}

func TestRandaoMixesRoot_MatchesReference(t *testing.T) {
	tests := []struct {
		name   string
		mixes  int
		length int
	}{
		{name: "single mix", mixes: 1, length: 1},
		{name: "full vector", mixes: 8, length: 8},
		{name: "no mixes", mixes: 0, length: 8},
		{name: "missing mixes are zero", mixes: 5, length: 8},
		{name: "mixes beyond length are ignored", mixes: 11, length: 8},
		{name: "above the vectorized split", mixes: 4096, length: 4096},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mixes := testRandaoMixes(tt.mixes)
			got, err := RandaoMixesRoot(mixes, uint64(tt.length))
			require.NoError(t, err)
			require.Equal(t, referenceRandaoMixesRoot(mixes, tt.length), got)
		})
	}
}

func TestRandaoMixesRoot_InvalidLength(t *testing.T) {
	_, err := RandaoMixesRoot(testRandaoMixes(2), 0)
	assert.ErrorContains(t, "zero leaves provided", err)
	_, err = RandaoMixesRoot(testRandaoMixes(2), 10)
	assert.ErrorContains(t, "hash layer is a non power of 2", err)
}
