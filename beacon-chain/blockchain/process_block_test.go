package blockchain

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/errors"
	logTest "github.com/sirupsen/logrus/hooks/test"
	blockchainTesting "github.com/theQRL/qrysm/beacon-chain/blockchain/testing"
	"github.com/theQRL/qrysm/beacon-chain/core/blocks"
	statefeed "github.com/theQRL/qrysm/beacon-chain/core/feed/state"
	"github.com/theQRL/qrysm/beacon-chain/core/helpers"
	"github.com/theQRL/qrysm/beacon-chain/core/signing"
	"github.com/theQRL/qrysm/beacon-chain/core/transition"
	"github.com/theQRL/qrysm/beacon-chain/db"
	testDB "github.com/theQRL/qrysm/beacon-chain/db/testing"
	"github.com/theQRL/qrysm/beacon-chain/execution"
	mockExecution "github.com/theQRL/qrysm/beacon-chain/execution/testing"
	"github.com/theQRL/qrysm/beacon-chain/forkchoice"
	doublylinkedtree "github.com/theQRL/qrysm/beacon-chain/forkchoice/doubly-linked-tree"
	forkchoicetypes "github.com/theQRL/qrysm/beacon-chain/forkchoice/types"
	"github.com/theQRL/qrysm/beacon-chain/state"
	"github.com/theQRL/qrysm/beacon-chain/state/stategen"
	"github.com/theQRL/qrysm/config/features"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	consensusblocks "github.com/theQRL/qrysm/consensus-types/blocks"
	payloadattribute "github.com/theQRL/qrysm/consensus-types/payload-attribute"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	enginev1 "github.com/theQRL/qrysm/proto/engine/v1"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/runtime/version"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
	qrysmTime "github.com/theQRL/qrysm/time"
)

func TestStore_OnBlockBatch(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	st, keys := util.DeterministicGenesisStateZond(t, 64)
	service.genesisTime = time.Unix(int64(st.GenesisTime()), 0)
	require.NoError(t, service.saveGenesisData(ctx, st))
	bState := st.Copy()

	var blks []consensusblocks.ROBlock
	for i := 1; i < 386; i++ {
		b, err := util.GenerateFullBlockZond(bState, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		bState, err = transition.ExecuteStateTransition(ctx, bState, wsb)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		require.NoError(t, service.saveInitSyncBlock(ctx, root, wsb))
		wsb, err = consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		rwsb, err := consensusblocks.NewROBlock(wsb)
		require.NoError(t, err)
		blks = append(blks, rwsb)
	}
	err := service.onBlockBatch(ctx, blks)
	require.NoError(t, err)
	jcp := service.CurrentJustifiedCheckpt()
	jroot := bytesutil.ToBytes32(jcp.Root)
	require.Equal(t, blks[255].Root(), jroot)
	require.Equal(t, primitives.Epoch(2), service.cfg.ForkChoiceStore.JustifiedCheckpoint().Epoch)
}

func TestStore_OnBlockBatch_NotifyNewPayload(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	st, keys := util.DeterministicGenesisStateZond(t, 64)
	require.NoError(t, service.saveGenesisData(ctx, st))
	bState := st.Copy()

	var blks []consensusblocks.ROBlock
	blkCount := 4
	// for i := 0; i <= blkCount; i++ {
	for i := 1; i <= blkCount+1; i++ {
		b, err := util.GenerateFullBlockZond(bState, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		bState, err = transition.ExecuteStateTransition(ctx, bState, wsb)
		require.NoError(t, err)
		rwsb, err := consensusblocks.NewROBlock(wsb)
		require.NoError(t, err)
		require.NoError(t, service.saveInitSyncBlock(ctx, rwsb.Root(), wsb))
		blks = append(blks, rwsb)
	}
	require.NoError(t, service.onBlockBatch(ctx, blks))
}

func TestCachedPreState_CanGetFromStateSummary(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB := tr.ctx, tr.db

	st, keys := util.DeterministicGenesisStateZond(t, 64)
	require.NoError(t, service.saveGenesisData(ctx, st))
	b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(1))
	require.NoError(t, err)
	root, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb, err := consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	require.NoError(t, beaconDB.SaveBlock(ctx, wsb))

	require.NoError(t, service.cfg.BeaconDB.SaveStateSummary(ctx, &qrysmpb.StateSummary{Slot: 1, Root: root[:]}))
	require.NoError(t, service.cfg.StateGen.SaveState(ctx, root, st))
	require.NoError(t, service.verifyBlkPreState(ctx, wsb.Block()))
}

func TestFillForkChoiceMissingBlocks_NewerFinalization(t *testing.T) {
	for _, failRead := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "balance read failure"}[failRead], func(t *testing.T) {
			ctx := context.Background()
			beaconDB := testDB.SetupDB(t)
			fcs := doublylinkedtree.New()
			e := params.BeaconConfig().SlotsPerEpoch
			fcs.SetGenesisTime(uint64(time.Now().Unix()) - uint64(4*e)*params.BeaconConfig().SecondsPerSlot - 30)
			attempts := 0
			readErr := errors.New("temporary balance read failure")
			fcs.SetBalancesByRooter(func(context.Context, *forkchoicetypes.Checkpoint) (*forkchoicetypes.JustifiedBalances, error) {
				attempts++
				if failRead && attempts == 1 {
					return nil, readErr
				}
				return &forkchoicetypes.JustifiedBalances{}, nil
			})
			genesis := [32]byte{'g'}
			z := &qrysmpb.Checkpoint{Root: make([]byte, 32)}
			st, block, err := prepareForkchoiceState(ctx, 0, genesis, [32]byte{}, [32]byte{}, z, z)
			require.NoError(t, err)
			require.NoError(t, fcs.InsertNode(ctx, st, block))
			s := &Service{ctx: ctx, cfg: &config{BeaconDB: beaconDB, ForkChoiceStore: fcs}, originBlockRoot: genesis}
			parent := genesis
			roots := make([][32]byte, 0, 4)
			for _, slot := range []primitives.Slot{1, e, 2 * e, 3 * e} {
				b := util.NewBeaconBlockZond()
				b.Block.Slot = slot
				b.Block.ParentRoot = parent[:]
				signed := util.SaveBlock(t, ctx, beaconDB, b)
				parent, err = signed.Block().HashTreeRoot()
				require.NoError(t, err)
				roots = append(roots, parent)
			}
			b := util.NewBeaconBlockZond()
			b.Block.Slot = 4 * e
			b.Block.ParentRoot = parent[:]
			incoming, err := consensusblocks.NewSignedBeaconBlock(b)
			require.NoError(t, err)
			jc := &qrysmpb.Checkpoint{Epoch: 2, Root: roots[2][:]}
			fc := &qrysmpb.Checkpoint{Epoch: 1, Root: roots[1][:]}
			if failRead {
				require.ErrorIs(t, s.fillInForkChoiceMissingBlocks(ctx, incoming.Block(), fc, jc), readErr)
				require.Equal(t, primitives.Epoch(0), fcs.FinalizedCheckpoint().Epoch)
				require.Equal(t, primitives.Epoch(0), fcs.JustifiedCheckpoint().Epoch)
				require.Equal(t, 1, fcs.NodeCount())
			}
			require.NoError(t, s.fillInForkChoiceMissingBlocks(ctx, incoming.Block(), fc, jc))
			require.NoError(t, s.fillInForkChoiceMissingBlocks(ctx, incoming.Block(), fc, jc))
			require.Equal(t, 3, fcs.NodeCount())
			require.DeepEqual(t, &forkchoicetypes.Checkpoint{Epoch: 2, Root: roots[2]}, fcs.JustifiedCheckpoint())
			require.DeepEqual(t, &forkchoicetypes.Checkpoint{Epoch: 1, Root: roots[1]}, fcs.FinalizedCheckpoint())
			head, err := fcs.Head(ctx)
			require.NoError(t, err)
			require.Equal(t, roots[3], head)
		})
	}
}

func TestFillForkChoiceMissingBlocks_CanSave(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB := tr.ctx, tr.db

	st, _ := util.DeterministicGenesisStateZond(t, 64)
	require.NoError(t, service.saveGenesisData(ctx, st))

	roots, err := blockTree1(t, beaconDB, service.originBlockRoot[:])
	require.NoError(t, err)
	beaconState, _ := util.DeterministicGenesisStateZond(t, 32)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = 9
	blk.Block.ParentRoot = roots[8]
	wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)

	// save invalid block at slot 0 because doubly linked tree enforces that
	// the parent of the last block inserted is the tree node.
	fcp := &qrysmpb.Checkpoint{Epoch: 0, Root: service.originBlockRoot[:]}
	r0 := bytesutil.ToBytes32(roots[0])
	st, blkRoot, err := prepareForkchoiceState(ctx, 0, r0, service.originBlockRoot, [32]byte{}, fcp, fcp)
	require.NoError(t, err)
	require.NoError(t, service.cfg.ForkChoiceStore.InsertNode(ctx, st, blkRoot))
	fcp2 := &forkchoicetypes.Checkpoint{Epoch: 0, Root: r0}
	require.NoError(t, service.cfg.ForkChoiceStore.UpdateFinalizedCheckpoint(fcp2))

	err = service.fillInForkChoiceMissingBlocks(
		context.Background(), wsb.Block(), beaconState.FinalizedCheckpoint(), beaconState.CurrentJustifiedCheckpoint())
	require.NoError(t, err)

	// 5 nodes from the block tree 1. B0 - B3 - B4 - B6 - B8
	// plus 1 node for genesis block root.
	assert.Equal(t, 6, service.cfg.ForkChoiceStore.NodeCount(), "Miss match nodes")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(service.originBlockRoot), "Didn't save node")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(r0), "Didn't save node")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(bytesutil.ToBytes32(roots[3])), "Didn't save node")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(bytesutil.ToBytes32(roots[4])), "Didn't save node")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(bytesutil.ToBytes32(roots[6])), "Didn't save node")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(bytesutil.ToBytes32(roots[8])), "Didn't save node")
}

func TestFillForkChoiceMissingBlocks_RootsMatch(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB := tr.ctx, tr.db

	st, _ := util.DeterministicGenesisStateZond(t, 64)
	require.NoError(t, service.saveGenesisData(ctx, st))

	roots, err := blockTree1(t, beaconDB, service.originBlockRoot[:])
	require.NoError(t, err)

	beaconState, _ := util.DeterministicGenesisStateZond(t, 32)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = 9
	blk.Block.ParentRoot = roots[8]

	wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)

	// save invalid block at slot 0 because doubly linked tree enforces that
	// the parent of the last block inserted is the tree node.
	fcp := &qrysmpb.Checkpoint{Epoch: 0, Root: service.originBlockRoot[:]}
	r0 := bytesutil.ToBytes32(roots[0])
	st, blkRoot, err := prepareForkchoiceState(ctx, 0, r0, service.originBlockRoot, [32]byte{}, fcp, fcp)
	require.NoError(t, err)
	require.NoError(t, service.cfg.ForkChoiceStore.InsertNode(ctx, st, blkRoot))
	fcp2 := &forkchoicetypes.Checkpoint{Epoch: 0, Root: r0}
	require.NoError(t, service.cfg.ForkChoiceStore.UpdateFinalizedCheckpoint(fcp2))

	err = service.fillInForkChoiceMissingBlocks(
		context.Background(), wsb.Block(), beaconState.FinalizedCheckpoint(), beaconState.CurrentJustifiedCheckpoint())
	require.NoError(t, err)

	// 5 nodes from the block tree 1. B0 - B3 - B4 - B6 - B8
	// plus the origin block root
	assert.Equal(t, 6, service.cfg.ForkChoiceStore.NodeCount(), "Miss match nodes")
	// Ensure all roots and their respective blocks exist.
	wantedRoots := [][]byte{roots[0], roots[3], roots[4], roots[6], roots[8]}
	for i, rt := range wantedRoots {
		assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(bytesutil.ToBytes32(rt)), fmt.Sprintf("Didn't save node: %d", i))
		assert.Equal(t, true, service.cfg.BeaconDB.HasBlock(context.Background(), bytesutil.ToBytes32(rt)))
	}
}

