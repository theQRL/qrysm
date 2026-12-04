package stateutil

import (
	"github.com/pkg/errors"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/crypto/hash"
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

// RandaoMixesRoot computes the hash tree root of the RANDAO mixes vector, whose
// leaves are the roots of the mixes.
func RandaoMixesRoot(mixes [][]byte, length uint64) ([32]byte, error) {
	leaves := make([][32]byte, length)
	for i := range leaves {
		var mix [fieldparams.RandaoMixLength]byte
		if i < len(mixes) {
			copy(mix[:], mixes[i])
		}
		leaves[i] = RandaoMixRoot(mix)
	}
	return merkleize(leaves, length)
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
