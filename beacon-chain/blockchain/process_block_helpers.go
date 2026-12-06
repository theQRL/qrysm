package blockchain

import (
	"context"
	"fmt"
	"slices"

	"github.com/pkg/errors"
	"github.com/theQRL/go-qrl/common"
	doublylinkedtree "github.com/theQRL/qrysm/beacon-chain/forkchoice/doubly-linked-tree"
	forkchoicetypes "github.com/theQRL/qrysm/beacon-chain/forkchoice/types"
	"github.com/theQRL/qrysm/beacon-chain/state"
	"github.com/theQRL/qrysm/config/params"
	consensus_blocks "github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/interfaces"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	mathutil "github.com/theQRL/qrysm/math"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/time"
	"github.com/theQRL/qrysm/time/slots"
	"go.opencensus.io/trace"
)

// ErrInvalidCheckpointArgs may be returned when the finalized checkpoint has an epoch greater than the justified checkpoint epoch.
// If you are seeing this error, make sure you haven't mixed up the order of the arguments in the method you are calling.
var ErrInvalidCheckpointArgs = errors.New("finalized checkpoint cannot be greater than justified checkpoint")

// CurrentSlot returns the current slot based on time.
func (s *Service) CurrentSlot() primitives.Slot {
	return slots.CurrentSlot(uint64(s.genesisTime.Unix()))
}

// getBlockPreState returns the pre state of an incoming block. It uses the parent root of the block
// to retrieve the state in DB. It verifies the pre state's validity and the incoming block
// is in the correct time window.
func (s *Service) getBlockPreState(ctx context.Context, b interfaces.ReadOnlyBeaconBlock) (state.BeaconState, error) {
	ctx, span := trace.StartSpan(ctx, "blockChain.getBlockPreState")
	defer span.End()

	// Verify incoming block has a valid pre state.
	if err := s.verifyBlkPreState(ctx, b); err != nil {
		return nil, err
	}
	// Storage alone does not establish a usable parent after a partial batch
	// import. Keep this a local, retryable error rather than blaming the child.
	if !s.HasBlock(ctx, b.ParentRoot()) {
		return nil, errors.New("parent block has not been imported")
	}

	preState, err := s.cfg.StateGen.StateByRoot(ctx, b.ParentRoot())
	if err != nil {
		return nil, errors.Wrapf(err, "could not get pre state for slot %d", b.Slot())
	}
	if preState == nil || preState.IsNil() {
		return nil, errors.Errorf("nil pre state for slot %d", b.Slot())
	}

	// Verify block slot time is not from the future.
	if err := slots.VerifyTime(uint64(s.genesisTime.Unix()), b.Slot(), params.BeaconNetworkConfig().MaximumGossipClockDisparity); err != nil {
		return nil, err
	}

	// Verify block is later than the finalized epoch slot.
	s.cfg.ForkChoiceStore.RLock()
	err = s.verifyBlkFinalizedSlot(b)
	s.cfg.ForkChoiceStore.RUnlock()
	if err != nil {
		return nil, err
	}

	return preState, nil
}

// verifyBlkPreState validates input block has a valid pre-state.
func (s *Service) verifyBlkPreState(ctx context.Context, b interfaces.ReadOnlyBeaconBlock) error {
	ctx, span := trace.StartSpan(ctx, "blockChain.verifyBlkPreState")
	defer span.End()

	parentRoot := b.ParentRoot()
	if err := s.checkInvalidBlock(parentRoot); err != nil {
		return err
	}
	// Loosen the check to HasBlock because state summary gets saved in batches
	// during initial syncing. There's no risk given a state summary object is just a
	// subset of the block object.
	if !s.cfg.BeaconDB.HasStateSummary(ctx, parentRoot) && !s.cfg.BeaconDB.HasBlock(ctx, parentRoot) {
		return errors.New("could not reconstruct parent state")
	}

	has, err := s.cfg.StateGen.HasState(ctx, parentRoot)
	if err != nil {
		return err
	}
	if !has {
		if err := s.saveInitSyncBlocks(ctx, true); err != nil {
			return errors.Wrap(err, "could not save initial sync blocks")
		}
	}
	return nil
}