func TestFillForkChoiceMissingBlocks_FilterFinalized(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB := tr.ctx, tr.db

	var genesisStateRoot [32]byte
	genesis := blocks.NewGenesisBlock(genesisStateRoot[:])
	util.SaveBlock(t, ctx, beaconDB, genesis)
	validGenesisRoot, err := genesis.Block.HashTreeRoot()
	assert.NoError(t, err)
	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)

	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, st.Copy(), validGenesisRoot))

	// Define a tree branch, slot 63 <- 64 <- 65
	// Define a tree branch, slot 255 <- 256 <- 257
	b255 := util.NewBeaconBlockZond()
	b255.Block.Slot = 255
	util.SaveBlock(t, ctx, service.cfg.BeaconDB, b255)
	r255, err := b255.Block.HashTreeRoot()
	require.NoError(t, err)
	b256 := util.NewBeaconBlockZond()
	b256.Block.Slot = 256
	b256.Block.ParentRoot = r255[:]
	util.SaveBlock(t, ctx, service.cfg.BeaconDB, b256)
	r256, err := b256.Block.HashTreeRoot()
	require.NoError(t, err)
	b257 := util.NewBeaconBlockZond()
	b257.Block.Slot = 257
	b257.Block.ParentRoot = r256[:]
	r257, err := b257.Block.HashTreeRoot()
	require.NoError(t, err)
	util.SaveBlock(t, ctx, service.cfg.BeaconDB, b257)
	b258 := util.NewBeaconBlockZond()
	b258.Block.Slot = 258
	b258.Block.ParentRoot = r257[:]
	wsb := util.SaveBlock(t, ctx, service.cfg.BeaconDB, b258)

	beaconState, _ := util.DeterministicGenesisStateZond(t, 32)

	// Set finalized epoch to 2.
	require.NoError(t, service.cfg.ForkChoiceStore.UpdateFinalizedCheckpoint(&forkchoicetypes.Checkpoint{Epoch: 2, Root: r256}))
	err = service.fillInForkChoiceMissingBlocks(
		context.Background(), wsb.Block(), beaconState.FinalizedCheckpoint(), beaconState.CurrentJustifiedCheckpoint())
	require.NoError(t, err)

	// There should be 1 node: block 65
	// There should be 1 node: block 257
	assert.Equal(t, 1, service.cfg.ForkChoiceStore.NodeCount(), "Miss match nodes")
	assert.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(r257), "Didn't save node")
}

func TestFillForkChoiceMissingBlocks_FinalizedSibling(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB := tr.ctx, tr.db

	var genesisStateRoot [32]byte
	genesis := blocks.NewGenesisBlock(genesisStateRoot[:])
	util.SaveBlock(t, ctx, beaconDB, genesis)
	validGenesisRoot, err := genesis.Block.HashTreeRoot()
	require.NoError(t, err)
	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)

	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, st.Copy(), validGenesisRoot))
	roots, err := blockTree1(t, beaconDB, validGenesisRoot[:])
	require.NoError(t, err)

	beaconState, _ := util.DeterministicGenesisStateZond(t, 32)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = 9
	blk.Block.ParentRoot = roots[8]

	wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)

	err = service.fillInForkChoiceMissingBlocks(
		context.Background(), wsb.Block(), beaconState.FinalizedCheckpoint(), beaconState.CurrentJustifiedCheckpoint())
	require.ErrorIs(t, err, ErrNotDescendantOfFinalized)
}

// blockTree1 constructs the following tree:
//
//	/- B1
//
// B0           /- B5 - B7
//
//	\- B3 - B4 - B6 - B8
func blockTree1(t *testing.T, beaconDB db.Database, genesisRoot []byte) ([][]byte, error) {
	genesisRoot = bytesutil.PadTo(genesisRoot, 32)
	b0 := util.NewBeaconBlockZond()
	b0.Block.Slot = 0
	b0.Block.ParentRoot = genesisRoot
	r0, err := b0.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b1 := util.NewBeaconBlockZond()
	b1.Block.Slot = 1
	b1.Block.ParentRoot = r0[:]
	r1, err := b1.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b3 := util.NewBeaconBlockZond()
	b3.Block.Slot = 3
	b3.Block.ParentRoot = r0[:]
	r3, err := b3.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b4 := util.NewBeaconBlockZond()
	b4.Block.Slot = 4
	b4.Block.ParentRoot = r3[:]
	r4, err := b4.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b5 := util.NewBeaconBlockZond()
	b5.Block.Slot = 5
	b5.Block.ParentRoot = r4[:]
	r5, err := b5.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b6 := util.NewBeaconBlockZond()
	b6.Block.Slot = 6
	b6.Block.ParentRoot = r4[:]
	r6, err := b6.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b7 := util.NewBeaconBlockZond()
	b7.Block.Slot = 7
	b7.Block.ParentRoot = r5[:]
	r7, err := b7.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	b8 := util.NewBeaconBlockZond()
	b8.Block.Slot = 8
	b8.Block.ParentRoot = r6[:]
	r8, err := b8.Block.HashTreeRoot()
	if err != nil {
		return nil, err
	}
	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)

	for _, b := range []*qrysmpb.SignedBeaconBlockZond{b0, b1, b3, b4, b5, b6, b7, b8} {
		beaconBlock := util.NewBeaconBlockZond()
		beaconBlock.Block.Slot = b.Block.Slot
		beaconBlock.Block.ParentRoot = bytesutil.PadTo(b.Block.ParentRoot, 32)
		wsb, err := consensusblocks.NewSignedBeaconBlock(beaconBlock)
		require.NoError(t, err)
		if err := beaconDB.SaveBlock(context.Background(), wsb); err != nil {
			return nil, err
		}
		if err := beaconDB.SaveState(context.Background(), st.Copy(), bytesutil.ToBytes32(beaconBlock.Block.ParentRoot)); err != nil {
			return nil, errors.Wrap(err, "could not save state")
		}
	}
	if err := beaconDB.SaveState(context.Background(), st.Copy(), r1); err != nil {
		return nil, err
	}
	if err := beaconDB.SaveState(context.Background(), st.Copy(), r7); err != nil {
		return nil, err
	}
	if err := beaconDB.SaveState(context.Background(), st.Copy(), r8); err != nil {
		return nil, err
	}
	return [][]byte{r0[:], r1[:], nil, r3[:], r4[:], r5[:], r6[:], r7[:], r8[:]}, nil
}

func TestCurrentSlot_HandlesOverflow(t *testing.T) {
	svc := Service{genesisTime: qrysmTime.Now().Add(1 * time.Hour)}

	slot := svc.CurrentSlot()
	require.Equal(t, primitives.Slot(0), slot, "Unexpected slot")
}
func TestAncestorByDB_CtxErr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	opts := testServiceOptsWithDB(t)
	service, err := NewService(ctx, opts...)
	require.NoError(t, err)

	cancel()
	_, err = service.ancestorByDB(ctx, [32]byte{}, 0)
	require.ErrorContains(t, "context canceled", err)
}

func TestAncestor_HandleSkipSlot(t *testing.T) {
	service, tr := minimalTestService(t)
	beaconDB := tr.db

	b1 := util.NewBeaconBlockZond()
	b1.Block.Slot = 1
	b1.Block.ParentRoot = bytesutil.PadTo([]byte{'a'}, 32)
	r1, err := b1.Block.HashTreeRoot()
	require.NoError(t, err)
	b100 := util.NewBeaconBlockZond()
	b100.Block.Slot = 100
	b100.Block.ParentRoot = r1[:]
	r100, err := b100.Block.HashTreeRoot()
	require.NoError(t, err)
	b200 := util.NewBeaconBlockZond()
	b200.Block.Slot = 200
	b200.Block.ParentRoot = r100[:]
	r200, err := b200.Block.HashTreeRoot()
	require.NoError(t, err)
	for _, b := range []*qrysmpb.SignedBeaconBlockZond{b1, b100, b200} {
		beaconBlock := util.NewBeaconBlockZond()
		beaconBlock.Block.Slot = b.Block.Slot
		beaconBlock.Block.ParentRoot = bytesutil.PadTo(b.Block.ParentRoot, 32)
		util.SaveBlock(t, context.Background(), beaconDB, beaconBlock)
	}

	// Slots 100 to 200 are skip slots. Requesting root at 150 will yield root at 100. The last physical block.
	r, err := service.Ancestor(context.Background(), r200[:], 150)
	require.NoError(t, err)
	if bytesutil.ToBytes32(r) != r100 {
		t.Error("Did not get correct root")
	}

	// Slots 1 to 100 are skip slots. Requesting root at 50 will yield root at 1. The last physical block.
	r, err = service.Ancestor(context.Background(), r200[:], 50)
	require.NoError(t, err)
	if bytesutil.ToBytes32(r) != r1 {
		t.Error("Did not get correct root")
	}
}

func TestAncestor_CanUseForkchoice(t *testing.T) {
	ctx := context.Background()
	opts := testServiceOptsWithDB(t)
	service, err := NewService(ctx, opts...)
	require.NoError(t, err)

	b1 := util.NewBeaconBlockZond()
	b1.Block.Slot = 1
	b1.Block.ParentRoot = bytesutil.PadTo([]byte{'a'}, 32)
	r1, err := b1.Block.HashTreeRoot()
	require.NoError(t, err)
	b100 := util.NewBeaconBlockZond()
	b100.Block.Slot = 100
	b100.Block.ParentRoot = r1[:]
	r100, err := b100.Block.HashTreeRoot()
	require.NoError(t, err)
	b200 := util.NewBeaconBlockZond()
	b200.Block.Slot = 200
	b200.Block.ParentRoot = r100[:]
	r200, err := b200.Block.HashTreeRoot()
	require.NoError(t, err)
	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	for _, b := range []*qrysmpb.SignedBeaconBlockZond{b1, b100, b200} {
		beaconBlock := util.NewBeaconBlockZond()
		beaconBlock.Block.Slot = b.Block.Slot
		beaconBlock.Block.ParentRoot = bytesutil.PadTo(b.Block.ParentRoot, 32)
		r, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		st, blkRoot, err := prepareForkchoiceState(context.Background(), b.Block.Slot, r, bytesutil.ToBytes32(b.Block.ParentRoot), params.BeaconConfig().ZeroHash, ojc, ofc)
		require.NoError(t, err)
		require.NoError(t, service.cfg.ForkChoiceStore.InsertNode(ctx, st, blkRoot))
	}

	r, err := service.Ancestor(context.Background(), r200[:], 150)
	require.NoError(t, err)
	if bytesutil.ToBytes32(r) != r100 {
		t.Error("Did not get correct root")
	}
}

