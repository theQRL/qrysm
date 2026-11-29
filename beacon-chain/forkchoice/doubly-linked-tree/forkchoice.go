package doublylinkedtree

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/theQRL/qrysm/beacon-chain/forkchoice"
	forkchoicetypes "github.com/theQRL/qrysm/beacon-chain/forkchoice/types"
	"github.com/theQRL/qrysm/beacon-chain/state"
	"github.com/theQRL/qrysm/config/features"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	consensus_blocks "github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	qrlpb "github.com/theQRL/qrysm/proto/qrl/v1"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/time/slots"
	"go.opencensus.io/trace"
)

// New initializes a new fork choice store.
func New() *ForkChoice {
	s := &Store{
		justifiedCheckpoint:           &forkchoicetypes.Checkpoint{},
		unrealizedJustifiedCheckpoint: &forkchoicetypes.Checkpoint{},
		unrealizedFinalizedCheckpoint: &forkchoicetypes.Checkpoint{},
		prevJustifiedCheckpoint:       &forkchoicetypes.Checkpoint{},
		finalizedCheckpoint:           &forkchoicetypes.Checkpoint{},
		proposerBoostRoot:             [32]byte{},
		nodeByRoot:                    make(map[[fieldparams.RootLength]byte]*Node),
		nodeByPayload:                 make(map[[fieldparams.ExecutionBlockHashLength]byte]*Node),
		slashedIndices:                make(map[primitives.ValidatorIndex]bool),
		receivedBlocksLastEpoch:       [fieldparams.SlotsPerEpoch]primitives.Slot{},
	}

	b := make([]uint64, 0)
	v := make([]Vote, 0)
	return &ForkChoice{store: s, balances: b, votes: v}
}

// NodeCount returns the current number of nodes in the Store.
func (f *ForkChoice) NodeCount() int {
	return len(f.store.nodeByRoot)
}

// Head returns the head root from fork choice store.
// It realizes pending epoch transitions, computes validator balance changes,
// then recalculates the block tree from leaves to root.
func (f *ForkChoice) Head(
	ctx context.Context,
) ([32]byte, error) {
	ctx, span := trace.StartSpan(ctx, "doublyLinkedForkchoice.Head")
	defer span.End()

	calledHeadCount.Inc()

	// Proposal requests can run before the slot ticker. Advance checkpoints
	// and their balances before weighting the tree or selecting its head.
	currentSlot := slots.CurrentSlot(f.store.genesisTime)
	if err := f.NewSlot(ctx, currentSlot); err != nil {
		return [32]byte{}, errors.Wrap(err, "could not process new slot")
	}

	if err := f.updateBalances(); err != nil {
		return [32]byte{}, errors.Wrap(err, "could not update balances")
	}

	if err := f.applyProposerBoostScore(); err != nil {
		return [32]byte{}, errors.Wrap(err, "could not apply proposer boost score")
	}

	if err := f.store.treeRootNode.applyWeightChanges(ctx); err != nil {
		return [32]byte{}, errors.Wrap(err, "could not apply weight changes")
	}

	jc := f.JustifiedCheckpoint()
	fc := f.FinalizedCheckpoint()
	currentEpoch := slots.ToEpoch(currentSlot)
	if err := f.store.treeRootNode.updateBestDescendant(ctx, jc.Epoch, fc.Epoch, currentEpoch); err != nil {
		return [32]byte{}, errors.Wrap(err, "could not update best descendant")
	}
	return f.store.head(ctx)
}

// ProcessAttestation processes attestation for vote accounting, it iterates around validator indices
// and update their votes accordingly.
func (f *ForkChoice) ProcessAttestation(ctx context.Context, validatorIndices []uint64, blockRoot [32]byte, targetEpoch primitives.Epoch) {
	_, span := trace.StartSpan(ctx, "doublyLinkedForkchoice.ProcessAttestation")
	defer span.End()

	for _, index := range validatorIndices {
		// Validator indices will grow the vote cache.
		for index >= uint64(len(f.votes)) {
			f.votes = append(f.votes, Vote{currentRoot: params.BeaconConfig().ZeroHash, nextRoot: params.BeaconConfig().ZeroHash})
		}

		// Newly allocated vote if the root fields are untouched.
		newVote := f.votes[index].nextRoot == params.BeaconConfig().ZeroHash &&
			f.votes[index].currentRoot == params.BeaconConfig().ZeroHash

		// Vote gets updated if it's newly allocated or high target epoch.
		if newVote || targetEpoch > f.votes[index].nextEpoch {
			f.votes[index].nextEpoch = targetEpoch
			f.votes[index].nextRoot = blockRoot
		}
	}

	processedAttestationCount.Inc()
}

