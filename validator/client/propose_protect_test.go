package client

import (
	"context"
	"testing"

	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
)

func Test_slashableProposalCheck_PreventsLowerThanMinProposal(t *testing.T) {
	ctx := context.Background()
	validator, _, validatorKey, finish := setup(t)
	defer finish()
	lowestSignedSlot := primitives.Slot(10)
	var pubKeyBytes [field_params.MLDSA87PubkeyLength]byte
	copy(pubKeyBytes[:], validatorKey.PublicKey().Marshal())

	// We save a proposal at the lowest signed slot in the DB.
	err := validator.db.SaveProposalHistoryForSlot(ctx, pubKeyBytes, lowestSignedSlot, []byte{1})
	require.NoError(t, err)
	require.NoError(t, err)

	// We expect the same block with a slot lower than the lowest
	// signed slot to fail validation.
	blk := &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Slot:          lowestSignedSlot - 1,
			ProposerIndex: 0,
			Body:          &qrysmpb.BeaconBlockBodyZond{},
		},
		Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
	}
	wsb, err := blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	err = validator.slashableProposalCheck(context.Background(), pubKeyBytes, wsb, [32]byte{4})
	require.ErrorContains(t, "could not sign block with slot < lowest signed", err)

	// We expect the same block with a slot equal to the lowest
	// signed slot to pass validation if signing roots are equal.
	blk = &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Slot:          lowestSignedSlot,
			ProposerIndex: 0,
			Body:          &qrysmpb.BeaconBlockBodyZond{},
		},
		Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
	}
	wsb, err = blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	err = validator.slashableProposalCheck(context.Background(), pubKeyBytes, wsb, [32]byte{1})
	require.NoError(t, err)

	// We expect the same block with a slot equal to the lowest
	// signed slot to fail validation if signing roots are different.
	wsb, err = blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	err = validator.slashableProposalCheck(context.Background(), pubKeyBytes, wsb, [32]byte{4})
	require.ErrorContains(t, "could not sign block with slot == lowest signed", err)

	// We expect the same block with a slot > than the lowest
	// signed slot to pass validation.
	blk = &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Slot:          lowestSignedSlot + 1,
			ProposerIndex: 0,
			Body:          &qrysmpb.BeaconBlockBodyZond{},
		},
		Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
	}

	wsb, err = blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	err = validator.slashableProposalCheck(context.Background(), pubKeyBytes, wsb, [32]byte{3})
	require.NoError(t, err)
}

func Test_slashableProposalCheck(t *testing.T) {
	ctx := context.Background()
	validator, _, validatorKey, finish := setup(t)
	defer finish()

	blk := util.HydrateSignedBeaconBlockZond(&qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Slot:          10,
			ProposerIndex: 0,
			Body:          &qrysmpb.BeaconBlockBodyZond{},
		},
		Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
	})

	var pubKeyBytes [field_params.MLDSA87PubkeyLength]byte
	copy(pubKeyBytes[:], validatorKey.PublicKey().Marshal())

	// We save a proposal at slot 1 as our lowest proposal.
	err := validator.db.SaveProposalHistoryForSlot(ctx, pubKeyBytes, 1, []byte{1})
	require.NoError(t, err)

	// We save a proposal at slot 10 with a dummy signing root.
	dummySigningRoot := [32]byte{1}
	err = validator.db.SaveProposalHistoryForSlot(ctx, pubKeyBytes, 10, dummySigningRoot[:])
	require.NoError(t, err)
	var pubKey [field_params.MLDSA87PubkeyLength]byte
	copy(pubKey[:], validatorKey.PublicKey().Marshal())
	sBlock, err := blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)

	// We expect the same block sent out with the same root should not be slasahble.
	err = validator.slashableProposalCheck(context.Background(), pubKey, sBlock, dummySigningRoot)
	require.NoError(t, err)

	// We expect the same block sent out with a different signing root should be slasahble.
	err = validator.slashableProposalCheck(context.Background(), pubKey, sBlock, [32]byte{2})
	require.ErrorContains(t, failedBlockSignLocalErr, err)

	// We save a proposal at slot 11 with a nil signing root.
	blk.Block.Slot = 11
	sBlock, err = blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	err = validator.db.SaveProposalHistoryForSlot(ctx, pubKeyBytes, blk.Block.Slot, nil)
	require.NoError(t, err)

	// We expect the same block sent out should return slashable error even
	// if we had a nil signing root stored in the database.
	err = validator.slashableProposalCheck(context.Background(), pubKey, sBlock, [32]byte{2})
	require.ErrorContains(t, failedBlockSignLocalErr, err)

	// A block with a different slot for which we do not have a proposing history
	// should not be failing validation.
	blk.Block.Slot = 9
	sBlock, err = blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	err = validator.slashableProposalCheck(context.Background(), pubKey, sBlock, [32]byte{3})
	require.NoError(t, err, "Expected allowed block not to throw error")
}

func Test_slashableProposalCheck_PrunedSlot(t *testing.T) {
	ctx := context.Background()
	validator, _, validatorKey, finish := setup(t)
	defer finish()
	var pubKeyBytes [field_params.MLDSA87PubkeyLength]byte
	copy(pubKeyBytes[:], validatorKey.PublicKey().Marshal())
	check := func(slot primitives.Slot, signingRoot [32]byte) error {
		wsb, err := blocks.NewSignedBeaconBlock(&qrysmpb.SignedBeaconBlockZond{
			Block:     &qrysmpb.BeaconBlockZond{Slot: slot, Body: &qrysmpb.BeaconBlockBodyZond{}},
			Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
		})
		require.NoError(t, err)
		return validator.slashableProposalCheck(ctx, pubKeyBytes, wsb, signingRoot)
	}

	require.NoError(t, check(15, [32]byte{1}))
	require.NoError(t, check(36, [32]byte{2}))
	require.ErrorContains(t, failedBlockSignLocalErr, check(36, [32]byte{9}))

	// Signing this slot prunes the records of slots 15 and 36.
	far := params.BeaconConfig().SlotsPerEpoch.Mul(uint64(params.BeaconConfig().WeakSubjectivityPeriod + 2))
	require.NoError(t, check(far, [32]byte{3}))
	_, exists, _, err := validator.db.ProposalHistoryForSlot(ctx, pubKeyBytes, 36)
	require.NoError(t, err)
	require.Equal(t, false, exists)

	// A different block for a pruned slot is still refused.
	require.ErrorContains(t, "could not sign block with slot < lowest signed", check(36, [32]byte{9}))

	// Also after an old record is saved again, as an import of older history does.
	require.NoError(t, validator.db.SaveProposalHistoryForSlot(ctx, pubKeyBytes, 10, []byte{1}))
	require.ErrorContains(t, "could not sign block with slot < lowest signed", check(36, [32]byte{9}))

	// A slot inside the period that was never signed, the newest block again, and a later one still work.
	require.NoError(t, check(far-400, [32]byte{5}))
	require.NoError(t, check(far, [32]byte{3}))
	require.NoError(t, check(far+1, [32]byte{4}))
}

func Test_slashableProposalCheck_RemoteProtection(t *testing.T) {
	validator, _, validatorKey, finish := setup(t)
	defer finish()
	var pubKey [field_params.MLDSA87PubkeyLength]byte
	copy(pubKey[:], validatorKey.PublicKey().Marshal())

	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = 10
	sBlock, err := blocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)

	err = validator.slashableProposalCheck(context.Background(), pubKey, sBlock, [32]byte{2})
	require.NoError(t, err, "Expected allowed block not to throw error")
}
