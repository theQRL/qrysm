package client

import (
	"context"
	"testing"

	"github.com/golang/mock/gomock"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/validator/db/kv"
)

func Test_slashableAttestationCheck(t *testing.T) {
	validator, _, validatorKey, finish := setup(t)
	defer finish()
	var pubKey [field_params.MLDSA87PubkeyLength]byte
	copy(pubKey[:], validatorKey.PublicKey().Marshal())
	att := &qrysmpb.IndexedAttestation{
		AttestingIndices: []uint64{1, 2},
		Data: &qrysmpb.AttestationData{
			Slot:            5,
			CommitteeIndex:  2,
			BeaconBlockRoot: bytesutil.PadTo([]byte("great block"), 32),
			Source: &qrysmpb.Checkpoint{
				Epoch: 4,
				Root:  bytesutil.PadTo([]byte("good source"), 32),
			},
			Target: &qrysmpb.Checkpoint{
				Epoch: 10,
				Root:  bytesutil.PadTo([]byte("good target"), 32),
			},
		},
	}

	err := validator.slashableAttestationCheck(context.Background(), att, pubKey, [32]byte{1})
	require.NoError(t, err, "Expected allowed attestation not to throw error")
}

func Test_slashableAttestationCheck_UpdatesLowestSignedEpochs(t *testing.T) {
	validator, m, validatorKey, finish := setup(t)
	defer finish()
	ctx := context.Background()
	var pubKey [field_params.MLDSA87PubkeyLength]byte
	copy(pubKey[:], validatorKey.PublicKey().Marshal())
	att := &qrysmpb.IndexedAttestation{
		AttestingIndices: []uint64{1, 2},
		Data: &qrysmpb.AttestationData{
			Slot:            5,
			CommitteeIndex:  2,
			BeaconBlockRoot: bytesutil.PadTo([]byte("great block"), 32),
			Source: &qrysmpb.Checkpoint{
				Epoch: 4,
				Root:  bytesutil.PadTo([]byte("good source"), 32),
			},
			Target: &qrysmpb.Checkpoint{
				Epoch: 10,
				Root:  bytesutil.PadTo([]byte("good target"), 32),
			},
		},
	}

	m.validatorClient.EXPECT().DomainData(
		gomock.Any(), // ctx
		&qrysmpb.DomainRequest{Epoch: 10, Domain: []byte{1, 0, 0, 0}},
	).Return(&qrysmpb.DomainResponse{SignatureDomain: make([]byte, 32)}, nil /*err*/)
	_, sr, err := validator.getDomainAndSigningRoot(ctx, att.Data)
	require.NoError(t, err)

	err = validator.slashableAttestationCheck(context.Background(), att, pubKey, sr)
	require.NoError(t, err)
	differentSigningRoot := [32]byte{2}

	err = validator.slashableAttestationCheck(context.Background(), att, pubKey, differentSigningRoot)
	require.ErrorContains(t, "could not sign attestation", err)

	e, exists, err := validator.db.LowestSignedSourceEpoch(context.Background(), pubKey)
	require.NoError(t, err)
	require.Equal(t, true, exists)
	require.Equal(t, primitives.Epoch(4), e)
	e, exists, err = validator.db.LowestSignedTargetEpoch(context.Background(), pubKey)
	require.NoError(t, err)
	require.Equal(t, true, exists)
	require.Equal(t, primitives.Epoch(10), e)
}

func Test_slashableAttestationCheck_OK(t *testing.T) {
	ctx := context.Background()
	validator, _, _, finish := setup(t)
	defer finish()
	att := &qrysmpb.IndexedAttestation{
		AttestingIndices: []uint64{1, 2},
		Data: &qrysmpb.AttestationData{
			Slot:            5,
			CommitteeIndex:  2,
			BeaconBlockRoot: []byte("great block"),
			Source: &qrysmpb.Checkpoint{
				Epoch: 4,
				Root:  []byte("good source"),
			},
			Target: &qrysmpb.Checkpoint{
				Epoch: 10,
				Root:  []byte("good target"),
			},
		},
	}
	sr := [32]byte{1}
	fakePubkey := bytesutil.ToBytes2592([]byte("test"))

	err := validator.slashableAttestationCheck(ctx, att, fakePubkey, sr)
	require.NoError(t, err, "Expected allowed attestation not to throw error")
}