// InsertNode processes a new block by inserting it to the fork choice store.
func (f *ForkChoice) InsertNode(ctx context.Context, state state.BeaconState, roblock consensus_blocks.ROBlock) error {
	ctx, span := trace.StartSpan(ctx, "doublyLinkedForkchoice.InsertNode")
	defer span.End()

	jc := state.CurrentJustifiedCheckpoint()
	if jc == nil {
		return errInvalidNilCheckpoint
	}
	justifiedEpoch := jc.Epoch
	fc := state.FinalizedCheckpoint()
	if fc == nil {
		return errInvalidNilCheckpoint
	}
	finalizedEpoch := fc.Epoch
	node, err := f.store.insert(ctx, roblock, justifiedEpoch, finalizedEpoch)
	if err != nil {
		return err
	}

	jc, fc = f.store.pullTips(state, node, jc, fc)
	if err := f.updateCheckpoints(ctx, jc, fc); err != nil {
		_, remErr := f.store.removeNode(context.WithoutCancel(ctx), node)
		if remErr != nil {
			log.WithError(remErr).Error("Could not remove node")
		}
		return errors.Wrap(err, "could not update checkpoints")
	}
	return nil
}

// updateCheckpoints update the checkpoints when inserting a new node.
func (f *ForkChoice) updateCheckpoints(ctx context.Context, jc, fc *qrysmpb.Checkpoint) error {
	var plan *pruningPlan
	var finalized *forkchoicetypes.Checkpoint
	if fc.Epoch > f.store.finalizedCheckpoint.Epoch {
		finalized = &forkchoicetypes.Checkpoint{Epoch: fc.Epoch, Root: bytesutil.ToBytes32(fc.Root)}
		var err error
		plan, err = f.store.preparePrune(ctx, finalized)
		if err != nil {
			return err
		}
	}
	if jc.Epoch > f.store.justifiedCheckpoint.Epoch {
		jcRoot := bytesutil.ToBytes32(jc.Root)
		if err := f.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{Epoch: jc.Epoch, Root: jcRoot}); err != nil {
			return err
		}
	}
	// Checkpoint balance reads and pruning preparation have succeeded. Finish
	// the checkpoint and tree changes together, without another failure point.
	if plan != nil {
		f.store.finalizedCheckpoint = finalized
		f.store.applyPrune(plan)
	}
	return nil
}

// HasNode returns true if the node exists in fork choice store,
// false else wise.
func (f *ForkChoice) HasNode(root [32]byte) bool {
	_, ok := f.store.nodeByRoot[root]
	return ok
}

// IsCanonical returns true if the given root is the selected head or one of its ancestors.
func (f *ForkChoice) IsCanonical(root [32]byte) bool {
	node, ok := f.store.nodeByRoot[root]
	if !ok || node == nil {
		return false
	}

	// Best descendants are computed across the whole tree, but head selection
	// starts at the justified checkpoint. An ancestor of that checkpoint may
	// have a best descendant on a different branch, so follow the selected head.
	for ancestor := f.store.headNode; ancestor != nil && ancestor.slot >= node.slot; ancestor = ancestor.parent {
		if ancestor == node {
			return true
		}
	}
	return false
}

// IsOptimistic returns true if the given root has been optimistically synced.
func (f *ForkChoice) IsOptimistic(root [32]byte) (bool, error) {
	if f.store.allTipsAreInvalid {
		return true, nil
	}

	node, ok := f.store.nodeByRoot[root]
	if !ok || node == nil {
		return true, ErrNilNode
	}

	return node.optimistic, nil
}