func TestAncestor_CanUseDB(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB := tr.ctx, tr.db

	b1 := util.NewBeaconBlockZond()
	b1.Block.Slot = 1
	b1.Block.ParentRoot = bytesutil.PadTo([]byte{'a'}, 32)
	r1, err := b1.Block.HashTreeRoot()
	require.NoError(t, err)
	b100 := util.NewBeaconBlockZond()
	b100.Block.Slot = 100
	b100.Block.ParentRoot = r1[:]
	r100, err := b100.Block.HashTreeRoot()
	require.NoError(t, err)
	b200 := util.NewBeaconBlockZond()
	b200.Block.Slot = 200
	b200.Block.ParentRoot = r100[:]
	r200, err := b200.Block.HashTreeRoot()
	require.NoError(t, err)
	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	for _, b := range []*qrysmpb.SignedBeaconBlockZond{b1, b100, b200} {
		beaconBlock := util.NewBeaconBlockZond()
		beaconBlock.Block.Slot = b.Block.Slot
		beaconBlock.Block.ParentRoot = bytesutil.PadTo(b.Block.ParentRoot, 32)
		util.SaveBlock(t, context.Background(), beaconDB, beaconBlock)
	}

	st, blkRoot, err := prepareForkchoiceState(context.Background(), 200, r200, r200, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, service.cfg.ForkChoiceStore.InsertNode(ctx, st, blkRoot))

	r, err := service.Ancestor(context.Background(), r200[:], 150)
	require.NoError(t, err)
	if bytesutil.ToBytes32(r) != r100 {
		t.Error("Did not get correct root")
	}
}

func TestEnsureRootNotZeroHashes(t *testing.T) {
	ctx := context.Background()
	opts := testServiceOptsNoDB()
	service, err := NewService(ctx, opts...)
	require.NoError(t, err)
	service.originBlockRoot = [32]byte{'a'}

	r := service.ensureRootNotZeros(params.BeaconConfig().ZeroHash)
	assert.Equal(t, service.originBlockRoot, r, "Did not get wanted justified root")
	root := [32]byte{'b'}
	r = service.ensureRootNotZeros(root)
	assert.Equal(t, root, r, "Did not get wanted justified root")
}

func TestHandleEpochBoundary_UpdateFirstSlot(t *testing.T) {
	ctx := context.Background()
	opts := testServiceOptsNoDB()
	service, err := NewService(ctx, opts...)
	require.NoError(t, err)

	s, _ := util.DeterministicGenesisStateZond(t, 1024)
	service.head = &head{state: s}
	require.NoError(t, s.SetSlot(2*params.BeaconConfig().SlotsPerEpoch))
	require.NoError(t, service.handleEpochBoundary(ctx, s.Slot(), s, []byte{}))
}

// TODO(now.youtrack.cloud/issue/TQ-3)
func TestOnBlock_CanFinalize_WithOnTick(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, fcs := tr.ctx, tr.fcs

	gs, keys := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))
	require.NoError(t, fcs.UpdateFinalizedCheckpoint(&forkchoicetypes.Checkpoint{Root: service.originBlockRoot}))

	testState := gs.Copy()
	// for i := primitives.Slot(1); i <= 4*params.BeaconConfig().SlotsPerEpoch; i++ {
	for i := primitives.Slot(1); i <= params.BeaconConfig().SlotsPerEpoch; i++ {
		blk, err := util.GenerateFullBlockZond(testState, keys, util.DefaultBlockGenConfig(), i)
		require.NoError(t, err)
		r, err := blk.Block.HashTreeRoot()
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
		require.NoError(t, err)
		require.NoError(t, fcs.NewSlot(ctx, i))

		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, r, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, r)
		require.NoError(t, err)
		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))
		_, err = service.updateCheckpoints(ctx)
		require.NoError(t, err)

		testState, err = service.cfg.StateGen.StateByRoot(ctx, r)
		require.NoError(t, err)
	}
	cp := service.CurrentJustifiedCheckpt()
	// require.Equal(t, primitives.Epoch(3), cp.Epoch)
	cp = service.FinalizedCheckpt()
	// require.Equal(t, primitives.Epoch(2), cp.Epoch)

	// The update should persist in DB.
	j, err := service.cfg.BeaconDB.JustifiedCheckpoint(ctx)
	require.NoError(t, err)
	cp = service.CurrentJustifiedCheckpt()
	require.Equal(t, j.Epoch, cp.Epoch)
	f, err := service.cfg.BeaconDB.FinalizedCheckpoint(ctx)
	require.NoError(t, err)
	cp = service.FinalizedCheckpt()
	require.Equal(t, f.Epoch, cp.Epoch)
}

// TODO(now.youtrack.cloud/issue/TQ-3)
func TestOnBlock_CanFinalize(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	gs, keys := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))

	testState := gs.Copy()
	// for i := primitives.Slot(1); i <= 4*params.BeaconConfig().SlotsPerEpoch; i++ {
	for i := primitives.Slot(1); i <= params.BeaconConfig().SlotsPerEpoch; i++ {
		blk, err := util.GenerateFullBlockZond(testState, keys, util.DefaultBlockGenConfig(), i)
		require.NoError(t, err)
		r, err := blk.Block.HashTreeRoot()
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
		require.NoError(t, err)

		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, r, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, r)
		require.NoError(t, err)
		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))
		_, err = service.updateCheckpoints(ctx)
		require.NoError(t, err)

		testState, err = service.cfg.StateGen.StateByRoot(ctx, r)
		require.NoError(t, err)
	}
	cp := service.CurrentJustifiedCheckpt()
	// require.Equal(t, primitives.Epoch(3), cp.Epoch)
	cp = service.FinalizedCheckpt()
	// require.Equal(t, primitives.Epoch(2), cp.Epoch)

	// The update should persist in DB.
	j, err := service.cfg.BeaconDB.JustifiedCheckpoint(ctx)
	require.NoError(t, err)
	cp = service.CurrentJustifiedCheckpt()
	require.Equal(t, j.Epoch, cp.Epoch)
	f, err := service.cfg.BeaconDB.FinalizedCheckpoint(ctx)
	require.NoError(t, err)
	cp = service.FinalizedCheckpt()
	require.Equal(t, f.Epoch, cp.Epoch)
}

func TestOnBlock_NilBlock(t *testing.T) {
	service, tr := minimalTestService(t)
	signed := &consensusblocks.SignedBeaconBlock{}
	roblock := consensusblocks.ROBlock{ReadOnlySignedBeaconBlock: signed}
	err := service.postBlockProcess(tr.ctx, roblock, nil, true)
	require.Equal(t, true, IsInvalidBlock(err))
}

func TestRollbackBlock(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	gs, keys := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))

	st, err := service.HeadState(ctx)
	require.NoError(t, err)
	b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), 1)
	require.NoError(t, err)
	wsb, err := consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	preState, err := service.getBlockPreState(ctx, wsb.Block())
	require.NoError(t, err)
	postState, err := service.validateStateTransition(ctx, preState, wsb)
	require.NoError(t, err)
	require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))

	require.Equal(t, true, service.cfg.BeaconDB.HasBlock(ctx, root))
	hasState, err := service.cfg.StateGen.HasState(ctx, root)
	require.NoError(t, err)
	require.Equal(t, true, hasState)

	// Set invalid parent root to trigger forkchoice error.
	wsb.SetParentRoot([]byte("bad"))
	roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
	require.NoError(t, err)

	// Rollback block insertion into db and caches.
	require.ErrorContains(
		t,
		fmt.Sprintf("could not insert block %d to fork choice store", roblock.Block().Slot()),
		service.postBlockProcess(ctx, roblock, postState, false),
	)

	// The block should no longer exist.
	require.Equal(t, false, service.cfg.BeaconDB.HasBlock(ctx, root))
	hasState, err = service.cfg.StateGen.HasState(ctx, root)
	require.NoError(t, err)
	require.Equal(t, false, hasState)
}

func TestOnBlock_InvalidSignature(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	gs, keys := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))

	blk, err := util.GenerateFullBlockZond(gs, keys, util.DefaultBlockGenConfig(), 1)
	require.NoError(t, err)
	blk.Signature = []byte{'a'} // Mutate the signature.
	wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	preState, err := service.getBlockPreState(ctx, wsb.Block())
	require.NoError(t, err)
	_, err = service.validateStateTransition(ctx, preState, wsb)
	require.Equal(t, true, IsInvalidBlock(err))
}

func TestOnBlock_CallNewPayloadAndForkchoiceUpdated(t *testing.T) {
	params.SetupTestConfigCleanup(t)

	service, tr := minimalTestService(t)
	ctx := tr.ctx

	gs, keys := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))
	testState := gs.Copy()
	for i := primitives.Slot(1); i < params.BeaconConfig().SlotsPerEpoch; i++ {
		blk, err := util.GenerateFullBlockZond(testState, keys, util.DefaultBlockGenConfig(), i)
		require.NoError(t, err)
		r, err := blk.Block.HashTreeRoot()
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
		require.NoError(t, err)

		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, r, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, r)
		require.NoError(t, err)
		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, false))
		testState, err = service.cfg.StateGen.StateByRoot(ctx, r)
		require.NoError(t, err)
	}
}

func TestInsertFinalizedDeposits(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, depositCache := tr.ctx, tr.dc

	gs, _ := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))
	gs = gs.Copy()
	assert.NoError(t, gs.SetExecutionData(&qrysmpb.ExecutionData{DepositCount: 10, BlockHash: make([]byte, 64)}))
	assert.NoError(t, gs.SetExecutionDepositIndex(8))
	assert.NoError(t, service.cfg.StateGen.SaveState(ctx, [32]byte{'m', 'o', 'c', 'k'}, gs))
	var zeroSig [4627]byte
	zeroWithdrawalRecipient := make([]byte, field_params.WithdrawalRecipientLength)
	for i := uint64(0); i < uint64(4*params.BeaconConfig().SlotsPerEpoch); i++ {
		root := []byte(strconv.Itoa(int(i)))
		assert.NoError(t, depositCache.InsertDeposit(ctx, &qrysmpb.Deposit{Data: &qrysmpb.Deposit_Data{
			PublicKey:           bytesutil.FromBytes2592([field_params.MLDSA87PubkeyLength]byte{}),
			WithdrawalRecipient: zeroWithdrawalRecipient,
			Amount:              0,
			Signature:           zeroSig[:],

			RandaoCommitment: make([]byte, 32),
		}, Proof: [][]byte{root}}, 100+i, int64(i), bytesutil.ToBytes32(root)))
	}
	service.insertFinalizedDeposits(ctx, [32]byte{'m', 'o', 'c', 'k'})
	fDeposits, err := depositCache.FinalizedDeposits(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, int(fDeposits.MerkleTrieIndex()), "Finalized deposits not inserted correctly")
	deps := depositCache.AllDeposits(ctx, big.NewInt(107))
	for _, d := range deps {
		assert.DeepEqual(t, [][]byte(nil), d.Proof, "Proofs are not empty")
	}
}

