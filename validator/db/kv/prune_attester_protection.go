package kv

import (
	"context"

	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	bolt "go.etcd.io/bbolt"
	"go.opencensus.io/trace"
)

// PruneAttestations loops through every public key in the public keys bucket
// and prunes all attestation data that has target epochs older the highest
// target epoch minus some constant of how many epochs we keep track of for slashing
// protection. The lowest signed source and target epochs are raised along with it, because
// a vote that lost its record can only be protected by refusing the epochs up to it.
// This routine is meant to run on startup.
func (s *Store) PruneAttestations(ctx context.Context) error {
	_, span := trace.StartSpan(ctx, "Validator.PruneAttestations")
	defer span.End()
	var pubkeys [][]byte
	err := s.view(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(pubKeysBucket)
		return bucket.ForEach(func(pubKey []byte, _ []byte) error {
			key := make([]byte, len(pubKey))
			copy(key, pubKey)
			pubkeys = append(pubkeys, key)
			return nil
		})
	})
	if err != nil {
		return err
	}
	for _, k := range pubkeys {
		err = s.update(func(tx *bolt.Tx) error {
			bucket := tx.Bucket(pubKeysBucket)
			pkBucket := bucket.Bucket(k)
			if pkBucket == nil {
				return nil
			}
			sourceCutoff, err := pruneBucket(pkBucket.Bucket(attestationSourceEpochsBucket))
			if err != nil {
				return err
			}
			targetCutoff, err := pruneBucket(pkBucket.Bucket(attestationTargetEpochsBucket))
			if err != nil {
				return err
			}
			// Signing roots are stored by target epoch.
			signingRootCutoff, err := pruneBucket(pkBucket.Bucket(attestationSigningRootsBucket))
			if err != nil {
				return err
			}
			if err := raiseLowestSignedEpoch(tx.Bucket(lowestSignedSourceBucket), k, sourceCutoff); err != nil {
				return err
			}
			return raiseLowestSignedEpoch(tx.Bucket(lowestSignedTargetBucket), k, max(targetCutoff, signingRootCutoff))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// raiseLowestSignedEpoch raises the lowest signed epoch of a public key to the last epoch
// before the pruning cutoff. It is never lowered.
func raiseLowestSignedEpoch(lowestSignedBucket *bolt.Bucket, pubKey []byte, cutoff primitives.Epoch) error {
	if cutoff == 0 {
		return nil
	}
	lowestSignedBytes := lowestSignedBucket.Get(pubKey)
	if len(lowestSignedBytes) >= 8 && bytesutil.BytesToEpochBigEndian(lowestSignedBytes) >= cutoff-1 {
		return nil
	}
	return lowestSignedBucket.Put(pubKey, bytesutil.EpochToBytesBigEndian(cutoff-1))
}

// pruneBucket iterates through epoch keys and deletes any key/value lower than
// the pruning cut off epoch as determined by the highest key in the bucket.
// It returns that cut off epoch.
func pruneBucket(bkt *bolt.Bucket) (primitives.Epoch, error) {
	if bkt == nil {
		return 0, nil
	}

	// We obtain the highest target epoch from the signing roots bucket.
	highestEpochBytes, _ := bkt.Cursor().Last()
	highestEpoch := bytesutil.BytesToEpochBigEndian(highestEpochBytes)
	upperBounds := pruningEpochCutoff(highestEpoch)

	c := bkt.Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Next() {
		targetEpoch := bytesutil.BytesToEpochBigEndian(k)
		if targetEpoch >= upperBounds {
			return upperBounds, nil
		}
		if err := bkt.Delete(k); err != nil {
			return 0, err
		}
	}

	return upperBounds, nil
}

// This helper function determines the cutoff epoch where, for all epochs before it, we should prune
// the slashing protection database. This is computed by taking in an epoch and subtracting
// SLASHING_PROTECTION_PRUNING_EPOCHS from the value. For example, if we are keeping track of 512 epochs
// in the database, if we pass in epoch 612, then we want to prune all epochs before epoch 100.
func pruningEpochCutoff(epoch primitives.Epoch) primitives.Epoch {
	minEpoch := primitives.Epoch(0)
	if epoch > params.BeaconConfig().SlashingProtectionPruningEpochs {
		minEpoch = epoch - params.BeaconConfig().SlashingProtectionPruningEpochs
	}
	return minEpoch
}