// AncestorRoot returns the ancestor root of input block root at a given slot.
func (f *ForkChoice) AncestorRoot(ctx context.Context, root [32]byte, slot primitives.Slot) ([32]byte, error) {
	ctx, span := trace.StartSpan(ctx, "doublyLinkedForkchoice.AncestorRoot")
	defer span.End()

	node, ok := f.store.nodeByRoot[root]
	if !ok || node == nil {
		return [32]byte{}, errors.Wrap(ErrNilNode, "could not determine ancestor root")
	}

	n := node
	for n != nil && n.slot > slot {
		if ctx.Err() != nil {
			return [32]byte{}, ctx.Err()
		}
		n = n.parent
	}

	if n == nil {
		return [32]byte{}, errors.Wrap(ErrNilNode, "could not determine ancestor root")
	}

	return n.root, nil
}

// IsViableForCheckpoint returns whether the root passed is a checkpoint root for any
// known chain in forkchoice.
func (f *ForkChoice) IsViableForCheckpoint(cp *forkchoicetypes.Checkpoint) (bool, error) {
	node, ok := f.store.nodeByRoot[cp.Root]
	if !ok || node == nil {
		return false, nil
	}
	epochStart, err := slots.EpochStart(cp.Epoch)
	if err != nil {
		return false, err
	}
	if node.slot > epochStart {
		return false, nil
	}

	if len(node.children) == 0 {
		return true, nil
	}
	if node.slot == epochStart {
		return true, nil
	}
	if !features.Get().DisableLastEpochTargets {
		// Allow any node from the checkpoint epoch - 1 to be viable.
		nodeEpoch := slots.ToEpoch(node.slot)
		if nodeEpoch+1 == cp.Epoch {
			return true, nil
		}
	}
	for _, child := range node.children {
		if child.slot > epochStart {
			return true, nil
		}
	}
	return false, nil
}

// updateBalances updates the balances that directly voted for each block taking into account the
// validators' latest votes.
func (f *ForkChoice) updateBalances() error {
	newBalances := f.justifiedBalances
	zHash := params.BeaconConfig().ZeroHash

	for index, vote := range f.votes {
		// Skip if validator has been slashed
		if f.store.slashedIndices[primitives.ValidatorIndex(index)] {
			continue
		}
		// Skip if validator has never voted for current root and next root (i.e. if the
		// votes are zero hash aka genesis block), there's nothing to compute.
		if vote.currentRoot == zHash && vote.nextRoot == zHash {
			continue
		}

		oldBalance := uint64(0)
		newBalance := uint64(0)
		// If the validator index did not exist in `f.balances` or
		// `newBalances` list above, the balance is just 0.
		if index < len(f.balances) {
			oldBalance = f.balances[index]
		}
		if index < len(newBalances) {
			newBalance = newBalances[index]
		}

		// Update only if the validator's balance or vote has changed.
		if vote.currentRoot != vote.nextRoot || oldBalance != newBalance {
			// Ignore the vote if the root is not in fork choice
			// store, that means we have not seen the block before.
			nextNode, ok := f.store.nodeByRoot[vote.nextRoot]
			if ok && vote.nextRoot != zHash {
				// Protection against nil node
				if nextNode == nil {
					return errors.Wrap(ErrNilNode, "could not update balances")
				}
				nextNode.balance += newBalance
			}

			currentNode, ok := f.store.nodeByRoot[vote.currentRoot]
			if ok && vote.currentRoot != zHash {
				// Protection against nil node
				if currentNode == nil {
					return errors.Wrap(ErrNilNode, "could not update balances")
				}
				if currentNode.balance < oldBalance {
					log.WithFields(logrus.Fields{
						"nodeRoot":                   fmt.Sprintf("%#x", bytesutil.Trunc(vote.currentRoot[:])),
						"oldBalance":                 oldBalance,
						"nodeBalance":                currentNode.balance,
						"nodeWeight":                 currentNode.weight,
						"proposerBoostRoot":          fmt.Sprintf("%#x", bytesutil.Trunc(f.store.proposerBoostRoot[:])),
						"previousProposerBoostRoot":  fmt.Sprintf("%#x", bytesutil.Trunc(f.store.previousProposerBoostRoot[:])),
						"previousProposerBoostScore": f.store.previousProposerBoostScore,
					}).Warning("node with invalid balance, setting it to zero")
					currentNode.balance = 0
				} else {
					currentNode.balance -= oldBalance
				}
			}
		}

		// Rotate the validator vote.
		f.votes[index].currentRoot = vote.nextRoot
	}
	f.balances = newBalances
	return nil
}

