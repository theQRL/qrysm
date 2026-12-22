package kv

import (
	"context"
	"fmt"
	"testing"

	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	"github.com/theQRL/qrysm/testing/require"
	bolt "go.etcd.io/bbolt"
)

func TestPruneAttestations_NoPruning(t *testing.T) {
	pubKey := [field_params.MLDSA87PubkeyLength]byte{1}
	validatorDB := setupDB(t, [][field_params.MLDSA87PubkeyLength]byte{pubKey})

	// Write attesting history for every single epoch
	// since genesis to a specified number of epochs.
	numEpochs := params.BeaconConfig().SlashingProtectionPruningEpochs - 1
	err := setupAttestationsForEveryEpoch(validatorDB, pubKey, numEpochs)
	require.NoError(t, err)

	// Next, attempt to prune and realize that we still have all epochs intact
	err = validatorDB.PruneAttestations(context.Background())
	require.NoError(t, err)

	startEpoch := primitives.Epoch(0)
	err = checkAttestingHistoryAfterPruning(
		t,
		validatorDB,
		pubKey,
		startEpoch,
		numEpochs,
		false, /* should be pruned */
	)
	require.NoError(t, err)
}

func TestPruneAttestations_OK(t *testing.T) {
	numKeys := uint64(64)
	pks := make([][field_params.MLDSA87PubkeyLength]byte, 0, numKeys)
	for i := range numKeys {
		pks = append(pks, bytesutil.ToBytes2592(bytesutil.ToBytes(i, field_params.MLDSA87PubkeyLength)))
	}
	validatorDB := setupDB(t, pks)

	// Write attesting history for every single epoch
	// since genesis to SLASHING_PROTECTION_PRUNING_EPOCHS * 2.
	numEpochs := params.BeaconConfig().SlashingProtectionPruningEpochs * 2
	for _, pk := range pks {
		require.NoError(t, setupAttestationsForEveryEpoch(validatorDB, pk, numEpochs))
	}

	require.NoError(t, validatorDB.PruneAttestations(context.Background()))

	// Next, verify that we pruned every epoch
	// from genesis to SLASHING_PROTECTION_PRUNING_EPOCHS - 1.
	startEpoch := primitives.Epoch(0)
	for _, pk := range pks {
		err := checkAttestingHistoryAfterPruning(
			t,
			validatorDB,
			pk,
			startEpoch,
			params.BeaconConfig().SlashingProtectionPruningEpochs-1,
			true, /* should be pruned */
		)
		require.NoError(t, err)
	}

	// Next, verify that we pruned every epoch
	// from N = SLASHING_PROTECTION_PRUNING_EPOCHS to N * 2.
	startEpoch = params.BeaconConfig().SlashingProtectionPruningEpochs
	endEpoch := startEpoch * 2
	for _, pk := range pks {
		err := checkAttestingHistoryAfterPruning(
			t,
			validatorDB,
			pk,
			startEpoch,
			endEpoch,
			false, /* should not be pruned */
		)
		require.NoError(t, err)
	}
}