func TestInsertFinalizedDeposits_PrunePendingDeposits(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, depositCache := tr.ctx, tr.dc

	gs, _ := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))
	gs = gs.Copy()
	assert.NoError(t, gs.SetExecutionData(&qrysmpb.ExecutionData{DepositCount: 10, BlockHash: make([]byte, 64)}))
	assert.NoError(t, gs.SetExecutionDepositIndex(8))
	assert.NoError(t, service.cfg.StateGen.SaveState(ctx, [32]byte{'m', 'o', 'c', 'k'}, gs))
	var zeroSig [4627]byte
	zeroWithdrawalRecipient := make([]byte, field_params.WithdrawalRecipientLength)
	for i := uint64(0); i < uint64(4*params.BeaconConfig().SlotsPerEpoch); i++ {
		root := []byte(strconv.Itoa(int(i)))
		assert.NoError(t, depositCache.InsertDeposit(ctx, &qrysmpb.Deposit{Data: &qrysmpb.Deposit_Data{
			PublicKey:           bytesutil.FromBytes2592([field_params.MLDSA87PubkeyLength]byte{}),
			WithdrawalRecipient: zeroWithdrawalRecipient,
			Amount:              0,
			Signature:           zeroSig[:],

			RandaoCommitment: make([]byte, 32),
		}, Proof: [][]byte{root}}, 100+i, int64(i), bytesutil.ToBytes32(root)))
		depositCache.InsertPendingDeposit(ctx, &qrysmpb.Deposit{Data: &qrysmpb.Deposit_Data{
			PublicKey:           bytesutil.FromBytes2592([field_params.MLDSA87PubkeyLength]byte{}),
			WithdrawalRecipient: zeroWithdrawalRecipient,
			Amount:              0,
			Signature:           zeroSig[:],

			RandaoCommitment: make([]byte, 32),
		}, Proof: [][]byte{root}}, 100+i, int64(i), bytesutil.ToBytes32(root))
	}
	service.insertFinalizedDeposits(ctx, [32]byte{'m', 'o', 'c', 'k'})
	fDeposits, err := depositCache.FinalizedDeposits(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, int(fDeposits.MerkleTrieIndex()), "Finalized deposits not inserted correctly")
	deps := depositCache.AllDeposits(ctx, big.NewInt(107))
	for _, d := range deps {
		assert.DeepEqual(t, [][]byte(nil), d.Proof, "Proofs are not empty")
	}
	pendingDeps := depositCache.PendingContainers(ctx, nil)
	for _, d := range pendingDeps {
		assert.DeepEqual(t, true, d.Index >= 8, "Pending deposits were not pruned")
	}
}

func TestInsertFinalizedDeposits_MultipleFinalizedRoutines(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, depositCache := tr.ctx, tr.dc

	gs, _ := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))
	gs = gs.Copy()
	assert.NoError(t, gs.SetExecutionData(&qrysmpb.ExecutionData{DepositCount: 7, BlockHash: make([]byte, 64)}))
	assert.NoError(t, gs.SetExecutionDepositIndex(6))
	assert.NoError(t, service.cfg.StateGen.SaveState(ctx, [32]byte{'m', 'o', 'c', 'k'}, gs))
	gs2 := gs.Copy()
	assert.NoError(t, gs2.SetExecutionData(&qrysmpb.ExecutionData{DepositCount: 15, BlockHash: make([]byte, 64)}))
	assert.NoError(t, gs2.SetExecutionDepositIndex(13))
	assert.NoError(t, service.cfg.StateGen.SaveState(ctx, [32]byte{'m', 'o', 'c', 'k', '2'}, gs2))
	var zeroSig [4627]byte
	zeroWithdrawalRecipient := make([]byte, field_params.WithdrawalRecipientLength)
	for i := uint64(0); i < uint64(4*params.BeaconConfig().SlotsPerEpoch); i++ {
		root := []byte(strconv.Itoa(int(i)))
		assert.NoError(t, depositCache.InsertDeposit(ctx, &qrysmpb.Deposit{Data: &qrysmpb.Deposit_Data{
			PublicKey:           bytesutil.FromBytes2592([field_params.MLDSA87PubkeyLength]byte{}),
			WithdrawalRecipient: zeroWithdrawalRecipient,
			Amount:              0,
			Signature:           zeroSig[:],

			RandaoCommitment: make([]byte, 32),
		}, Proof: [][]byte{root}}, 100+i, int64(i), bytesutil.ToBytes32(root)))
	}
	// Insert 3 deposits before hand.
	require.NoError(t, depositCache.InsertFinalizedDeposits(ctx, 2, [64]byte{}, 0))
	service.insertFinalizedDeposits(ctx, [32]byte{'m', 'o', 'c', 'k'})
	fDeposits, err := depositCache.FinalizedDeposits(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5, int(fDeposits.MerkleTrieIndex()), "Finalized deposits not inserted correctly")

	deps := depositCache.AllDeposits(ctx, big.NewInt(105))
	for _, d := range deps {
		assert.DeepEqual(t, [][]byte(nil), d.Proof, "Proofs are not empty")
	}

	// Insert New Finalized State with higher deposit count.
	service.insertFinalizedDeposits(ctx, [32]byte{'m', 'o', 'c', 'k', '2'})
	fDeposits, err = depositCache.FinalizedDeposits(ctx)
	require.NoError(t, err)
	assert.Equal(t, 12, int(fDeposits.MerkleTrieIndex()), "Finalized deposits not inserted correctly")
	deps = depositCache.AllDeposits(ctx, big.NewInt(112))
	for _, d := range deps {
		assert.DeepEqual(t, [][]byte(nil), d.Proof, "Proofs are not empty")
	}
}

func TestRemoveBlockAttestationsInPool(t *testing.T) {
	genesis, keys := util.DeterministicGenesisStateZond(t, 64)
	b, err := util.GenerateFullBlockZond(genesis, keys, util.DefaultBlockGenConfig(), 1)
	assert.NoError(t, err)
	r, err := b.Block.HashTreeRoot()
	require.NoError(t, err)

	ctx := context.Background()
	beaconDB := testDB.SetupDB(t)
	service := setupBeaconChain(t, beaconDB)
	require.NoError(t, service.cfg.BeaconDB.SaveStateSummary(ctx, &qrysmpb.StateSummary{Root: r[:]}))
	require.NoError(t, service.cfg.BeaconDB.SaveGenesisBlockRoot(ctx, r))

	atts := b.Block.Body.Attestations
	require.NoError(t, service.cfg.AttPool.SaveAggregatedAttestations(atts))
	wsb, err := consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	require.NoError(t, service.pruneAttsFromPool(wsb))
	require.Equal(t, 0, service.cfg.AttPool.AggregatedAttestationCount())
}

func Test_getStateVersionAndPayload(t *testing.T) {
	tests := []struct {
		name    string
		st      state.BeaconState
		version int
		header  *enginev1.ExecutionPayloadHeaderZond
	}{
		{
			name: "zond state",
			st: func() state.BeaconState {
				s, _ := util.DeterministicGenesisStateZond(t, 1)
				wrappedHeader, err := consensusblocks.WrappedExecutionPayloadHeaderZond(&enginev1.ExecutionPayloadHeaderZond{
					BlockNumber: 1,
				}, 0)
				require.NoError(t, err)
				require.NoError(t, s.SetLatestExecutionPayloadHeader(wrappedHeader))
				return s
			}(),
			version: version.Zond,
			header: &enginev1.ExecutionPayloadHeaderZond{
				BlockNumber: 1,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ver, header, err := getStateVersionAndPayload(tt.st)
			require.NoError(t, err)
			require.Equal(t, tt.version, ver)
			if header != nil {
				protoHeader, ok := header.Proto().(*enginev1.ExecutionPayloadHeaderZond)
				require.Equal(t, true, ok)
				require.DeepEqual(t, tt.header, protoHeader)
			}
		})
	}
}

func TestService_insertSlashingsToForkChoiceStore(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	beaconState, privKeys := util.DeterministicGenesisStateZond(t, 100)
	att1 := util.HydrateIndexedAttestation(&qrysmpb.IndexedAttestation{
		Data: &qrysmpb.AttestationData{
			Source: &qrysmpb.Checkpoint{Epoch: 1},
		},
		AttestingIndices: []uint64{0, 1},
	})
	domain, err := signing.Domain(beaconState.Fork(), 0, params.BeaconConfig().DomainBeaconAttester, beaconState.GenesisValidatorsRoot())
	require.NoError(t, err)
	signingRoot, err := signing.ComputeSigningRoot(att1.Data, domain)
	assert.NoError(t, err, "Could not get signing root of beacon block header")
	lsig1, err := privKeys[0].Sign(signingRoot[:])
	require.NoError(t, err)
	sig0 := lsig1.Marshal()
	lsig2, err := privKeys[1].Sign(signingRoot[:])
	require.NoError(t, err)
	sig1 := lsig2.Marshal()
	att1.Signatures = [][]byte{sig0, sig1}

	att2 := util.HydrateIndexedAttestation(&qrysmpb.IndexedAttestation{
		AttestingIndices: []uint64{0, 1},
	})
	signingRoot, err = signing.ComputeSigningRoot(att2.Data, domain)
	assert.NoError(t, err, "Could not get signing root of beacon block header")
	lsig3, err := privKeys[0].Sign(signingRoot[:])
	require.NoError(t, err)
	sig0 = lsig3.Marshal()
	lsig4, err := privKeys[1].Sign(signingRoot[:])
	require.NoError(t, err)
	sig1 = lsig4.Marshal()
	att2.Signatures = [][]byte{sig0, sig1}
	slashings := []*qrysmpb.AttesterSlashing{
		{
			Attestation_1: att1,
			Attestation_2: att2,
		},
	}
	b := util.NewBeaconBlockZond()
	b.Block.Body.AttesterSlashings = slashings
	wb, err := consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	service.InsertSlashingsToForkChoiceStore(ctx, wb.Block().Body().AttesterSlashings())
}