// Tips returns a list of possible heads from fork choice store, it returns the
// roots and the slots of the leaf nodes.
func (f *ForkChoice) Tips() ([][32]byte, []primitives.Slot) {
	return f.store.tips()
}

// ProposerBoost returns the proposerBoost of the store
func (f *ForkChoice) ProposerBoost() [fieldparams.RootLength]byte {
	return f.store.proposerBoost()
}

// SetOptimisticToValid sets the node with the given root as a fully validated node
func (f *ForkChoice) SetOptimisticToValid(ctx context.Context, root [fieldparams.RootLength]byte) error {
	node, ok := f.store.nodeByRoot[root]
	if !ok || node == nil {
		return errors.Wrap(ErrNilNode, "could not set node to valid")
	}
	return node.setNodeAndParentValidated(ctx)
}

// PreviousJustifiedCheckpoint of fork choice store.
func (f *ForkChoice) PreviousJustifiedCheckpoint() *forkchoicetypes.Checkpoint {
	return f.store.prevJustifiedCheckpoint
}

// JustifiedCheckpoint of fork choice store.
func (f *ForkChoice) JustifiedCheckpoint() *forkchoicetypes.Checkpoint {
	return f.store.justifiedCheckpoint
}

// FinalizedCheckpoint of fork choice store.
func (f *ForkChoice) FinalizedCheckpoint() *forkchoicetypes.Checkpoint {
	return f.store.finalizedCheckpoint
}

// SetOptimisticToInvalid removes a block with an invalid execution payload from fork choice store
func (f *ForkChoice) SetOptimisticToInvalid(ctx context.Context, root, parentRoot [fieldparams.RootLength]byte, payloadHash [fieldparams.ExecutionBlockHashLength]byte) ([][32]byte, error) {
	return f.store.setOptimisticToInvalid(ctx, root, parentRoot, payloadHash)
}

// InsertSlashedIndex adds the given slashed validator index to the
// store-tracked list. Votes from these validators are not accounted for
// in forkchoice.
func (f *ForkChoice) InsertSlashedIndex(_ context.Context, index primitives.ValidatorIndex) {
	// return early if the index was already included:
	if f.store.slashedIndices[index] {
		return
	}
	f.store.slashedIndices[index] = true

	// Subtract last vote from this equivocating validator

	if index >= primitives.ValidatorIndex(len(f.balances)) {
		return
	}

	if index >= primitives.ValidatorIndex(len(f.votes)) {
		return
	}

	node, ok := f.store.nodeByRoot[f.votes[index].currentRoot]
	if !ok || node == nil {
		return
	}

	if node.balance < f.balances[index] {
		node.balance = 0
	} else {
		node.balance -= f.balances[index]
	}
}

// UpdateJustifiedCheckpoint sets the justified checkpoint to the given one
func (f *ForkChoice) UpdateJustifiedCheckpoint(ctx context.Context, jc *forkchoicetypes.Checkpoint) error {
	if jc == nil {
		return errInvalidNilCheckpoint
	}
	// A failed balance read must leave the checkpoint unchanged so the next
	// block or epoch transition can retry it with the matching balances.
	if err := f.updateJustifiedBalances(ctx, jc); err != nil {
		return errors.Wrap(err, "could not update justified balances")
	}
	f.store.prevJustifiedCheckpoint = f.store.justifiedCheckpoint
	f.store.justifiedCheckpoint = jc
	return nil
}

// UpdateFinalizedCheckpoint sets the finalized checkpoint to the given one
func (f *ForkChoice) UpdateFinalizedCheckpoint(fc *forkchoicetypes.Checkpoint) error {
	if fc == nil {
		return errInvalidNilCheckpoint
	}
	f.store.finalizedCheckpoint = fc
	// Cache the finalized payload hash now, before the node it resolves from
	// is removed by prune at finalization. Reading it later from nodeByRoot
	// can return [32]byte{} and silently suppress finality signalling to the
	// execution layer.
	if node, ok := f.store.nodeByRoot[fc.Root]; ok && node != nil {
		f.store.finalizedPayloadBlockHash = node.payloadHash
	}
	return nil
}