// isImportedBlock recognizes accepted blocks, including ancestors pruned by
// finalization. The caller must hold the forkchoice lock. Use the store's
// checkpoint ancestry because its persistence can lag behind finalization and
// the DB's finalized index also includes forks in the latest finalized epoch.
func (s *Service) isImportedBlock(ctx context.Context, root [32]byte, slot primitives.Slot) (bool, error) {
	if s.cfg.ForkChoiceStore.HasNode(root) {
		return true, nil
	}
	finalized := s.cfg.ForkChoiceStore.FinalizedCheckpoint()
	finalizedSlot, err := slots.EpochStart(finalized.Epoch)
	if err != nil {
		return false, err
	}
	if slot > finalizedSlot {
		return false, nil
	}
	ancestor, err := s.ancestorByDB(ctx, s.ensureRootNotZeros(finalized.Root), slot)
	if err != nil {
		return false, errors.Wrap(err, "could not check finalized block ancestry")
	}
	return ancestor == root, nil
}

// verifyBlkFinalizedSlot validates input block is not less than or equal
// to current finalized slot.
// The caller must hold the forkchoice lock.
func (s *Service) verifyBlkFinalizedSlot(b interfaces.ReadOnlyBeaconBlock) error {
	finalized := s.cfg.ForkChoiceStore.FinalizedCheckpoint()
	finalizedSlot, err := slots.EpochStart(finalized.Epoch)
	if err != nil {
		return err
	}
	if finalizedSlot >= b.Slot() {
		err = fmt.Errorf("block is equal or earlier than finalized block, slot %d < slot %d", b.Slot(), finalizedSlot)
		return invalidBlock{error: err}
	}
	return nil
}

// updateCheckpoints reconciles accepted forkchoice checkpoints with the DB.
// Blocks and ticks can both advance them. The caller must hold the forkchoice
// write lock. The result reports whether persisted finality advanced, even if
// its separate execution-validation marker could not be saved.
func (s *Service) updateCheckpoints(ctx context.Context) (bool, error) {
	justified := s.cfg.ForkChoiceStore.JustifiedCheckpoint()
	savedJustified, err := s.cfg.BeaconDB.JustifiedCheckpoint(ctx)
	if err != nil {
		return false, err
	}
	if justified.Epoch > savedJustified.Epoch {
		if err := s.cfg.BeaconDB.SaveJustifiedCheckpoint(ctx, &qrysmpb.Checkpoint{Epoch: justified.Epoch, Root: justified.Root[:]}); err != nil {
			return false, err
		}
	}
	finalized := s.cfg.ForkChoiceStore.FinalizedCheckpoint()
	return s.updateFinalized(ctx, &qrysmpb.Checkpoint{Epoch: finalized.Epoch, Root: finalized.Root[:]})
}