func TestOnBlock_ProcessBlocksParallel(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	gs, keys := util.DeterministicGenesisStateZond(t, 32)
	require.NoError(t, service.saveGenesisData(ctx, gs))

	blk1, err := util.GenerateFullBlockZond(gs, keys, util.DefaultBlockGenConfig(), 1)
	require.NoError(t, err)
	r1, err := blk1.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb1, err := consensusblocks.NewSignedBeaconBlock(blk1)
	require.NoError(t, err)
	blk2, err := util.GenerateFullBlockZond(gs, keys, util.DefaultBlockGenConfig(), 2)
	require.NoError(t, err)
	r2, err := blk2.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb2, err := consensusblocks.NewSignedBeaconBlock(blk2)
	require.NoError(t, err)
	blk3, err := util.GenerateFullBlockZond(gs, keys, util.DefaultBlockGenConfig(), 3)
	require.NoError(t, err)
	r3, err := blk3.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb3, err := consensusblocks.NewSignedBeaconBlock(blk3)
	require.NoError(t, err)
	blk4, err := util.GenerateFullBlockZond(gs, keys, util.DefaultBlockGenConfig(), 4)
	require.NoError(t, err)
	r4, err := blk4.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb4, err := consensusblocks.NewSignedBeaconBlock(blk4)
	require.NoError(t, err)

	logHook := logTest.NewGlobal()
	for range 10 {
		fc := &qrysmpb.Checkpoint{}
		st, blkRoot, err := prepareForkchoiceState(ctx, 0, wsb1.Block().ParentRoot(), [32]byte{}, [32]byte{}, fc, fc)
		require.NoError(t, err)
		require.NoError(t, service.cfg.ForkChoiceStore.InsertNode(ctx, st, blkRoot))
		var wg sync.WaitGroup
		wg.Add(4)
		// postBlockProcess requires its caller to hold the forkchoice lock, as
		// ReceiveBlock does in production; the extra test-local mutex mirrors
		// upstream and keeps the goroutine tails serialized.
		var lock sync.Mutex
		go func() {
			preState, err := service.getBlockPreState(ctx, wsb1.Block())
			require.NoError(t, err)
			postState, err := service.validateStateTransition(ctx, preState, wsb1)
			require.NoError(t, err)
			roblock, err := consensusblocks.NewROBlockWithRoot(wsb1, r1)
			require.NoError(t, err)
			lock.Lock()
			service.cfg.ForkChoiceStore.Lock()
			require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))
			service.cfg.ForkChoiceStore.Unlock()
			lock.Unlock()
			wg.Done()
		}()
		go func() {
			preState, err := service.getBlockPreState(ctx, wsb2.Block())
			require.NoError(t, err)
			postState, err := service.validateStateTransition(ctx, preState, wsb2)
			require.NoError(t, err)
			roblock, err := consensusblocks.NewROBlockWithRoot(wsb2, r2)
			require.NoError(t, err)
			lock.Lock()
			service.cfg.ForkChoiceStore.Lock()
			require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))
			service.cfg.ForkChoiceStore.Unlock()
			lock.Unlock()
			wg.Done()
		}()
		go func() {
			preState, err := service.getBlockPreState(ctx, wsb3.Block())
			require.NoError(t, err)
			postState, err := service.validateStateTransition(ctx, preState, wsb3)
			require.NoError(t, err)
			roblock, err := consensusblocks.NewROBlockWithRoot(wsb3, r3)
			require.NoError(t, err)
			lock.Lock()
			service.cfg.ForkChoiceStore.Lock()
			require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))
			service.cfg.ForkChoiceStore.Unlock()
			lock.Unlock()
			wg.Done()
		}()
		go func() {
			preState, err := service.getBlockPreState(ctx, wsb4.Block())
			require.NoError(t, err)
			postState, err := service.validateStateTransition(ctx, preState, wsb4)
			require.NoError(t, err)
			roblock, err := consensusblocks.NewROBlockWithRoot(wsb4, r4)
			require.NoError(t, err)
			lock.Lock()
			service.cfg.ForkChoiceStore.Lock()
			require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))
			service.cfg.ForkChoiceStore.Unlock()
			lock.Unlock()
			wg.Done()
		}()
		wg.Wait()
		require.LogsDoNotContain(t, logHook, "New head does not exist in DB. Do nothing")
		require.NoError(t, service.cfg.BeaconDB.DeleteBlock(ctx, r1))
		require.NoError(t, service.cfg.BeaconDB.DeleteBlock(ctx, r2))
		require.NoError(t, service.cfg.BeaconDB.DeleteBlock(ctx, r3))
		require.NoError(t, service.cfg.BeaconDB.DeleteBlock(ctx, r4))
		service.cfg.ForkChoiceStore = doublylinkedtree.New()
	}
}

func Test_verifyBlkFinalizedSlot_invalidBlock(t *testing.T) {
	service, _ := minimalTestService(t)

	require.NoError(t, service.cfg.ForkChoiceStore.UpdateFinalizedCheckpoint(&forkchoicetypes.Checkpoint{Epoch: 1}))
	blk := util.HydrateBeaconBlockZond(&qrysmpb.BeaconBlockZond{Slot: 1})
	wb, err := consensusblocks.NewBeaconBlock(blk)
	require.NoError(t, err)
	err = service.verifyBlkFinalizedSlot(wb)
	require.Equal(t, true, IsInvalidBlock(err))
}

// Invalidating the only viable branch through FCU must retain optimistic mode
// while head falls back to the surviving justified checkpoint.
func TestStore_NoViableHead_FCU(t *testing.T) {
	testInvalidationRecovery(t, true)
}

// See the description in #10777 and #10782 for the full setup
// We sync optimistically a chain of blocks. Block 17 is the last block in Epoch
// 2. Block 18 justifies block 12 (the first in Epoch 2) and Block 19 returns
// INVALID from NewPayload, with LVH block 17. No head is viable. We check
// that the node is optimistic and that we can actually import a block on top of
// 17 and recover.
func TestStore_NoViableHead_NewPayload(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	config := params.BeaconConfig()
	config.SlotsPerEpoch = 6
	params.OverrideBeaconConfig(config)

	mockEngine := &mockExecution.EngineClient{ErrNewPayload: execution.ErrAcceptedSyncingPayloadStatus, ErrForkchoiceUpdated: execution.ErrAcceptedSyncingPayloadStatus}
	service, tr := minimalTestService(t, WithExecutionEngineCaller(mockEngine))
	ctx := tr.ctx

	st, keys := util.DeterministicGenesisStateZond(t, 64)
	stateRoot, err := st.HashTreeRoot(ctx)
	require.NoError(t, err, "Could not hash genesis state")

	require.NoError(t, service.saveGenesisData(ctx, st))

	genesis := blocks.NewGenesisBlock(stateRoot[:])
	wsb, err := consensusblocks.NewSignedBeaconBlock(genesis)
	require.NoError(t, err)
	require.NoError(t, service.cfg.BeaconDB.SaveBlock(ctx, wsb), "Could not save genesis block")

	parentRoot, err := genesis.Block.HashTreeRoot()
	require.NoError(t, err, "Could not get signing root")
	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, st, parentRoot), "Could not save genesis state")
	require.NoError(t, service.cfg.BeaconDB.SaveHeadBlockRoot(ctx, parentRoot), "Could not save genesis state")

	for i := 1; i < 6; i++ {
		driftGenesisTime(service, int64(i), 0)
		st, err := service.HeadState(ctx)
		require.NoError(t, err)
		b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
		require.NoError(t, err)
		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, false))
	}

	for i := 6; i < 12; i++ {
		driftGenesisTime(service, int64(i), 0)
		st, err := service.HeadState(ctx)
		require.NoError(t, err)
		b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
		require.NoError(t, err)
		err = service.postBlockProcess(ctx, roblock, postState, false)
		require.NoError(t, err)
	}

	for i := 12; i < 18; i++ {
		driftGenesisTime(service, int64(i), 0)
		st, err := service.HeadState(ctx)
		require.NoError(t, err)
		b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)

		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
		require.NoError(t, err)
		err = service.postBlockProcess(ctx, roblock, postState, false)
		require.NoError(t, err)
	}
	// Check that we haven't justified the second epoch yet
	jc := service.cfg.ForkChoiceStore.JustifiedCheckpoint()
	require.Equal(t, primitives.Epoch(0), jc.Epoch)

	// import a block that justifies the second epoch
	driftGenesisTime(service, 18, 0)
	validHeadState, err := service.HeadState(ctx)
	require.NoError(t, err)
	b, err := util.GenerateFullBlockZond(validHeadState, keys, util.DefaultBlockGenConfig(), 18)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	firstInvalidRoot, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	preState, err := service.getBlockPreState(ctx, wsb.Block())
	require.NoError(t, err)
	postState, err := service.validateStateTransition(ctx, preState, wsb)
	require.NoError(t, err)
	require.NoError(t, service.savePostStateInfo(ctx, firstInvalidRoot, wsb, postState))
	roblock, err := consensusblocks.NewROBlockWithRoot(wsb, firstInvalidRoot)
	require.NoError(t, err)
	err = service.postBlockProcess(ctx, roblock, postState, false)
	require.NoError(t, err)
	jc = service.cfg.ForkChoiceStore.JustifiedCheckpoint()
	require.Equal(t, primitives.Epoch(2), jc.Epoch)

	sjc := validHeadState.CurrentJustifiedCheckpoint()
	require.Equal(t, primitives.Epoch(0), sjc.Epoch)
	lvh := b.Block.Body.ExecutionPayload.ParentHash
	// check our head
	require.Equal(t, firstInvalidRoot, service.cfg.ForkChoiceStore.CachedHeadRoot())

	// import another block to find out that it was invalid
	mockEngine = &mockExecution.EngineClient{ErrNewPayload: execution.ErrInvalidPayloadStatus, NewPayloadResp: lvh}
	service.cfg.ExecutionEngineCaller = mockEngine
	driftGenesisTime(service, 19, 0)
	st, err = service.HeadState(ctx)
	require.NoError(t, err)
	b, err = util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), 19)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err := b.Block.HashTreeRoot()
	require.NoError(t, err)

	err = service.ReceiveBlock(ctx, wsb, root)
	require.ErrorContains(t, "received an INVALID payload from execution engine", err)
	// Check that forkchoice's head and store's headroot are the previous head (since the invalid block did
	// not finish importing and it was never imported to forkchoice). Check
	// also that the node is optimistic
	require.Equal(t, firstInvalidRoot, service.cfg.ForkChoiceStore.CachedHeadRoot())
	headRoot, err := service.HeadRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, firstInvalidRoot, bytesutil.ToBytes32(headRoot))
	optimistic, err := service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, true, optimistic)

	// import another block based on the last valid head state
	mockEngine = &mockExecution.EngineClient{}
	service.cfg.ExecutionEngineCaller = mockEngine
	driftGenesisTime(service, 20, 0)
	b, err = util.GenerateFullBlockZond(validHeadState, keys, &util.BlockGenConfig{}, 20)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err = b.Block.HashTreeRoot()
	require.NoError(t, err)
	preState, err = service.getBlockPreState(ctx, wsb.Block())
	require.NoError(t, err)
	postState, err = service.validateStateTransition(ctx, preState, wsb)
	require.NoError(t, err)
	require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
	roblock, err = consensusblocks.NewROBlockWithRoot(wsb, root)
	require.NoError(t, err)
	err = service.postBlockProcess(ctx, roblock, postState, true)
	require.NoError(t, err)
	// Check the newly imported block is head, it justified the right
	// checkpoint and the node is no longer optimistic
	require.Equal(t, root, service.cfg.ForkChoiceStore.CachedHeadRoot())
	sjc = service.CurrentJustifiedCheckpt()
	require.Equal(t, jc.Epoch, sjc.Epoch)
	require.Equal(t, jc.Root, bytesutil.ToBytes32(sjc.Root))
	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, false, optimistic)
}

// NewPayload invalidation must keep the node optimistic until a valid branch
// with a sufficiently recent voting source is imported.
func TestStore_NoViableHead_Liveness(t *testing.T) {
	testInvalidationRecovery(t, false)
}