func Test_slashableAttestationCheck_GenesisEpoch(t *testing.T) {
	ctx := context.Background()
	validator, _, _, finish := setup(t)
	defer finish()
	att := &qrysmpb.IndexedAttestation{
		AttestingIndices: []uint64{1, 2},
		Data: &qrysmpb.AttestationData{
			Slot:            5,
			CommitteeIndex:  2,
			BeaconBlockRoot: bytesutil.PadTo([]byte("great block root"), 32),
			Source: &qrysmpb.Checkpoint{
				Epoch: 0,
				Root:  bytesutil.PadTo([]byte("great root"), 32),
			},
			Target: &qrysmpb.Checkpoint{
				Epoch: 0,
				Root:  bytesutil.PadTo([]byte("great root"), 32),
			},
		},
	}

	fakePubkey := bytesutil.ToBytes2592([]byte("test"))
	err := validator.slashableAttestationCheck(ctx, att, fakePubkey, [32]byte{})
	require.NoError(t, err, "Expected allowed attestation not to throw error")
	e, exists, err := validator.db.LowestSignedSourceEpoch(context.Background(), fakePubkey)
	require.NoError(t, err)
	require.Equal(t, true, exists)
	require.Equal(t, primitives.Epoch(0), e)
	e, exists, err = validator.db.LowestSignedTargetEpoch(context.Background(), fakePubkey)
	require.NoError(t, err)
	require.Equal(t, true, exists)
	require.Equal(t, primitives.Epoch(0), e)
}

func Test_slashableAttestationCheck_PrunedEpochs(t *testing.T) {
	ctx := context.Background()
	validator, _, validatorKey, finish := setup(t)
	defer finish()
	var pubKey [field_params.MLDSA87PubkeyLength]byte
	copy(pubKey[:], validatorKey.PublicKey().Marshal())
	check := func(source, target primitives.Epoch, signingRoot [32]byte) error {
		return validator.slashableAttestationCheck(ctx, &qrysmpb.IndexedAttestation{
			Data: &qrysmpb.AttestationData{
				Source: &qrysmpb.Checkpoint{Epoch: source},
				Target: &qrysmpb.Checkpoint{Epoch: target},
			},
		}, pubKey, signingRoot)
	}

	newest := params.BeaconConfig().SlashingProtectionPruningEpochs + 100
	require.NoError(t, check(1, 2, [32]byte{1}))
	require.NoError(t, check(40, 50, [32]byte{2}))
	require.NoError(t, check(newest-1, newest, [32]byte{3}))

	// Votes that conflict with the vote from epoch 40 to 50.
	doubleVote := func() error { return check(40, 50, [32]byte{9}) }
	surroundingVote := func() error { return check(39, 99, [32]byte{9}) }
	surroundedVote := func() error { return check(41, 49, [32]byte{9}) }
	require.ErrorContains(t, failedAttLocalProtectionErr, doubleVote())
	require.ErrorContains(t, failedAttLocalProtectionErr, surroundingVote())
	require.ErrorContains(t, failedAttLocalProtectionErr, surroundedVote())

	store, ok := validator.db.(*kv.Store)
	require.Equal(t, true, ok)
	require.NoError(t, store.PruneAttestations(ctx))
	signingRoot, err := validator.db.SigningRootAtTargetEpoch(ctx, pubKey, 50)
	require.NoError(t, err)
	require.Equal(t, 0, len(signingRoot))

	// They are still refused when the record of that vote is gone.
	require.ErrorContains(t, "lower than lowest source epoch", doubleVote())
	require.ErrorContains(t, "lower than lowest source epoch", surroundingVote())
	require.ErrorContains(t, "lower than lowest source epoch", surroundedVote())
	// With a recent source the target decides.
	require.ErrorContains(t, "lower than or equal to lowest target epoch", check(newest-1, 50, [32]byte{9}))

	// The newest vote again and the next one are accepted.
	require.NoError(t, check(newest-1, newest, [32]byte{3}))
	require.NoError(t, check(newest, newest+1, [32]byte{4}))
}