// updateFinalized persists finality and migrates old states to cold storage.
// Validation can advance independently, including at unchanged finality. The
// caller must hold the forkchoice lock. The result reports new persisted
// finality even when updating its execution-validation marker fails.
func (s *Service) updateFinalized(ctx context.Context, cp *qrysmpb.Checkpoint) (bool, error) {
	ctx, span := trace.StartSpan(ctx, "blockChain.updateFinalized")
	defer span.End()

	currentFinalized, err := s.cfg.BeaconDB.FinalizedCheckpoint(ctx)
	if err != nil {
		return false, err
	}
	if cp.Epoch <= currentFinalized.Epoch {
		// Also retry a deferred check when finality is unchanged, for example
		// after a cancelled request or a temporary checkpoint lookup failure.
		if err := s.verifyWeakSubjectivity(ctx, currentFinalized.Epoch); err != nil {
			return false, err
		}
		return false, s.updateLastValidatedCheckpoint(ctx, currentFinalized)
	}

	// Blocks need to be saved so that we can retrieve finalized block from
	// DB when migrating states.
	if err := s.saveInitSyncBlocks(ctx, true); err != nil {
		return false, err
	}

	if err := s.cfg.BeaconDB.SaveFinalizedCheckpoint(ctx, cp); err != nil {
		return false, err
	}
	if s.checkpointStateCache != nil {
		s.checkpointStateCache.EvictUpTo(cp.Epoch)
	}

	// Finality is durable now. Start migration regardless of a later failure
	// to save its validation marker: retries at this epoch take the path above.
	fRoot := bytesutil.ToBytes32(cp.Root)
	go func() {
		// We do not pass in the parent context from the method as this method call
		// is meant to be asynchronous and run in the background rather than being
		// tied to the execution of a block.
		if err := s.cfg.StateGen.MigrateToCold(s.ctx, fRoot); err != nil {
			log.WithError(err).Error("could not migrate to cold")
		}
	}()
	// Finality can advance in gossip imports and slot ticks as well as batches.
	// Check before the separate validation-marker write, whose failure must not
	// suppress enforcement of the configured trust anchor.
	if err := s.verifyWeakSubjectivity(ctx, cp.Epoch); err != nil {
		return true, err
	}
	return true, s.updateLastValidatedCheckpoint(ctx, cp)
}

// updateLastValidatedCheckpoint persists execution validation of a saved
// finalized checkpoint without repeating finalization side effects. The caller
// must hold the forkchoice lock.
func (s *Service) updateLastValidatedCheckpoint(ctx context.Context, cp *qrysmpb.Checkpoint) error {
	// Genesis is the fallback validation checkpoint, so epoch zero cannot
	// advance the persisted marker.
	if cp.Epoch == 0 {
		return nil
	}
	optimistic, err := s.cfg.ForkChoiceStore.IsOptimistic(bytesutil.ToBytes32(cp.Root))
	if errors.Is(err, doublylinkedtree.ErrNilNode) {
		return nil
	}
	if err != nil {
		return err
	}
	if optimistic {
		return nil
	}
	validated, err := s.cfg.BeaconDB.LastValidatedCheckpoint(ctx)
	if err != nil {
		return err
	}
	if cp.Epoch <= validated.Epoch {
		return nil
	}
	return s.cfg.BeaconDB.SaveLastValidatedCheckpoint(ctx, cp)
}

// This retrieves an ancestor root using DB. The look up is recursively looking up DB. Slower than `ancestorByForkChoiceStore`.
func (s *Service) ancestorByDB(ctx context.Context, r [32]byte, slot primitives.Slot) (root [32]byte, err error) {
	ctx, span := trace.StartSpan(ctx, "blockChain.ancestorByDB")
	defer span.End()

	root = [32]byte{}
	// Stop recursive ancestry lookup if context is cancelled.
	if ctx.Err() != nil {
		err = ctx.Err()
		return
	}

	signed, err := s.getBlock(ctx, r)
	if err != nil {
		return root, err
	}
	b := signed.Block()
	if b.Slot() == slot || b.Slot() < slot {
		return r, nil
	}

	return s.ancestorByDB(ctx, b.ParentRoot(), slot)
}