func TestPruneAttestations_RaisesLowestSignedEpochs(t *testing.T) {
	ctx := context.Background()
	pruningEpochs := params.BeaconConfig().SlashingProtectionPruningEpochs
	vote := func(source, target primitives.Epoch) *AttestationRecord {
		return &AttestationRecord{Source: source, Target: target, SigningRoot: bytesutil.PadTo([]byte{1}, 32)}
	}

	tests := []struct {
		name   string
		votes  []*AttestationRecord
		source primitives.Epoch
		target primitives.Epoch
	}{
		{
			name:   "nothing pruned",
			votes:  []*AttestationRecord{vote(1, 2), vote(pruningEpochs-1, pruningEpochs)},
			source: 1,
			target: 2,
		},
		{
			name:   "raised to the last pruned epochs",
			votes:  []*AttestationRecord{vote(1, 2), vote(40, 50), vote(pruningEpochs+90, pruningEpochs+100)},
			source: 89,
			target: 99,
		},
		{
			name:   "not raised when the oldest vote is newer",
			votes:  []*AttestationRecord{vote(200, 201), vote(pruningEpochs+90, pruningEpochs+100)},
			source: 200,
			target: 201,
		},
		{
			// The source stays behind while the chain does not finalize.
			name:   "only the target raised",
			votes:  []*AttestationRecord{vote(1, 2), vote(1, pruningEpochs+100)},
			source: 1,
			target: 99,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pubKey := [field_params.MLDSA87PubkeyLength]byte{1}
			other := [field_params.MLDSA87PubkeyLength]byte{2}
			validatorDB := setupDB(t, [][field_params.MLDSA87PubkeyLength]byte{pubKey, other})
			for _, v := range tt.votes {
				v.PubKey = pubKey
			}
			require.NoError(t, validatorDB.saveAttestationRecords(ctx, tt.votes))

			// A second run, as on the next start, changes nothing.
			for range 2 {
				require.NoError(t, validatorDB.PruneAttestations(ctx))
				source, exists, err := validatorDB.LowestSignedSourceEpoch(ctx, pubKey)
				require.NoError(t, err)
				require.Equal(t, true, exists)
				require.Equal(t, tt.source, source)
				target, exists, err := validatorDB.LowestSignedTargetEpoch(ctx, pubKey)
				require.NoError(t, err)
				require.Equal(t, true, exists)
				require.Equal(t, tt.target, target)
			}

			// A key without votes gets no lowest epochs.
			_, exists, err := validatorDB.LowestSignedSourceEpoch(ctx, other)
			require.NoError(t, err)
			require.Equal(t, false, exists)
			_, exists, err = validatorDB.LowestSignedTargetEpoch(ctx, other)
			require.NoError(t, err)
			require.Equal(t, false, exists)
		})
	}
}

func TestPruneAttestations_RaisesLowestSignedEpochsAgain(t *testing.T) {
	ctx := context.Background()
	pubKey := [field_params.MLDSA87PubkeyLength]byte{1}
	validatorDB := setupDB(t, [][field_params.MLDSA87PubkeyLength]byte{pubKey})
	save := func(source, target primitives.Epoch) {
		require.NoError(t, validatorDB.saveAttestationRecords(ctx, []*AttestationRecord{
			{PubKey: pubKey, Source: source, Target: target, SigningRoot: bytesutil.PadTo([]byte{1}, 32)},
		}))
	}
	requireLowest := func(wantSource, wantTarget primitives.Epoch) {
		source, _, err := validatorDB.LowestSignedSourceEpoch(ctx, pubKey)
		require.NoError(t, err)
		require.Equal(t, wantSource, source)
		target, _, err := validatorDB.LowestSignedTargetEpoch(ctx, pubKey)
		require.NoError(t, err)
		require.Equal(t, wantTarget, target)
	}

	newest := params.BeaconConfig().SlashingProtectionPruningEpochs + 100
	save(newest-1, newest)
	save(40, 50)
	require.NoError(t, validatorDB.PruneAttestations(ctx))
	requireLowest(98, 99)

	// An old vote, as from an imported history, lowers them until the next pruning. The same
	// state is left behind by a version that pruned without raising them.
	save(1, 2)
	requireLowest(1, 2)
	require.NoError(t, validatorDB.PruneAttestations(ctx))
	requireLowest(98, 99)
}

func TestPruneAttestations_CopiesPubkeysOutsideReadTx(t *testing.T) {
	// Exercise enough distinct 2592-byte public keys and per-key history that
	// bbolt allocates and rewrites multiple pages across the per-pubkey update
	// transactions after the initial read transaction closes.
	numKeys := uint64(128)
	pks := make([][field_params.MLDSA87PubkeyLength]byte, 0, numKeys)
	for i := range numKeys {
		pks = append(pks, bytesutil.ToBytes2592(bytesutil.ToBytes(i+1, field_params.MLDSA87PubkeyLength)))
	}
	validatorDB := setupDB(t, pks)

	pruningEpochs := params.BeaconConfig().SlashingProtectionPruningEpochs
	numEpochs := pruningEpochs * 2
	for _, pk := range pks {
		require.NoError(t, setupAttestationsForEveryEpoch(validatorDB, pk, numEpochs))
	}

	require.NoError(t, validatorDB.PruneAttestations(context.Background()))

	// Each source epoch signs for the following target. Check the first
	// retained pair as well as the last pair that should be pruned.
	firstRetainedSource := numEpochs - pruningEpochs - 1
	for _, pk := range pks {
		require.NoError(t, checkAttestingHistoryAfterPruning(
			t,
			validatorDB,
			pk,
			0,
			firstRetainedSource,
			true,
		))
		require.NoError(t, checkAttestingHistoryAfterPruning(
			t,
			validatorDB,
			pk,
			firstRetainedSource,
			numEpochs,
			false,
		))
	}
}