func testInvalidationRecovery(t *testing.T, invalidFCU bool) {
	t.Helper()
	params.SetupTestConfigCleanup(t)
	config := params.BeaconConfig()
	config.SlotsPerEpoch = 6
	params.OverrideBeaconConfig(config)

	mockEngine := &mockExecution.EngineClient{
		ErrNewPayload:        execution.ErrAcceptedSyncingPayloadStatus,
		ErrForkchoiceUpdated: execution.ErrAcceptedSyncingPayloadStatus,
	}
	service, tr := minimalTestService(t, WithExecutionEngineCaller(mockEngine))
	ctx := tr.ctx
	fc := service.cfg.ForkChoiceStore
	st, keys := util.DeterministicGenesisStateZond(t, 64)
	require.NoError(t, service.saveGenesisData(ctx, st))
	genesisRoot := fc.CachedHeadRoot()
	// Epoch ticks require the actual genesis anchor, rather than its zero-root alias.
	require.NoError(t, fc.UpdateFinalizedCheckpoint(&forkchoicetypes.Checkpoint{Root: genesisRoot}))

	var currentSlot primitives.Slot
	advance := func(slot primitives.Slot) {
		t.Helper()
		for currentSlot < slot {
			currentSlot++
			fc.Lock()
			driftGenesisTime(service, int64(currentSlot), 0)
			err := fc.NewSlot(ctx, currentSlot)
			fc.Unlock()
			require.NoError(t, err)
		}
	}
	importBlock := func(parent state.BeaconState, slot primitives.Slot, config *util.BlockGenConfig) (consensusblocks.ROBlock, state.BeaconState, error) {
		t.Helper()
		b, err := util.GenerateFullBlockZond(parent, keys, config, slot)
		require.NoError(t, err)
		signed, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		block, err := consensusblocks.NewROBlock(signed)
		require.NoError(t, err)
		preState, err := service.getBlockPreState(ctx, signed.Block())
		require.NoError(t, err)
		_, header, err := getStateVersionAndPayload(preState)
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, signed)
		require.NoError(t, err)
		valid, err := service.notifyNewPayload(ctx, header, signed)
		fc.Lock()
		defer fc.Unlock()
		if err != nil {
			return block, nil, service.handleInvalidExecutionError(ctx, err, block.Root(), signed.Block().ParentRoot())
		}
		require.NoError(t, service.savePostStateInfo(ctx, block.Root(), signed, postState))
		return block, postState, service.postBlockProcess(ctx, block, postState, valid)
	}

	var validState state.BeaconState
	var validRoot [32]byte
	var lastValidHash [64]byte
	var invalidRoots [][32]byte
	for slot := primitives.Slot(1); slot <= 18; slot++ {
		advance(slot)
		block, postState, err := importBlock(st, slot, util.DefaultBlockGenConfig())
		require.NoError(t, err)
		st = postState
		if slot == 12 {
			validState = st.Copy()
			validRoot = block.Root()
			payload, err := block.Block().Body().Execution()
			require.NoError(t, err)
			lastValidHash = bytesutil.ToBytes64(payload.BlockHash())
		} else if slot > 12 {
			invalidRoots = append(invalidRoots, block.Root())
		}
	}
	require.Equal(t, primitives.Epoch(2), fc.JustifiedCheckpoint().Epoch)
	require.Equal(t, validRoot, fc.JustifiedCheckpoint().Root)

	// Delay invalidation until epoch 4. The surviving block 12 has voting
	// source epoch 1, so it cannot become a viable leaf after pruning.
	advance(25)
	if invalidFCU {
		service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{
			ErrNewPayload:         execution.ErrAcceptedSyncingPayloadStatus,
			ErrForkchoiceUpdated:  execution.ErrInvalidPayloadStatus,
			ForkChoiceUpdatedResp: lastValidHash[:],
			// A later FCU for the checkpoint must return VALID: it is the LVH.
			OverrideValidHash: lastValidHash,
		}
	} else {
		service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{
			ErrNewPayload:  execution.ErrInvalidPayloadStatus,
			NewPayloadResp: lastValidHash[:],
		}
	}
	invalidBlock, _, err := importBlock(st, 19, util.DefaultBlockGenConfig())
	require.ErrorContains(t, "received an INVALID payload from execution engine", err)
	invalidRoots = append(invalidRoots, invalidBlock.Root())
	for _, root := range invalidRoots {
		require.Equal(t, false, fc.HasNode(root))
		require.Equal(t, false, service.cfg.BeaconDB.HasBlock(ctx, root))
	}
	require.Equal(t, true, fc.HasNode(validRoot))
	require.Equal(t, true, service.cfg.BeaconDB.HasBlock(ctx, validRoot))
	// NewPayload leaves best descendants untouched until the next Head call;
	// FCU recomputes them immediately. Both must preserve optimistic status.
	optimistic, err := fc.IsOptimistic(validRoot)
	require.NoError(t, err)
	require.Equal(t, true, optimistic)
	fc.Lock()
	head, err := fc.Head(ctx)
	fc.Unlock()
	require.NoError(t, err)
	require.Equal(t, validRoot, head)
	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, true, optimistic)

	// A VALID replacement still has an obsolete voting source. Validating
	// its payload and the checkpoint must not end optimistic recovery.
	service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{}
	advance(26)
	_, st, err = importBlock(validState, 20, &util.BlockGenConfig{})
	require.NoError(t, err)
	require.Equal(t, validRoot, fc.CachedHeadRoot())
	headRoot, err := service.HeadRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, validRoot, bytesutil.ToBytes32(headRoot))
	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, true, optimistic)

	// Revalidating the unchanged checkpoint must preserve the cached recovery
	// status while there are no viable tips, even though its payload is valid.
	headState, headBlock, err := service.getStateAndBlock(ctx, validRoot)
	require.NoError(t, err)
	fc.Lock()
	_, err = service.notifyForkchoiceUpdate(ctx, &notifyForkchoiceUpdateArg{
		headState: headState,
		headRoot:  validRoot,
		headBlock: headBlock.Block(),
	})
	fc.Unlock()
	require.NoError(t, err)
	service.headLock.RLock()
	cachedOptimistic := service.head.optimistic
	service.headLock.RUnlock()
	require.Equal(t, true, cachedOptimistic)

	// Continue the alternative chain until it justifies epoch 4. It must
	// then become head and end optimistic recovery.
	for slot := primitives.Slot(21); slot <= 30; slot++ {
		advance(slot + 6)
		block, postState, err := importBlock(st, slot, util.DefaultBlockGenConfig())
		require.NoError(t, err)
		st = postState
		if slot == 30 {
			require.Equal(t, block.Root(), fc.CachedHeadRoot())
			headRoot, err = service.HeadRoot(ctx)
			require.NoError(t, err)
			require.Equal(t, block.Root(), bytesutil.ToBytes32(headRoot))
		}
	}
	require.Equal(t, primitives.Epoch(4), fc.JustifiedCheckpoint().Epoch)
	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, false, optimistic)
}

// See the description in #10777 and #10782 for the full setup
// We sync optimistically a chain of blocks. Block 12 is the first block in Epoch
// 2 (and the merge block in this sequence). Block 18 justifies it and Block 19 returns
// INVALID from NewPayload, with LVH block 12. No head is viable. We check that
// the node can reboot from this state
func TestNoViableHead_Reboot(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	config := params.BeaconConfig()
	config.SlotsPerEpoch = 6
	params.OverrideBeaconConfig(config)
	// The committee cache is global and keyed by seed. Entries computed by
	// earlier tests on the same deterministic genesis under the default
	// SlotsPerEpoch would otherwise be reused under this override.
	helpers.ClearCache()

	mockEngine := &mockExecution.EngineClient{ErrNewPayload: execution.ErrAcceptedSyncingPayloadStatus, ErrForkchoiceUpdated: execution.ErrAcceptedSyncingPayloadStatus}
	service, tr := minimalTestService(t, WithExecutionEngineCaller(mockEngine))
	ctx := tr.ctx

	genesisState, keys := util.DeterministicGenesisStateZond(t, 64)
	stateRoot, err := genesisState.HashTreeRoot(ctx)
	require.NoError(t, err, "Could not hash genesis state")
	genesis := blocks.NewGenesisBlock(stateRoot[:])
	wsb, err := consensusblocks.NewSignedBeaconBlock(genesis)
	require.NoError(t, err)
	genesisRoot, err := genesis.Block.HashTreeRoot()
	require.NoError(t, err, "Could not get signing root")
	require.NoError(t, service.cfg.BeaconDB.SaveBlock(ctx, wsb), "Could not save genesis block")
	require.NoError(t, service.saveGenesisData(ctx, genesisState))

	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, genesisState, genesisRoot), "Could not save genesis state")
	require.NoError(t, service.cfg.BeaconDB.SaveHeadBlockRoot(ctx, genesisRoot), "Could not save genesis state")

	for i := 1; i < 6; i++ {
		driftGenesisTime(service, int64(i), 0)
		st, err := service.HeadState(ctx)
		require.NoError(t, err)
		b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
		require.NoError(t, err)
		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, false))
	}

	for i := 6; i < 12; i++ {
		driftGenesisTime(service, int64(i), 0)
		st, err := service.HeadState(ctx)
		require.NoError(t, err)
		b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
		require.NoError(t, err)
		err = service.postBlockProcess(ctx, roblock, postState, false)
		require.NoError(t, err)
	}

	// import the merge block
	driftGenesisTime(service, 12, 0)
	st, err := service.HeadState(ctx)
	require.NoError(t, err)
	b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), 12)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	lastValidRoot, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	preState, err := service.getBlockPreState(ctx, wsb.Block())
	require.NoError(t, err)
	postState, err := service.validateStateTransition(ctx, preState, wsb)
	require.NoError(t, err)
	require.NoError(t, service.savePostStateInfo(ctx, lastValidRoot, wsb, postState))
	roblock, err := consensusblocks.NewROBlockWithRoot(wsb, lastValidRoot)
	require.NoError(t, err)
	err = service.postBlockProcess(ctx, roblock, postState, false)
	require.NoError(t, err)
	// save the post state and the payload Hash of this block since it will
	// be the LVH
	validHeadState, err := service.HeadState(ctx)
	require.NoError(t, err)
	lvh := b.Block.Body.ExecutionPayload.BlockHash
	validjc := validHeadState.CurrentJustifiedCheckpoint()
	require.Equal(t, primitives.Epoch(0), validjc.Epoch)

	// import blocks 13 through 18 to justify 12
	for i := 13; i < 19; i++ {
		driftGenesisTime(service, int64(i), 0)
		st, err := service.HeadState(ctx)
		require.NoError(t, err)
		b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), primitives.Slot(i))
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)
		root, err := b.Block.HashTreeRoot()
		require.NoError(t, err)
		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
		require.NoError(t, err)
		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, false))
		_, err = service.updateCheckpoints(ctx)
		require.NoError(t, err)
	}
	// Check that we have justified the second epoch
	jc := service.cfg.ForkChoiceStore.JustifiedCheckpoint()
	require.Equal(t, primitives.Epoch(2), jc.Epoch)

	// import block 19 to find out that the whole chain 13--18 was in fact
	// invalid
	mockEngine = &mockExecution.EngineClient{ErrNewPayload: execution.ErrInvalidPayloadStatus, NewPayloadResp: lvh}
	service.cfg.ExecutionEngineCaller = mockEngine
	driftGenesisTime(service, 19, 0)
	st, err = service.HeadState(ctx)
	require.NoError(t, err)
	b, err = util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), 19)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	err = service.ReceiveBlock(ctx, wsb, root)
	require.ErrorContains(t, "received an INVALID payload from execution engine", err)

	// Check that the headroot/state are not in DB and restart the node
	blk, err := service.cfg.BeaconDB.HeadBlock(ctx)
	require.NoError(t, err) // HeadBlock returns no error when headroot == nil
	require.Equal(t, blk, nil)

	service.cfg.ForkChoiceStore = doublylinkedtree.New()
	justified, err := service.cfg.BeaconDB.JustifiedCheckpoint(ctx)
	require.NoError(t, err)

	jroot := bytesutil.ToBytes32(justified.Root)
	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, genesisState, jroot))
	service.cfg.ForkChoiceStore.SetBalancesByRooter(service.cfg.StateGen.BalancesByCheckpoint)
	require.NoError(t, service.StartFromSavedState(genesisState))

	// Both head caches start at the restored justified checkpoint.
	require.Equal(t, lastValidRoot, service.cfg.ForkChoiceStore.CachedHeadRoot())
	headRoot, err := service.HeadRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, lastValidRoot, bytesutil.ToBytes32(headRoot))
	require.Equal(t, true, service.cfg.ForkChoiceStore.IsCanonical(lastValidRoot))
	optimistic, err := service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, true, optimistic)

	// Check that the node's justified checkpoint does not agree with the
	// last valid state's justified checkpoint
	sjc := service.CurrentJustifiedCheckpt()
	require.Equal(t, primitives.Epoch(2), sjc.Epoch)

	// import another block based on the last valid head state
	mockEngine = &mockExecution.EngineClient{}
	service.cfg.ExecutionEngineCaller = mockEngine
	driftGenesisTime(service, 20, 0)
	b, err = util.GenerateFullBlockZond(validHeadState, keys, &util.BlockGenConfig{}, 20)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err = b.Block.HashTreeRoot()
	require.NoError(t, err)
	rwsb, err := consensusblocks.NewROBlock(wsb)
	require.NoError(t, err)
	// We use onBlockBatch here because the valid chain is missing in forkchoice
	require.NoError(t, service.onBlockBatch(ctx, []consensusblocks.ROBlock{rwsb}))
	// Check that the head is now VALID and the node is not optimistic
	require.Equal(t, root, service.cfg.ForkChoiceStore.CachedHeadRoot())
	headRoot, err = service.HeadRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, root, bytesutil.ToBytes32(headRoot))
	require.Equal(t, true, service.cfg.ForkChoiceStore.IsCanonical(root))

	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, false, optimistic)
}