// CommonAncestor returns the common ancestor root and slot between the two block roots r1 and r2.
func (f *ForkChoice) CommonAncestor(ctx context.Context, r1 [32]byte, r2 [32]byte) ([32]byte, primitives.Slot, error) {
	ctx, span := trace.StartSpan(ctx, "doublyLinkedForkchoice.CommonAncestorRoot")
	defer span.End()

	n1, ok := f.store.nodeByRoot[r1]
	if !ok || n1 == nil {
		return [32]byte{}, 0, forkchoice.ErrUnknownCommonAncestor
	}

	// Do nothing if the input roots are the same.
	if r1 == r2 {
		return r1, n1.slot, nil
	}

	n2, ok := f.store.nodeByRoot[r2]
	if !ok || n2 == nil {
		return [32]byte{}, 0, forkchoice.ErrUnknownCommonAncestor
	}

	for {
		if ctx.Err() != nil {
			return [32]byte{}, 0, ctx.Err()
		}
		if n1.slot > n2.slot {
			n1 = n1.parent
			// Reaches the end of the tree and unable to find common ancestor.
			// This should not happen at runtime as the finalized
			// node has to be a common ancestor
			if n1 == nil {
				return [32]byte{}, 0, forkchoice.ErrUnknownCommonAncestor
			}
		} else {
			n2 = n2.parent
			// Reaches the end of the tree and unable to find common ancestor.
			if n2 == nil {
				return [32]byte{}, 0, forkchoice.ErrUnknownCommonAncestor
			}
		}
		if n1 == n2 {
			return n1.root, n1.slot, nil
		}
	}
}

// InsertChain inserts all nodes corresponding to blocks in the slice
// `blocks`. This slice must be ordered in increasing slot order and
// each consecutive entry must be a child of the previous one.
// The parent of the first block in this list must already be present in forkchoice.
func (f *ForkChoice) InsertChain(ctx context.Context, chain []*forkchoicetypes.BlockAndCheckpoints) error {
	// Backfilled ancestors can carry checkpoints whose roots occur later in
	// the chain. Keep that portion staged until all required roots are known.
	// On failure, preserve completed prefixes and roll back the staged suffix.
	var pending *Node
	defer func() {
		if pending != nil {
			if _, err := f.store.removeNode(context.WithoutCancel(ctx), pending); err != nil {
				log.WithError(err).Error("Could not remove failed batch nodes")
			}
		}
	}()
	var jc, fc, ujc, ufc *qrysmpb.Checkpoint
	var checkpointErr error
	currentEpoch := slots.ToEpoch(slots.CurrentSlot(f.store.genesisTime))
	for _, bcp := range chain {
		if bcp.JustifiedCheckpoint == nil || bcp.FinalizedCheckpoint == nil {
			return errInvalidNilCheckpoint
		}
		blockJC, blockFC := bcp.JustifiedCheckpoint, bcp.FinalizedCheckpoint
		uj, uf := bcp.UnrealizedJustifiedCheckpoint, bcp.UnrealizedFinalizedCheckpoint
		if uj == nil {
			uj = blockJC
		}
		if uf == nil {
			uf = blockFC
		}
		// Match pullTips: older blocks use their pulled-up voting source now,
		// while current-epoch observations are promoted at the next epoch tick.
		if slots.ToEpoch(bcp.Block.Block().Slot()) < currentEpoch {
			blockJC, blockFC = uj, uf
		}
		alreadyKnown := f.HasNode(bcp.Block.Root())
		node, err := f.store.insert(ctx,
			bcp.Block,
			blockJC.Epoch, blockFC.Epoch)
		if err != nil {
			return err
		}
		if !alreadyKnown {
			if pending == nil {
				pending = node
			}
			node.unrealizedJustifiedEpoch, node.unrealizedFinalizedEpoch = uj.Epoch, uf.Epoch
			node.unrealizedJustifiedRoot = bytesutil.ToBytes32(uj.Root)
			node.unrealizedFinalizedRoot = bytesutil.ToBytes32(uf.Root)
		}
		if jc == nil || blockJC.Epoch > jc.Epoch {
			jc = blockJC
		}
		if fc == nil || blockFC.Epoch > fc.Epoch {
			fc = blockFC
		}
		if ujc == nil || uj.Epoch > ujc.Epoch {
			ujc = uj
		}
		if ufc == nil || uf.Epoch > ufc.Epoch {
			ufc = uf
		}
		checkpointErr = f.checkpointRootsKnown(jc, fc)
		if checkpointErr == nil {
			checkpointErr = f.checkpointRootsKnown(ujc, ufc)
		}
		if checkpointErr != nil {
			continue
		}
		if err := f.updateCheckpoints(ctx, jc, fc); err != nil {
			return err
		}
		f.store.advanceUnrealizedCheckpoints(ujc, ufc)
		pending, jc, fc, ujc, ufc = nil, nil, nil, nil, nil
	}
	return checkpointErr
}

