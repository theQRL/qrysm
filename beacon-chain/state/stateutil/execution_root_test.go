package stateutil

import (
	"bytes"
	"testing"

	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/require"
)

// The hand-written root must agree with the generated SSZ code, which
// merkleizes the 64-byte execution block hash as two chunks.
func TestExecutionDataRootWithHasher_MatchesSSZ(t *testing.T) {
	for _, seed := range []byte{0, 1, 0xff} {
		data := &qrysmpb.ExecutionData{
			DepositRoot:  bytes.Repeat([]byte{seed}, fieldparams.RootLength),
			DepositCount: uint64(seed) + 7,
			BlockHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
		}
		// Make the two halves differ so their order matters.
		for i := range data.BlockHash {
			data.BlockHash[i] = seed + byte(i)
		}
		want, err := data.HashTreeRoot()
		require.NoError(t, err)
		got, err := ExecutionDataRootWithHasher(data)
		require.NoError(t, err)
		require.Equal(t, want, got)

		// A change confined to the second half of the block hash changes the root.
		data.BlockHash[fieldparams.ExecutionBlockHashLength-1] ^= 1
		changed, err := ExecutionDataRootWithHasher(data)
		require.NoError(t, err)
		require.NotEqual(t, got, changed)
	}
}

// A missing block hash hashes as the all-zero 64-byte vector.
func TestExecutionDataRootWithHasher_NilBlockHash(t *testing.T) {
	data := &qrysmpb.ExecutionData{DepositRoot: make([]byte, fieldparams.RootLength), DepositCount: 1}
	got, err := ExecutionDataRootWithHasher(data)
	require.NoError(t, err)
	data.BlockHash = make([]byte, fieldparams.ExecutionBlockHashLength)
	want, err := data.HashTreeRoot()
	require.NoError(t, err)
	require.Equal(t, want, got)
}