func TestOnBlock_HandleBlockAttestations(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	st, keys := util.DeterministicGenesisStateZond(t, 256)
	stateRoot, err := st.HashTreeRoot(ctx)
	require.NoError(t, err, "Could not hash genesis state")

	require.NoError(t, service.saveGenesisData(ctx, st))

	genesis := blocks.NewGenesisBlock(stateRoot[:])
	wsb, err := consensusblocks.NewSignedBeaconBlock(genesis)
	require.NoError(t, err)
	require.NoError(t, service.cfg.BeaconDB.SaveBlock(ctx, wsb), "Could not save genesis block")
	parentRoot, err := genesis.Block.HashTreeRoot()
	require.NoError(t, err, "Could not get signing root")
	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, st, parentRoot), "Could not save genesis state")
	require.NoError(t, service.cfg.BeaconDB.SaveHeadBlockRoot(ctx, parentRoot), "Could not save genesis state")

	st, err = service.HeadState(ctx)
	require.NoError(t, err)
	b, err := util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), 1)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	preState, err := service.getBlockPreState(ctx, wsb.Block())
	require.NoError(t, err)
	postState, err := service.validateStateTransition(ctx, preState, wsb)
	require.NoError(t, err)
	require.NoError(t, service.savePostStateInfo(ctx, root, wsb, postState))
	roblock, err := consensusblocks.NewROBlockWithRoot(wsb, root)
	require.NoError(t, err)
	require.NoError(t, service.postBlockProcess(ctx, roblock, postState, false))

	st, err = service.HeadState(ctx)
	require.NoError(t, err)
	b, err = util.GenerateFullBlockZond(st, keys, util.DefaultBlockGenConfig(), 2)
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)

	// prepare another block that is not inserted
	st3, err := transition.ExecuteStateTransition(ctx, st, wsb)
	require.NoError(t, err)
	b3, err := util.GenerateFullBlockZond(st3, keys, util.DefaultBlockGenConfig(), 3)
	require.NoError(t, err)
	wsb3, err := consensusblocks.NewSignedBeaconBlock(b3)
	require.NoError(t, err)

	require.Equal(t, 1, len(wsb.Block().Body().Attestations()))
	a := wsb.Block().Body().Attestations()[0]
	r := bytesutil.ToBytes32(a.Data.BeaconBlockRoot)
	require.Equal(t, true, service.cfg.ForkChoiceStore.HasNode(r))

	require.Equal(t, 1, len(wsb.Block().Body().Attestations()))
	a3 := wsb3.Block().Body().Attestations()[0]
	r3 := bytesutil.ToBytes32(a3.Data.BeaconBlockRoot)
	require.Equal(t, false, service.cfg.ForkChoiceStore.HasNode(r3))

	require.NoError(t, service.handleBlockAttestations(ctx, wsb.Block()))
	require.Equal(t, 0, service.cfg.AttPool.ForkchoiceAttestationCount())
	require.NoError(t, service.handleBlockAttestations(ctx, wsb3.Block()))
	require.Equal(t, 1, len(service.cfg.AttPool.BlockAttestations()))
}

func TestFillMissingBlockPayloadId_DiffSlotExitEarly(t *testing.T) {
	logHook := logTest.NewGlobal()
	service, tr := minimalTestService(t)
	service.lateBlockTasks(tr.ctx)
	require.LogsDoNotContain(t, logHook, "could not perform late block tasks")
}

func TestFillMissingBlockPayloadId_PrepareAllPayloads(t *testing.T) {
	logHook := logTest.NewGlobal()
	resetCfg := features.InitWithReset(&features.Flags{
		PrepareAllPayloads: true,
	})
	defer resetCfg()

	service, tr := minimalTestService(t)
	service.lateBlockTasks(tr.ctx)
	require.LogsDoNotContain(t, logHook, "could not perform late block tasks")
}

// Test_postBlockProcess_EventSending verifies that postBlockProcess emits a
// BlockProcessed event after successful processing, and skips the event when
// processing fails before the deferred dispatcher is registered.
func Test_postBlockProcess_EventSending(t *testing.T) {
	t.Run("success sends BlockProcessed event", func(t *testing.T) {
		notifier := &blockchainTesting.MockStateNotifier{RecordEvents: true}
		service, tr := minimalTestService(t, WithStateNotifier(notifier))
		ctx, fcs := tr.ctx, tr.fcs

		gs, keys := util.DeterministicGenesisStateZond(t, 32)
		require.NoError(t, service.saveGenesisData(ctx, gs))
		require.NoError(t, fcs.UpdateFinalizedCheckpoint(&forkchoicetypes.Checkpoint{Root: service.originBlockRoot}))

		// Subscribe to the feed so the recording goroutine starts.
		_ = service.cfg.StateNotifier.StateFeed()

		blk, err := util.GenerateFullBlockZond(gs, keys, util.DefaultBlockGenConfig(), 1)
		require.NoError(t, err)
		r, err := blk.Block.HashTreeRoot()
		require.NoError(t, err)
		wsb, err := consensusblocks.NewSignedBeaconBlock(blk)
		require.NoError(t, err)
		require.NoError(t, fcs.NewSlot(ctx, 1))

		preState, err := service.getBlockPreState(ctx, wsb.Block())
		require.NoError(t, err)
		postState, err := service.validateStateTransition(ctx, preState, wsb)
		require.NoError(t, err)
		require.NoError(t, service.savePostStateInfo(ctx, r, wsb, postState))
		roblock, err := consensusblocks.NewROBlockWithRoot(wsb, r)
		require.NoError(t, err)

		require.NoError(t, service.postBlockProcess(ctx, roblock, postState, true))

		// The defer dispatches via a goroutine-backed feed; let it drain.
		time.Sleep(50 * time.Millisecond)

		found := false
		for _, evt := range notifier.ReceivedEvents() {
			if evt.Type != statefeed.BlockProcessed {
				continue
			}
			data, ok := evt.Data.(*statefeed.BlockProcessedData)
			require.Equal(t, true, ok, "Event data should be *statefeed.BlockProcessedData")
			require.Equal(t, r, data.BlockRoot)
			found = true
			break
		}
		require.Equal(t, true, found, "Expected a BlockProcessed event after successful processing")
	})

	t.Run("nil block returns before defer and emits no event", func(t *testing.T) {
		notifier := &blockchainTesting.MockStateNotifier{RecordEvents: true}
		service, tr := minimalTestService(t, WithStateNotifier(notifier))
		_ = service.cfg.StateNotifier.StateFeed()

		signed := &consensusblocks.SignedBeaconBlock{}
		roblock := consensusblocks.ROBlock{ReadOnlySignedBeaconBlock: signed}
		err := service.postBlockProcess(tr.ctx, roblock, nil, true)
		require.Equal(t, true, IsInvalidBlock(err))

		time.Sleep(50 * time.Millisecond)
		for _, evt := range notifier.ReceivedEvents() {
			require.NotEqual(t, statefeed.BlockProcessed, evt.Type,
				"BlockProcessed event must not fire when postBlockProcess returns before defer")
		}
	})
}

// TestLateBlockTasks_ForkchoiceWriteLock is a regression test for
// lateBlockTasks calling notifyForkchoiceUpdate — which mutates forkchoice
// (SetOptimisticToValid) — while holding only the forkchoice read lock. Under
// the read lock those writes raced with concurrent forkchoice readers; run
// with -race this test fails on the old locking and passes with the write lock.
func TestLateBlockTasks_ForkchoiceWriteLock(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx, beaconDB, fcs := tr.ctx, tr.db, tr.fcs

	// Wall clock two slots past genesis, head still at slot 0, so lateBlockTasks
	// gets past its "head is current" early return.
	service.SetGenesisTime(time.Now().Add(-time.Duration(2*params.BeaconConfig().SecondsPerSlot) * time.Second))
	fcs.SetGenesisTime(uint64(time.Now().Unix()) - 2*params.BeaconConfig().SecondsPerSlot)

	// An execution block as head so notifyForkchoiceUpdate reaches the engine
	// and then SetOptimisticToValid (the forkchoice write).
	payloadHash := [32]byte{'p'}
	b := util.NewBeaconBlockZond()
	b.Block.Body.ExecutionPayload.BlockHash = bytesutil.PadTo(payloadHash[:], 64)
	wsb := util.SaveBlock(t, ctx, beaconDB, b)
	headRoot, err := wsb.Block().HashTreeRoot()
	require.NoError(t, err)
	st, _ := util.DeterministicGenesisStateZond(t, 10)
	require.NoError(t, beaconDB.SaveState(ctx, st, headRoot))
	require.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, headRoot))

	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	fcState, fcRoot, err := prepareForkchoiceState(ctx, 0, headRoot, [32]byte{}, payloadHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, fcState, fcRoot))
	optimistic, err := fcs.IsOptimistic(headRoot)
	require.NoError(t, err)
	require.Equal(t, true, optimistic, "head must start optimistic so the FCU has something to write")

	service.head = &head{root: headRoot, block: wsb, state: st}
	service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{}
	// A known proposer for the next slot with no payload ID yet is what makes
	// lateBlockTasks issue the forkchoice update.
	service.cfg.ProposerSlotIndexCache.SetProposerAndPayloadIDs(service.CurrentSlot()+1, 0, [8]byte{}, [32]byte{})

	// Hammer forkchoice through a read-locked reader while lateBlockTasks runs.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = service.IsOptimisticForRoot(ctx, headRoot)
		}
	}()
	service.lateBlockTasks(ctx)
	close(stop)
	wg.Wait()

	// The forkchoice update really ran: the head is no longer optimistic.
	optimistic, err = fcs.IsOptimistic(headRoot)
	require.NoError(t, err)
	require.Equal(t, false, optimistic)
}