// checkpointRootsKnown checks roots required for advancing the checkpoints.
// Older checkpoints may already have been pruned from the store.
func (f *ForkChoice) checkpointRootsKnown(jc, fc *qrysmpb.Checkpoint) error {
	if root := bytesutil.ToBytes32(jc.Root); jc.Epoch > f.store.justifiedCheckpoint.Epoch && !f.HasNode(root) {
		return errors.WithMessage(errUnknownJustifiedRoot, fmt.Sprintf("%#x", root))
	}
	if root := bytesutil.ToBytes32(fc.Root); fc.Epoch > f.store.finalizedCheckpoint.Epoch && !f.HasNode(root) {
		return errors.WithMessage(errUnknownFinalizedRoot, fmt.Sprintf("%#x", root))
	}
	return nil
}

// SetGenesisTime sets the genesisTime tracked by forkchoice
func (f *ForkChoice) SetGenesisTime(genesisTime uint64) {
	f.store.genesisTime = genesisTime
}

// SetOriginRoot sets the genesis block root
func (f *ForkChoice) SetOriginRoot(root [32]byte) {
	f.store.originRoot = root
}

// CachedHeadRoot returns the last cached head root
func (f *ForkChoice) CachedHeadRoot() [32]byte {
	node := f.store.headNode
	if node == nil {
		return [32]byte{}
	}
	return f.store.headNode.root
}

// FinalizedPayloadBlockHash returns the hash of the payload at the finalized checkpoint.
// Reads from the Store cache because the node that resolves the root is pruned
// at finalization, so resolving via nodeByRoot at call time can race the prune
// and return zero (suppressing finality signalling to the execution layer).
func (f *ForkChoice) FinalizedPayloadBlockHash() [fieldparams.ExecutionBlockHashLength]byte {
	return f.store.finalizedPayloadBlockHash
}

// JustifiedPayloadBlockHash returns the hash of the payload at the justified checkpoint
func (f *ForkChoice) JustifiedPayloadBlockHash() [fieldparams.ExecutionBlockHashLength]byte {
	root := f.JustifiedCheckpoint().Root
	node, ok := f.store.nodeByRoot[root]
	if !ok || node == nil {
		// This should not happen
		return [fieldparams.ExecutionBlockHashLength]byte{}
	}
	return node.payloadHash
}

// UnrealizedJustifiedPayloadBlockHash returns the hash of the payload at the unrealized justified checkpoint
func (f *ForkChoice) UnrealizedJustifiedPayloadBlockHash() [fieldparams.ExecutionBlockHashLength]byte {
	root := f.store.unrealizedJustifiedCheckpoint.Root
	node, ok := f.store.nodeByRoot[root]
	if !ok || node == nil {
		// This should not happen
		return [fieldparams.ExecutionBlockHashLength]byte{}
	}
	return node.payloadHash
}