// This retrieves missing blocks from DB (ie. the blocks that couldn't be received over sync) and inserts them to fork choice store.
// This is useful for block tree visualizer and additional vote accounting.
func (s *Service) fillInForkChoiceMissingBlocks(ctx context.Context, blk interfaces.ReadOnlyBeaconBlock,
	fCheckpoint, jCheckpoint *qrysmpb.Checkpoint) error {
	if fCheckpoint.Epoch > jCheckpoint.Epoch {
		return ErrInvalidCheckpointArgs
	}
	pendingNodes := make([]*forkchoicetypes.BlockAndCheckpoints, 0)

	// Fork choice only matters from last finalized slot.
	finalized := s.cfg.ForkChoiceStore.FinalizedCheckpoint()
	fSlot, err := slots.EpochStart(finalized.Epoch)
	if err != nil {
		return err
	}
	root := blk.ParentRoot()
	// As long as parent node is not in fork choice store, and parent node is in DB.
	for !s.cfg.ForkChoiceStore.HasNode(root) && s.cfg.BeaconDB.HasBlock(ctx, root) {
		b, err := s.getBlock(ctx, root)
		if err != nil {
			return err
		}
		if b.Block().Slot() <= fSlot {
			break
		}
		roblock, err := consensus_blocks.NewROBlockWithRoot(b, root)
		if err != nil {
			return err
		}
		root = b.Block().ParentRoot()
		args := &forkchoicetypes.BlockAndCheckpoints{Block: roblock,
			JustifiedCheckpoint: jCheckpoint,
			FinalizedCheckpoint: fCheckpoint}
		pendingNodes = append(pendingNodes, args)
	}
	if len(pendingNodes) == 0 {
		return nil
	}
	if root != s.ensureRootNotZeros(finalized.Root) && !s.cfg.ForkChoiceStore.HasNode(root) {
		return ErrNotDescendantOfFinalized
	}
	slices.Reverse(pendingNodes)
	return s.restoreForkchoiceChain(ctx, pendingNodes)
}

// inserts finalized deposits into our finalized deposit trie, needs to be
// called in the background
func (s *Service) insertFinalizedDeposits(ctx context.Context, fRoot [32]byte) {
	ctx, span := trace.StartSpan(ctx, "blockChain.insertFinalizedDeposits")
	defer span.End()
	startTime := time.Now()

	// Update deposit cache.
	finalizedState, err := s.cfg.StateGen.StateByRoot(ctx, fRoot)
	if err != nil {
		log.WithError(err).Error("could not fetch finalized state")
		return
	}
	// We update the cache up to the last deposit index in the finalized block's state.
	// We can be confident that these deposits will be included in some block
	// because the execution follow distance makes such long-range reorgs extremely unlikely.
	executionDepositIndex, err := mathutil.Int(finalizedState.ExecutionDepositIndex())
	if err != nil {
		log.WithError(err).Error("could not cast execution deposit index")
		return
	}
	// The deposit index in the state is always the index of the next deposit
	// to be included(rather than the last one to be processed). This was most likely
	// done as the state cannot represent signed integers.
	finalizedExecutionDepIdx := executionDepositIndex - 1
	if err = s.cfg.DepositCache.InsertFinalizedDeposits(ctx, int64(finalizedExecutionDepIdx), common.BytesToHash512(finalizedState.ExecutionData().BlockHash),
		0 /* Setting a zero value as we have no access to block height */); err != nil {
		log.WithError(err).Error("could not insert finalized deposits")
		return
	}
	// Deposit proofs are only used during state transition and can be safely removed to save space.
	if err = s.cfg.DepositCache.PruneProofs(ctx, int64(finalizedExecutionDepIdx)); err != nil {
		log.WithError(err).Error("could not prune deposit proofs")
	}
	// Prune deposits which have already been finalized, the below method prunes all pending deposits (non-inclusive) up
	// to the provided execution deposit index.
	s.cfg.DepositCache.PrunePendingDeposits(ctx, int64(executionDepositIndex)) // lint:ignore uintcast -- Deposit index should not exceed int64 in your lifetime.

	log.WithField("duration", time.Since(startTime).String()).Debugf("Finalized deposit insertion completed at index %d", finalizedExecutionDepIdx)
}

// This ensures that the input root defaults to using genesis root instead of zero hashes. This is needed for handling
// fork choice justification routine.
func (s *Service) ensureRootNotZeros(root [32]byte) [32]byte {
	if root == params.BeaconConfig().ZeroHash {
		return s.originBlockRoot
	}
	return root
}
