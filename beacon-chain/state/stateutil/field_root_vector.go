package stateutil

import (
	"github.com/pkg/errors"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/crypto/hash"
	"github.com/theQRL/qrysm/crypto/hash/htr"
	"github.com/theQRL/qrysm/encoding/ssz"
)

func ArraysRoot(input [][]byte, length uint64) ([32]byte, error) {
	leaves := make([][32]byte, length)
	for i, chunk := range input {
		copy(leaves[i][:], chunk)
	}
	res, err := merkleize(leaves, length)
	if err != nil {
		return [32]byte{}, err
	}

	return res, nil
}

// RandaoMixRoot returns the hash tree root of a RANDAO mix. A mix is 64 bytes,
// two chunks, so it goes into the mixes vector as the hash of the two.
func RandaoMixRoot(mix [fieldparams.RandaoMixLength]byte) [32]byte {
	return hash.Hash(mix[:])
}

// RandaoMixRoots returns the hash tree roots of the given RANDAO mixes. All
// mixes are hashed in one vectorized pass: rebuilding the leaves of the whole
// mixes vector one RandaoMixRoot call at a time costs RandaoMixesLength pooled
// hasher round trips, which dominated full state hashing.
func RandaoMixRoots(mixes [][fieldparams.RandaoMixLength]byte) [][32]byte {
	return randaoMixRoots(mixes, uint64(len(mixes)))
}

// RandaoMixesRoot computes the hash tree root of the RANDAO mixes vector, whose
// leaves are the roots of the mixes. Mixes beyond length are ignored and
// missing ones count as zero.
func RandaoMixesRoot(mixes [][fieldparams.RandaoMixLength]byte, length uint64) ([32]byte, error) {
	return merkleize(randaoMixRoots(mixes, length), length)
}

// randaoMixRoots returns the roots of the first n mixes, taking a missing mix
// as zero. Every mix is laid out as its two chunks, so one vectorized hash
// over the chunk pairs yields all the roots.
func randaoMixRoots(mixes [][fieldparams.RandaoMixLength]byte, n uint64) [][32]byte {
	if n == 0 {
		return [][32]byte{}
	}
	if uint64(len(mixes)) > n {
		mixes = mixes[:n]
	}
	chunks := make([][32]byte, 2*n)
	for i := range mixes {
		copy(chunks[2*i][:], mixes[i][:32])
		copy(chunks[2*i+1][:], mixes[i][32:])
	}
	return htr.VectorizedSha256(chunks)
}

func merkleize(leaves [][32]byte, length uint64) ([32]byte, error) {
	if len(leaves) == 0 {
		return [32]byte{}, errors.New("zero leaves provided")
	}
	if len(leaves) == 1 {
		return leaves[0], nil
	}
	hashLayer := leaves
	layers := make([][][32]byte, ssz.Depth(length)+1)
	layers[0] = hashLayer
	var err error
	_, hashLayer, err = MerkleizeTrieLeaves(layers, hashLayer)
	if err != nil {
		return [32]byte{}, err
	}
	root := hashLayer[0]
	return root, nil
}