// ForkChoiceDump returns a full dump of forkchoice.
func (f *ForkChoice) ForkChoiceDump(ctx context.Context) (*qrlpb.ForkChoiceDump, error) {
	jc := &qrlpb.Checkpoint{
		Epoch: f.store.justifiedCheckpoint.Epoch,
		Root:  f.store.justifiedCheckpoint.Root[:],
	}
	ujc := &qrlpb.Checkpoint{
		Epoch: f.store.unrealizedJustifiedCheckpoint.Epoch,
		Root:  f.store.unrealizedJustifiedCheckpoint.Root[:],
	}
	fc := &qrlpb.Checkpoint{
		Epoch: f.store.finalizedCheckpoint.Epoch,
		Root:  f.store.finalizedCheckpoint.Root[:],
	}
	ufc := &qrlpb.Checkpoint{
		Epoch: f.store.unrealizedFinalizedCheckpoint.Epoch,
		Root:  f.store.unrealizedFinalizedCheckpoint.Root[:],
	}
	nodes := make([]*qrlpb.ForkChoiceNode, 0, f.NodeCount())
	var err error
	if f.store.treeRootNode != nil {
		nodes, err = f.store.treeRootNode.nodeTreeDump(ctx, nodes)
		if err != nil {
			return nil, err
		}
	}
	var headRoot [32]byte
	if f.store.headNode != nil {
		headRoot = f.store.headNode.root
	}
	resp := &qrlpb.ForkChoiceDump{
		JustifiedCheckpoint:           jc,
		UnrealizedJustifiedCheckpoint: ujc,
		FinalizedCheckpoint:           fc,
		UnrealizedFinalizedCheckpoint: ufc,
		ProposerBoostRoot:             f.store.proposerBoostRoot[:],
		PreviousProposerBoostRoot:     f.store.previousProposerBoostRoot[:],
		HeadRoot:                      headRoot[:],
		ForkChoiceNodes:               nodes,
	}
	return resp, nil
}

// SetBalancesByRooter sets the balanceByRoot handler in forkchoice
func (f *ForkChoice) SetBalancesByRooter(handler forkchoice.BalancesByRooter) {
	f.balancesByRoot = handler
}

// Weight returns the weight of the given root if found on the store
func (f *ForkChoice) Weight(root [32]byte) (uint64, error) {
	n, ok := f.store.nodeByRoot[root]
	if !ok || n == nil {
		return 0, ErrNilNode
	}
	return n.weight, nil
}

// updateJustifiedBalances updates the validator balances and the committee
// weight from the state of the given justified checkpoint.
func (f *ForkChoice) updateJustifiedBalances(ctx context.Context, jc *forkchoicetypes.Checkpoint) error {
	jb, err := f.balancesByRoot(ctx, jc)
	if err != nil {
		return errors.Wrap(err, "could not get justified balances")
	}
	if jb == nil {
		return errors.New("nil justified balances")
	}
	f.justifiedBalances = jb.Balances
	f.numActiveValidators = 0
	for _, val := range jb.Balances {
		if val > 0 {
			f.numActiveValidators++
		}
	}
	// Proposer boost and the late-block reorg thresholds are fractions of the
	// total active balance, which keeps counting slashed validators until they
	// exit. Only vote weights exclude them.
	f.store.committeeWeight = jb.TotalActiveBalance / uint64(params.BeaconConfig().SlotsPerEpoch)
	return nil
}

// Slot returns the slot of the given root if it's known to forkchoice
func (f *ForkChoice) Slot(root [32]byte) (primitives.Slot, error) {
	n, ok := f.store.nodeByRoot[root]
	if !ok || n == nil {
		return 0, ErrNilNode
	}
	return n.slot, nil
}

// TargetRootForEpoch returns the target root for the given epoch on the chain
// containing the passed root. If the requested epoch is greater than the
// node's own epoch, the node's own root is returned (the node has not yet
// produced a target for that future epoch). Otherwise the most recent
// ancestor whose slot is at or before the start of the requested epoch is
// returned, which is the canonical target root for that epoch on this chain.
func (f *ForkChoice) TargetRootForEpoch(root [32]byte, epoch primitives.Epoch) ([32]byte, error) {
	n, ok := f.store.nodeByRoot[root]
	if !ok || n == nil {
		return [32]byte{}, ErrNilNode
	}
	if epoch > slots.ToEpoch(n.slot) {
		return n.root, nil
	}
	epochStart, err := slots.EpochStart(epoch)
	if err != nil {
		return [32]byte{}, err
	}
	cur := n
	for cur != nil && cur.slot > epochStart {
		cur = cur.parent
	}
	if cur == nil {
		return [32]byte{}, ErrNilNode
	}
	return cur.root, nil
}