type lateBlockRecordingEngine struct {
	*mockExecution.EngineClient
	mu   sync.Mutex
	head [64]byte
}

func (e *lateBlockRecordingEngine) ForkchoiceUpdated(ctx context.Context, fcs *enginev1.ForkchoiceState, attr payloadattribute.Attributer) (*enginev1.PayloadIDBytes, []byte, error) {
	e.mu.Lock()
	e.head = bytesutil.ToBytes64(fcs.HeadBlockHash)
	e.mu.Unlock()
	return e.EngineClient.ForkchoiceUpdated(ctx, fcs, attr)
}

func (e *lateBlockRecordingEngine) lastHead() [64]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.head
}

func setupLateBlockTasksTest(t *testing.T) (*Service, context.Context, consensusblocks.ROBlock, consensusblocks.ROBlock, *lateBlockRecordingEngine) {
	t.Helper()
	engine := &lateBlockRecordingEngine{EngineClient: &mockExecution.EngineClient{
		ErrNewPayload:        execution.ErrAcceptedSyncingPayloadStatus,
		ErrForkchoiceUpdated: execution.ErrAcceptedSyncingPayloadStatus,
	}}
	service, tr := minimalTestService(t, WithExecutionEngineCaller(engine))
	genesis, keys := util.DeterministicGenesisStateZond(t, 64)
	seconds := params.BeaconConfig().SecondsPerSlot
	genesisTime := uint64(time.Now().Unix()) - 2*seconds - seconds/3
	require.NoError(t, genesis.SetGenesisTime(genesisTime))
	service.SetGenesisTime(time.Unix(int64(genesisTime), 0))
	require.NoError(t, service.saveGenesisData(tr.ctx, genesis))
	b1, err := util.GenerateFullBlockZond(genesis.Copy(), keys, util.DefaultBlockGenConfig(), 1)
	require.NoError(t, err)
	block1, err := consensusblocks.NewSignedBeaconBlock(b1)
	require.NoError(t, err)
	ro1, err := consensusblocks.NewROBlock(block1)
	require.NoError(t, err)
	require.NoError(t, service.ReceiveBlock(tr.ctx, ro1, ro1.Root()))
	st1, err := service.HeadState(tr.ctx)
	require.NoError(t, err)
	b2, err := util.GenerateFullBlockZond(st1, keys, util.DefaultBlockGenConfig(), 2)
	require.NoError(t, err)
	block2, err := consensusblocks.NewSignedBeaconBlock(b2)
	require.NoError(t, err)
	ro2, err := consensusblocks.NewROBlock(block2)
	require.NoError(t, err)
	service.cfg.ProposerSlotIndexCache.SetProposerAndPayloadIDs(service.CurrentSlot()+1, 0, [8]byte{}, [32]byte{})
	return service, tr.ctx, ro1, ro2, engine
}

// Pause one acquisition without holding the store lock so a block import can
// win the lock before the delayed task, without relying on scheduler timing.
type lateBlockForkchoiceLock struct {
	forkchoice.ForkChoicer
	pause   atomic.Bool
	waiting chan struct{}
	resume  chan struct{}
}

func (f *lateBlockForkchoiceLock) Lock() {
	if f.pause.CompareAndSwap(true, false) {
		close(f.waiting)
		<-f.resume
	}
	f.ForkChoicer.Lock()
}

func TestLateBlockTasks_ConcurrentHeadChange(t *testing.T) {
	service, ctx, oldHead, newHead, engine := setupLateBlockTasksTest(t)
	engine.ErrForkchoiceUpdated = nil
	engine.PayloadIDBytes = &enginev1.PayloadIDBytes{1}
	gate := &lateBlockForkchoiceLock{
		ForkChoicer: service.cfg.ForkChoiceStore,
		waiting:     make(chan struct{}),
		resume:      make(chan struct{}),
	}
	gate.pause.Store(true)
	service.cfg.ForkChoiceStore = gate
	done := make(chan struct{})
	go func() {
		service.lateBlockTasks(ctx)
		close(done)
	}()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.resume) }) }
	defer func() {
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("late block tasks did not finish")
		}
	}()
	select {
	case <-gate.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("late block tasks did not reach forkchoice lock")
	}
	// Publish the newer head while the delayed task is waiting for the lock.
	require.NoError(t, service.ReceiveBlockBatch(ctx, []consensusblocks.ROBlock{newHead}))
	newPayload, err := newHead.Block().Body().Execution()
	require.NoError(t, err)
	wantPayloadHash := bytesutil.ToBytes64(newPayload.BlockHash())
	require.Equal(t, wantPayloadHash, engine.lastHead())
	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("late block tasks did not finish")
	}
	require.Equal(t, wantPayloadHash, engine.lastHead(), "delayed FCU must use the new head")
	require.Equal(t, newHead.Root(), service.CachedHeadRoot())
	serviceRoot, err := service.HeadRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, newHead.Root(), bytesutil.ToBytes32(serviceRoot))
	_, oldPayloadID, _ := service.cfg.ProposerSlotIndexCache.GetProposerPayloadIDs(service.CurrentSlot()+1, oldHead.Root())
	require.Equal(t, [8]byte{}, oldPayloadID, "payload ID must not be cached under the old head root")
	service.UpdateHead(ctx, service.CurrentSlot())
	require.Equal(t, wantPayloadHash, engine.lastHead())
}

func TestLateBlockTasks_RefreshHeadOptimisticStatus(t *testing.T) {
	service, ctx, headBlock, _, engine := setupLateBlockTasksTest(t)
	optimistic, err := service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, true, optimistic)
	require.Equal(t, true, service.head.slot+2 >= service.CurrentSlot(), "exercise recent-head fast path")
	engine.ErrForkchoiceUpdated = nil
	engine.PayloadIDBytes = &enginev1.PayloadIDBytes{1}
	service.lateBlockTasks(ctx)
	optimistic, err = service.IsOptimisticForRoot(ctx, headBlock.Root())
	require.NoError(t, err)
	require.Equal(t, false, optimistic, "execution engine validated the current head")
	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, false, optimistic, "VALID must refresh the cached head status")
	service.UpdateHead(ctx, service.CurrentSlot())
	root, err := service.HeadRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, headBlock.Root(), bytesutil.ToBytes32(root))
	optimistic, err = service.IsOptimistic(ctx)
	require.NoError(t, err)
	require.Equal(t, false, optimistic)
}

func TestPostBlockProcess_RetainedHeadOptimism(t *testing.T) {
	reset := features.InitWithReset(&features.Flags{})
	defer reset()
	for _, tt := range []struct {
		name       string
		payloadErr error
		optimistic bool
	}{
		{name: "valid descendant"},
		{name: "syncing descendant", payloadErr: execution.ErrAcceptedSyncingPayloadStatus, optimistic: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service, ctx, oldHead, child, engine := setupLateBlockTasksTest(t)
			require.NoError(t, service.cfg.ForkChoiceStore.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{Root: service.originBlockRoot}))
			optimistic, err := service.IsOptimistic(ctx)
			require.NoError(t, err)
			require.Equal(t, true, optimistic)
			engine.ErrNewPayload = tt.payloadErr
			require.NoError(t, service.ReceiveBlock(ctx, child, child.Root()))
			require.Equal(t, child.Root(), service.CachedHeadRoot())
			root, err := service.HeadRoot(ctx)
			require.NoError(t, err)
			require.Equal(t, oldHead.Root(), bytesutil.ToBytes32(root), "late reorg optimization retains the parent as service head")
			require.Equal(t, true, service.head.slot+2 >= service.CurrentSlot(), "exercise recent-head fast path")
			optimistic, err = service.IsOptimisticForRoot(ctx, oldHead.Root())
			require.NoError(t, err)
			require.Equal(t, tt.optimistic, optimistic)
			optimistic, err = service.IsOptimistic(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.optimistic, optimistic, "cached head must reflect validation of descendants")
		})
	}
}

// stateSaveFailingDB passes everything through to the real database except
// state saves, which fail once failing is set, the way a database error does.
type stateSaveFailingDB struct {
	db.HeadAccessDatabase
	failing atomic.Bool
}

func (d *stateSaveFailingDB) SaveState(ctx context.Context, st state.ReadOnlyBeaconState, root [32]byte) error {
	if d.failing.Load() {
		return errors.New("disk full")
	}
	return d.HeadAccessDatabase.SaveState(ctx, st, root)
}

// A failed state save rolls the block back. A state the state manager already
// holds in its caches for that root (an earlier import attempt stored it) must
// go with the block: a cached state for a deleted block would be served to
// direct lookups of that root.
func TestSavePostStateInfo_FailedStateSaveClearsCaches(t *testing.T) {
	s, tr := minimalTestService(t)
	failingDB := &stateSaveFailingDB{HeadAccessDatabase: tr.db}
	sg := stategen.New(failingDB, tr.fcs)
	s.cfg.BeaconDB, s.cfg.StateGen = failingDB, sg

	// A block and state at a hot-state spill slot: with the spill enabled the
	// state save writes the state to the database, which is where it fails.
	st, _ := util.DeterministicGenesisStateZond(t, 8)
	require.NoError(t, st.SetSlot(128))
	b := util.NewBeaconBlockZond()
	b.Block.Slot = 128
	wsb, err := consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	root, err := wsb.Block().HashTreeRoot()
	require.NoError(t, err)
	sg.EnableSaveHotStateToDB(tr.ctx)
	require.NoError(t, sg.SaveState(tr.ctx, root, st)) // the earlier attempt: cached
	require.Equal(t, true, sg.StateByRootIfCached(root) != nil)

	failingDB.failing.Store(true)
	require.ErrorContains(t, "disk full", s.savePostStateInfo(tr.ctx, root, wsb, st))

	require.Equal(t, false, tr.db.HasBlock(tr.ctx, root), "the block must be rolled back")
	require.Equal(t, true, sg.StateByRootIfCached(root) == nil, "no state may stay cached for the rolled-back block")
}