func BenchmarkPruneAttestations(b *testing.B) {
	numKeys := uint64(8)
	pks := make([][field_params.MLDSA87PubkeyLength]byte, 0, numKeys)
	for i := range numKeys {
		pks = append(pks, bytesutil.ToBytes2592(bytesutil.ToBytes(i, 2592)))
	}
	validatorDB := setupDB(b, pks)

	// Write attesting history for every single epoch
	// since genesis to SLASHING_PROTECTION_PRUNING_EPOCHS * 20.
	numEpochs := params.BeaconConfig().SlashingProtectionPruningEpochs * 20

	for b.Loop() {
		b.StopTimer()
		for _, pk := range pks {
			require.NoError(b, setupAttestationsForEveryEpoch(validatorDB, pk, numEpochs))
		}
		b.StartTimer()

		require.NoError(b, validatorDB.PruneAttestations(context.Background()))
	}
}

// Saves attesting history for every (source, target = source + 1) pairs since genesis
// up to a given number of epochs for a validator public key.
func setupAttestationsForEveryEpoch(validatorDB *Store, pubKey [field_params.MLDSA87PubkeyLength]byte,
	numEpochs primitives.Epoch) error {
	return validatorDB.update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(pubKeysBucket)
		pkBucket, err := bucket.CreateBucketIfNotExists(pubKey[:])
		if err != nil {
			return err
		}
		signingRootsBucket, err := pkBucket.CreateBucketIfNotExists(attestationSigningRootsBucket)
		if err != nil {
			return err
		}
		sourceEpochsBucket, err := pkBucket.CreateBucketIfNotExists(attestationSourceEpochsBucket)
		if err != nil {
			return err
		}
		for sourceEpoch := range numEpochs {
			targetEpoch := sourceEpoch + 1
			targetEpochBytes := bytesutil.EpochToBytesBigEndian(targetEpoch)
			sourceEpochBytes := bytesutil.EpochToBytesBigEndian(sourceEpoch)
			// Save (source epoch, target epoch) pairs.
			if err := sourceEpochsBucket.Put(sourceEpochBytes, targetEpochBytes); err != nil {
				return err
			}
			// Save signing root for target epoch.
			var signingRoot [32]byte
			copy(signingRoot[:], fmt.Sprintf("%d", targetEpochBytes))
			if err := signingRootsBucket.Put(targetEpochBytes, signingRoot[:]); err != nil {
				return err
			}
		}
		return nil
	})
}

// Verifies, based on a boolean input argument, whether or not we should have
// pruned all attesting history since genesis up to a specified number of epochs.
func checkAttestingHistoryAfterPruning(
	t testing.TB,
	validatorDB *Store,
	pubKey [field_params.MLDSA87PubkeyLength]byte,
	startEpoch,
	numEpochs primitives.Epoch,
	shouldBePruned bool,
) error {
	return validatorDB.view(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(pubKeysBucket)
		pkBkt := bucket.Bucket(pubKey[:])
		signingRootsBkt := pkBkt.Bucket(attestationSigningRootsBucket)
		sourceEpochsBkt := pkBkt.Bucket(attestationSourceEpochsBucket)
		for sourceEpoch := startEpoch; sourceEpoch < numEpochs; sourceEpoch++ {
			targetEpoch := sourceEpoch + 1
			targetEpochBytes := bytesutil.EpochToBytesBigEndian(targetEpoch)
			sourceEpochBytes := bytesutil.EpochToBytesBigEndian(sourceEpoch)

			storedTargetEpoch := sourceEpochsBkt.Get(sourceEpochBytes)
			signingRoot := signingRootsBkt.Get(targetEpochBytes)
			if shouldBePruned {
				// Expect to have no data if we have pruned.
				require.Equal(t, true, signingRoot == nil)
				require.Equal(t, true, storedTargetEpoch == nil)
			} else {
				// Expect the correct signing root.
				var expectedSigningRoot [32]byte
				copy(expectedSigningRoot[:], fmt.Sprintf("%d", targetEpochBytes))
				require.DeepEqual(t, expectedSigningRoot[:], signingRoot)
				// Expect the correct target epoch.
				require.DeepEqual(t, targetEpochBytes, storedTargetEpoch)
			}
		}
		return nil
	})
}
