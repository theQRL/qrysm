package customtypes

import (
	"fmt"

	fssz "github.com/prysmaticlabs/fastssz"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
)

var _ fssz.HashRoot = (RandaoMixes)([][fieldparams.RandaoMixLength]byte{})
var _ fssz.Marshaler = (*RandaoMixes)(nil)
var _ fssz.Unmarshaler = (*RandaoMixes)(nil)

// RandaoMixes represents RANDAO mixes of the beacon state.
type RandaoMixes [][fieldparams.RandaoMixLength]byte

// HashTreeRoot returns calculated hash root.
func (r RandaoMixes) HashTreeRoot() ([32]byte, error) {
	return fssz.HashWithDefaultHasher(r)
}

// HashTreeRootWith hashes a RandaoMixes object with a Hasher from the default HasherPool.
func (r RandaoMixes) HashTreeRootWith(hh *fssz.Hasher) error {
	index := hh.Index()
	for _, mix := range r {
		// A mix is wider than a chunk, so its root goes into the vector.
		hh.PutBytes(mix[:])
	}
	hh.Merkleize(index)
	return nil
}

// UnmarshalSSZ deserializes the provided bytes buffer into the RandaoMixes object.
func (r *RandaoMixes) UnmarshalSSZ(buf []byte) error {
	if len(buf) != r.SizeSSZ() {
		return fmt.Errorf("expected buffer of length %d received %d", r.SizeSSZ(), len(buf))
	}

	roots := RandaoMixes(make([][fieldparams.RandaoMixLength]byte, fieldparams.RandaoMixesLength))
	for i := range roots {
		copy(roots[i][:], buf[i*fieldparams.RandaoMixLength:(i+1)*fieldparams.RandaoMixLength])
	}
	*r = roots
	return nil
}

// MarshalSSZTo marshals RandaoMixes with the provided byte slice.
func (r RandaoMixes) MarshalSSZTo(dst []byte) ([]byte, error) {
	marshalled, err := r.MarshalSSZ()
	if err != nil {
		return nil, err
	}
	return append(dst, marshalled...), nil
}

// MarshalSSZ marshals RandaoMixes into a serialized object.
func (r RandaoMixes) MarshalSSZ() ([]byte, error) {
	marshalled := make([]byte, fieldparams.RandaoMixesLength*fieldparams.RandaoMixLength)
	for i, mix := range r {
		for j, rr := range mix {
			marshalled[i*fieldparams.RandaoMixLength+j] = rr
		}
	}
	return marshalled, nil
}

// SizeSSZ returns the size of the serialized object.
func (_ RandaoMixes) SizeSSZ() int {
	return fieldparams.RandaoMixesLength * fieldparams.RandaoMixLength
}

// Slice converts a customtypes.RandaoMixes object into a 2D byte slice.
// Each item in the slice is a copy of the original item.
func (r RandaoMixes) Slice() [][]byte {
	if r == nil {
		return nil
	}
	mixes := make([][]byte, len(r))
	for i, root := range r {
		tmp := root
		mixes[i] = tmp[:]
	}
	return mixes
}
