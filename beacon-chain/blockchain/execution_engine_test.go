package blockchain

import (
	"context"
	"errors"
	"testing"
	"time"

	logTest "github.com/sirupsen/logrus/hooks/test"
	"github.com/theQRL/go-qrl/common"
	gqrltypes "github.com/theQRL/go-qrl/core/types"
	"github.com/theQRL/qrysm/beacon-chain/cache"
	"github.com/theQRL/qrysm/beacon-chain/core/blocks"
	"github.com/theQRL/qrysm/beacon-chain/db"
	"github.com/theQRL/qrysm/beacon-chain/execution"
	mockExecution "github.com/theQRL/qrysm/beacon-chain/execution/testing"
	"github.com/theQRL/qrysm/beacon-chain/forkchoice"
	forkchoicetypes "github.com/theQRL/qrysm/beacon-chain/forkchoice/types"
	bstate "github.com/theQRL/qrysm/beacon-chain/state"
	state_native "github.com/theQRL/qrysm/beacon-chain/state/state-native"
	"github.com/theQRL/qrysm/beacon-chain/state/stategen"
	"github.com/theQRL/qrysm/beacon-chain/verification"
	"github.com/theQRL/qrysm/config/features"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	consensusblocks "github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/interfaces"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	v1 "github.com/theQRL/qrysm/proto/engine/v1"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
)

func Test_NotifyForkchoiceUpdate_GetPayloadAttrErrorCanContinue(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx, beaconDB, fcs := tr.ctx, tr.db, tr.fcs

	zondBlk1 := util.SaveBlock(t, ctx, beaconDB, util.NewBeaconBlockZond())
	zondBlk1Root, err := zondBlk1.Block().HashTreeRoot()
	require.NoError(t, err)
	zondBlk2 := util.SaveBlock(t, ctx, beaconDB, util.NewBeaconBlockZond())
	zondBlk2Root, err := zondBlk2.Block().HashTreeRoot()
	require.NoError(t, err)

	st, _ := util.DeterministicGenesisStateZond(t, 10)
	service.head = &head{
		state: st,
	}

	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	state, blkRoot, err := prepareForkchoiceState(ctx, 0, [32]byte{}, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 1, zondBlk1Root, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 2, zondBlk2Root, zondBlk1Root, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))

	b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{
		Body: &qrysmpb.BeaconBlockBodyZond{
			ExecutionPayload: &v1.ExecutionPayloadZond{},
		},
	})
	require.NoError(t, err)

	pid := &v1.PayloadIDBytes{1}
	service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{PayloadIDBytes: pid}
	st, _ = util.DeterministicGenesisStateZond(t, 1)
	require.NoError(t, beaconDB.SaveState(ctx, st, zondBlk2Root))
	require.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, zondBlk2Root))

	// Intentionally generate a bad state such that `hash_tree_root` fails during `process_slot`
	s, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{})
	require.NoError(t, err)
	arg := &notifyForkchoiceUpdateArg{
		headState: s,
		headRoot:  [32]byte{},
		headBlock: b,
	}

	service.cfg.ProposerSlotIndexCache.SetProposerAndPayloadIDs(1, 0, [8]byte{}, [32]byte{})
	got, err := service.notifyForkchoiceUpdate(ctx, arg)
	require.NoError(t, err)
	// notifyForkchoiceUpdate now returns (nil, nil) when HeadBlockHash is
	// empty/zero AND the headRoot is not the genesis root (defensive guard).
	require.Equal(t, (*v1.PayloadIDBytes)(nil), got)
	_ = pid
}

func Test_NotifyForkchoiceUpdate(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx, beaconDB, fcs := tr.ctx, tr.db, tr.fcs

	zondBlk1 := util.SaveBlock(t, ctx, beaconDB, util.NewBeaconBlockZond())
	zondBlk1Root, err := zondBlk1.Block().HashTreeRoot()
	require.NoError(t, err)
	zondBlk2 := util.SaveBlock(t, ctx, beaconDB, util.NewBeaconBlockZond())
	zondBlk2Root, err := zondBlk2.Block().HashTreeRoot()
	require.NoError(t, err)
	st, _ := util.DeterministicGenesisStateZond(t, 10)
	service.head = &head{
		state: st,
	}
	badHash := [64]byte{'h'}

	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	state, blkRoot, err := prepareForkchoiceState(ctx, 0, [32]byte{}, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 1, zondBlk1Root, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 2, zondBlk2Root, zondBlk1Root, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))

	tests := []struct {
		name             string
		blk              interfaces.ReadOnlyBeaconBlock
		headRoot         [32]byte
		finalizedRoot    [32]byte
		justifiedRoot    [32]byte
		newForkchoiceErr error
		errString        string
	}{
		{
			name: "zond block",
			blk: func() interfaces.ReadOnlyBeaconBlock {
				b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{Body: &qrysmpb.BeaconBlockBodyZond{}})
				require.NoError(t, err)
				return b
			}(),
		},
		{
			name: "not execution block",
			blk: func() interfaces.ReadOnlyBeaconBlock {
				b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{
					Body: &qrysmpb.BeaconBlockBodyZond{
						ExecutionPayload: &v1.ExecutionPayloadZond{
							ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
							FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
							StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
							ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
							LogsBloom:     make([]byte, fieldparams.LogsBloomLength),
							PrevRandao:    make([]byte, fieldparams.RandaoMixLength),
							BaseFeePerGas: make([]byte, fieldparams.RootLength),
							BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
						},
					},
				})
				require.NoError(t, err)
				return b
			}(),
		},
		{
			name: "happy case: finalized root is zond block",
			blk: func() interfaces.ReadOnlyBeaconBlock {
				b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{
					Body: &qrysmpb.BeaconBlockBodyZond{
						ExecutionPayload: &v1.ExecutionPayloadZond{},
					},
				})
				require.NoError(t, err)
				return b
			}(),
			finalizedRoot: zondBlk1Root,
			justifiedRoot: zondBlk1Root,
		},
		{
			name: "happy case: finalized root is bellatrix block",
			blk: func() interfaces.ReadOnlyBeaconBlock {
				b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{
					Body: &qrysmpb.BeaconBlockBodyZond{
						ExecutionPayload: &v1.ExecutionPayloadZond{},
					},
				})
				require.NoError(t, err)
				return b
			}(),
			finalizedRoot: zondBlk2Root,
			justifiedRoot: zondBlk2Root,
		},
		{
			name: "forkchoice updated with optimistic block",
			blk: func() interfaces.ReadOnlyBeaconBlock {
				b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{
					Body: &qrysmpb.BeaconBlockBodyZond{
						ExecutionPayload: &v1.ExecutionPayloadZond{},
					},
				})
				require.NoError(t, err)
				return b
			}(),
			newForkchoiceErr: execution.ErrAcceptedSyncingPayloadStatus,
			finalizedRoot:    zondBlk2Root,
			justifiedRoot:    zondBlk2Root,
		},
		{
			name: "forkchoice updated with invalid block",
			blk: func() interfaces.ReadOnlyBeaconBlock {
				b, err := consensusblocks.NewBeaconBlock(&qrysmpb.BeaconBlockZond{
					Body: &qrysmpb.BeaconBlockBodyZond{
						// Non-empty BlockHash so the new genesis-FCU guard
						// does not short-circuit before the engine call.
						ExecutionPayload: &v1.ExecutionPayloadZond{BlockHash: badHash[:]},
					},
				})
				require.NoError(t, err)
				return b
			}(),
			newForkchoiceErr: execution.ErrInvalidPayloadStatus,
			finalizedRoot:    zondBlk2Root,
			justifiedRoot:    zondBlk2Root,
			headRoot:         [32]byte{'a'},
			errString:        ErrInvalidPayload.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _ := util.DeterministicGenesisStateZond(t, 1)
			header, err := st.LatestExecutionPayloadHeader()
			require.NoError(t, err)
			header.Proto().(*v1.ExecutionPayloadHeaderZond).BlockHash = bytesutil.PadTo([]byte{'g'}, 64)
			require.NoError(t, st.SetLatestExecutionPayloadHeader(header))
			// Reject the requested head while accepting the genesis fallback.
			service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{
				ErrForkchoiceUpdated: tt.newForkchoiceErr,
				OverrideValidHash:    bytesutil.ToBytes64(header.BlockHash()),
			}
			require.NoError(t, beaconDB.SaveState(ctx, st, tt.finalizedRoot))
			require.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, tt.finalizedRoot))
			arg := &notifyForkchoiceUpdateArg{
				headState: st,
				headRoot:  tt.headRoot,
				headBlock: tt.blk,
			}
			_, err = service.notifyForkchoiceUpdate(ctx, arg)
			if tt.errString != "" {
				require.ErrorContains(t, tt.errString, err)
				if tt.errString == ErrInvalidPayload.Error() {
					require.Equal(t, true, IsInvalidBlock(err))
					require.Equal(t, tt.headRoot, InvalidBlockRoot(err)) // Head root should be invalid. Not block root!
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func Test_NotifyForkchoiceUpdate_NIlLVH(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx, beaconDB, fcs := tr.ctx, tr.db, tr.fcs

	// Prepare blocks
	ba := util.NewBeaconBlockZond()
	ba.Block.Body.ExecutionPayload.BlockNumber = 1
	wba := util.SaveBlock(t, ctx, beaconDB, ba)
	bra, err := wba.Block().HashTreeRoot()
	require.NoError(t, err)

	bb := util.NewBeaconBlockZond()
	bb.Block.Body.ExecutionPayload.BlockNumber = 2
	wbb := util.SaveBlock(t, ctx, beaconDB, bb)
	brb, err := wbb.Block().HashTreeRoot()
	require.NoError(t, err)

	bc := util.NewBeaconBlockZond()
	pc := [64]byte{'C'}
	bc.Block.Body.ExecutionPayload.BlockHash = pc[:]
	bc.Block.Body.ExecutionPayload.BlockNumber = 3
	wbc := util.SaveBlock(t, ctx, beaconDB, bc)
	brc, err := wbc.Block().HashTreeRoot()
	require.NoError(t, err)

	bd := util.NewBeaconBlockZond()
	pd := [64]byte{'D'}
	bd.Block.Body.ExecutionPayload.BlockHash = pd[:]
	bd.Block.Body.ExecutionPayload.BlockNumber = 4
	bd.Block.ParentRoot = brc[:]
	wbd := util.SaveBlock(t, ctx, beaconDB, bd)
	brd, err := wbd.Block().HashTreeRoot()
	require.NoError(t, err)

	fcs.SetBalancesByRooter(func(context.Context, *forkchoicetypes.Checkpoint) (*forkchoicetypes.JustifiedBalances, error) {
		return &forkchoicetypes.JustifiedBalances{Balances: []uint64{50, 100, 200}, TotalActiveBalance: 350}, nil
	})
	require.NoError(t, fcs.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{}))
	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	state, blkRoot, err := prepareForkchoiceState(ctx, 1, bra, [32]byte{}, [32]byte{'A'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 2, brb, bra, [32]byte{'B'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 3, brc, brb, [32]byte{'C'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 4, brd, brc, [32]byte{'D'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))

	// Prepare Engine Mock to return invalid LVH =  nil
	service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{ErrForkchoiceUpdated: execution.ErrInvalidPayloadStatus, OverrideValidHash: [64]byte{'C'}}
	st, _ := util.DeterministicGenesisStateZond(t, 1)
	service.head = &head{
		state: st,
		block: wba,
	}

	require.NoError(t, beaconDB.SaveState(ctx, st, bra))
	require.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, bra))
	a := &notifyForkchoiceUpdateArg{
		headState: st,
		headBlock: wbd.Block(),
		headRoot:  brd,
	}
	_, err = service.notifyForkchoiceUpdate(ctx, a)
	require.Equal(t, true, IsInvalidBlock(err))
	require.Equal(t, brd, InvalidBlockRoot(err))
	require.Equal(t, brd, InvalidAncestorRoots(err)[0])
	require.Equal(t, 1, len(InvalidAncestorRoots(err)))
}

//
//
//  A <- B <- C <- D
//       \
//         ---------- E <- F
//                     \
//                       ------ G
// D is the current head, attestations for F and G come late, both are invalid.
// We switch recursively to F then G and finally to D.
//
// We test:
// 1. forkchoice removes blocks F and G from the forkchoice implementation
// 2. forkchoice removes the weights of these blocks
// 3. the blockchain package calls fcu to obtain heads G -> F -> D.

func Test_NotifyForkchoiceUpdateRecursive_DoublyLinkedTree(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx, beaconDB, fcs := tr.ctx, tr.db, tr.fcs

	// Prepare blocks
	ba := util.NewBeaconBlockZond()
	ba.Block.Body.ExecutionPayload.BlockNumber = 1
	wba := util.SaveBlock(t, ctx, beaconDB, ba)
	bra, err := wba.Block().HashTreeRoot()
	require.NoError(t, err)

	bb := util.NewBeaconBlockZond()
	bb.Block.Body.ExecutionPayload.BlockNumber = 2
	wbb := util.SaveBlock(t, ctx, beaconDB, bb)
	brb, err := wbb.Block().HashTreeRoot()
	require.NoError(t, err)

	bc := util.NewBeaconBlockZond()
	bc.Block.Body.ExecutionPayload.BlockNumber = 3
	wbc := util.SaveBlock(t, ctx, beaconDB, bc)
	brc, err := wbc.Block().HashTreeRoot()
	require.NoError(t, err)

	bd := util.NewBeaconBlockZond()
	pd := [64]byte{'D'}
	bd.Block.Body.ExecutionPayload.BlockHash = pd[:]
	bd.Block.Body.ExecutionPayload.BlockNumber = 4
	wbd := util.SaveBlock(t, ctx, beaconDB, bd)
	brd, err := wbd.Block().HashTreeRoot()
	require.NoError(t, err)

	be := util.NewBeaconBlockZond()
	pe := [64]byte{'E'}
	be.Block.Body.ExecutionPayload.BlockHash = pe[:]
	be.Block.Body.ExecutionPayload.BlockNumber = 5
	wbe := util.SaveBlock(t, ctx, beaconDB, be)
	bre, err := wbe.Block().HashTreeRoot()
	require.NoError(t, err)

	bf := util.NewBeaconBlockZond()
	pf := [64]byte{'F'}
	bf.Block.Body.ExecutionPayload.BlockHash = pf[:]
	bf.Block.Body.ExecutionPayload.BlockNumber = 6
	bf.Block.ParentRoot = bre[:]
	wbf := util.SaveBlock(t, ctx, beaconDB, bf)
	brf, err := wbf.Block().HashTreeRoot()
	require.NoError(t, err)

	bg := util.NewBeaconBlockZond()
	bg.Block.Body.ExecutionPayload.BlockNumber = 7
	pg := [64]byte{'G'}
	bg.Block.Body.ExecutionPayload.BlockHash = pg[:]
	bg.Block.ParentRoot = bre[:]
	wbg := util.SaveBlock(t, ctx, beaconDB, bg)
	brg, err := wbg.Block().HashTreeRoot()
	require.NoError(t, err)

	fcs.SetBalancesByRooter(func(context.Context, *forkchoicetypes.Checkpoint) (*forkchoicetypes.JustifiedBalances, error) {
		return &forkchoicetypes.JustifiedBalances{Balances: []uint64{50, 100, 200}, TotalActiveBalance: 350}, nil
	})
	require.NoError(t, fcs.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{}))
	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	state, blkRoot, err := prepareForkchoiceState(ctx, 0, bra, [32]byte{}, [32]byte{'A'}, ojc, ofc)
	require.NoError(t, err)

	bState, _ := util.DeterministicGenesisStateZond(t, 10)
	require.NoError(t, beaconDB.SaveState(ctx, bState, bra))
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 2, brb, bra, [32]byte{'B'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 3, brc, brb, [32]byte{'C'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 4, brd, brc, [32]byte{'D'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 5, bre, brb, [32]byte{'E'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 6, brf, bre, [32]byte{'F'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 7, brg, bre, [32]byte{'G'}, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))

	// Insert Attestations to D, F and G so that they have higher weight than D
	// Ensure G is head
	fcs.ProcessAttestation(ctx, []uint64{0}, brd, 1)
	fcs.ProcessAttestation(ctx, []uint64{1}, brf, 1)
	fcs.ProcessAttestation(ctx, []uint64{2}, brg, 1)
	fcs.SetBalancesByRooter(service.cfg.StateGen.BalancesByCheckpoint)
	jc := &forkchoicetypes.Checkpoint{Epoch: 0, Root: bra}
	require.NoError(t, fcs.UpdateJustifiedCheckpoint(ctx, jc))
	fcs.SetBalancesByRooter(func(context.Context, *forkchoicetypes.Checkpoint) (*forkchoicetypes.JustifiedBalances, error) {
		return &forkchoicetypes.JustifiedBalances{Balances: []uint64{50, 100, 200}, TotalActiveBalance: 350}, nil
	})
	require.NoError(t, fcs.UpdateJustifiedCheckpoint(ctx, &forkchoicetypes.Checkpoint{}))
	headRoot, err := fcs.Head(ctx)
	require.NoError(t, err)
	require.Equal(t, brg, headRoot)

	// Prepare Engine Mock to return invalid unless head is D, LVH =  E
	service.cfg.ExecutionEngineCaller = &mockExecution.EngineClient{ErrForkchoiceUpdated: execution.ErrInvalidPayloadStatus, ForkChoiceUpdatedResp: pe[:], OverrideValidHash: [64]byte{'D'}}
	st, _ := util.DeterministicGenesisStateZond(t, 1)
	service.head = &head{
		state: st,
		block: wba,
	}

	require.NoError(t, beaconDB.SaveState(ctx, st, bra))
	require.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, bra))
	a := &notifyForkchoiceUpdateArg{
		headState: st,
		headBlock: wbg.Block(),
		headRoot:  brg,
	}
	_, err = service.notifyForkchoiceUpdate(ctx, a)
	require.Equal(t, true, IsInvalidBlock(err))
	// Keep the original rejected head and every branch removed during recovery.
	require.Equal(t, brg, InvalidBlockRoot(err))
	require.DeepEqual(t, [][32]byte{brg, brf}, InvalidAncestorRoots(err))

	// Ensure Head is D
	headRoot, err = fcs.Head(ctx)
	require.NoError(t, err)
	require.Equal(t, brd, headRoot)

	// Ensure F and G where removed but their parent E wasn't
	require.Equal(t, false, fcs.HasNode(brf))
	require.Equal(t, false, fcs.HasNode(brg))
	require.Equal(t, true, fcs.HasNode(bre))
}

type invalidRecoveryForkChoice struct {
	forkchoice.ForkChoicer
	invalidationErr error
	headErr         error
}

func (f *invalidRecoveryForkChoice) SetOptimisticToInvalid(ctx context.Context, root, parent [32]byte, lastValid [64]byte) ([][32]byte, error) {
	if f.invalidationErr != nil {
		return nil, f.invalidationErr
	}
	return f.ForkChoicer.SetOptimisticToInvalid(ctx, root, parent, lastValid)
}

func (f *invalidRecoveryForkChoice) Head(ctx context.Context) ([32]byte, error) {
	if f.headErr != nil {
		return [32]byte{}, f.headErr
	}
	return f.ForkChoicer.Head(ctx)
}

type invalidRecoveryDB struct {
	db.HeadAccessDatabase
	root        [32]byte
	blockErr    error
	stateErr    error
	saveHeadErr error
}

func (d *invalidRecoveryDB) Block(ctx context.Context, root [32]byte) (interfaces.ReadOnlySignedBeaconBlock, error) {
	if root == d.root && d.blockErr != nil {
		return nil, d.blockErr
	}
	return d.HeadAccessDatabase.Block(ctx, root)
}

func (d *invalidRecoveryDB) State(ctx context.Context, root [32]byte) (bstate.BeaconState, error) {
	if root == d.root && d.stateErr != nil {
		return nil, d.stateErr
	}
	return d.HeadAccessDatabase.State(ctx, root)
}

func (d *invalidRecoveryDB) SaveHeadBlockRoot(ctx context.Context, root [32]byte) error {
	if root == d.root && d.saveHeadErr != nil {
		return d.saveHeadErr
	}
	return d.HeadAccessDatabase.SaveHeadBlockRoot(ctx, root)
}

func Test_NotifyForkchoiceUpdate_InvalidRecoveryErrors(t *testing.T) {
	for _, failure := range []string{"invalidation", "head selection", "block lookup", "state lookup", "head persistence"} {
		t.Run(failure, func(t *testing.T) {
			f := newBatchExecutionFixture(t, 2)
			validPayload, err := f.blks[0].Block().Body().Execution()
			require.NoError(t, err)
			f.engine.ErrForkchoiceUpdated = execution.ErrInvalidPayloadStatus
			f.engine.ForkChoiceUpdatedResp = validPayload.BlockHash()
			f.engine.OverrideValidHash = bytesutil.ToBytes64(validPayload.BlockHash())
			recoveryErr := errors.New("temporary " + failure + " failure")
			fc := &invalidRecoveryForkChoice{ForkChoicer: f.s.cfg.ForkChoiceStore}
			beaconDB := &invalidRecoveryDB{HeadAccessDatabase: f.s.cfg.BeaconDB, root: f.blks[0].Root()}
			f.s.cfg.ForkChoiceStore = fc
			f.s.cfg.BeaconDB = beaconDB
			switch failure {
			case "invalidation":
				fc.invalidationErr = recoveryErr
			case "head selection":
				fc.headErr = recoveryErr
			case "block lookup":
				beaconDB.blockErr = recoveryErr
				f.s.initSyncBlocksLock.Lock()
				delete(f.s.initSyncBlocks, f.blks[0].Root())
				f.s.initSyncBlocksLock.Unlock()
			case "state lookup":
				require.NoError(t, beaconDB.SaveState(f.ctx, f.states[1], f.blks[0].Root()))
				beaconDB.stateErr = recoveryErr
				// Use an empty state cache so recovery reads the replacement state from DB.
				f.s.cfg.StateGen = stategen.New(beaconDB, fc)
			case "head persistence":
				beaconDB.saveHeadErr = recoveryErr
			}
			fc.Lock()
			defer fc.Unlock()
			_, err = f.s.notifyForkchoiceUpdate(f.ctx, &notifyForkchoiceUpdateArg{
				headState: f.states[2],
				headRoot:  f.blks[1].Root(),
				headBlock: f.blks[1].Block(),
			})
			require.ErrorContains(t, "received an INVALID payload", err)
			require.Equal(t, true, errors.Is(err, recoveryErr))
			require.Equal(t, true, errors.Is(err, verification.ErrInvalid))
			require.Equal(t, true, IsInvalidBlock(err))
			require.Equal(t, f.blks[1].Root(), InvalidBlockRoot(err))
			require.Equal(t, bytesutil.ToBytes64(validPayload.BlockHash()), InvalidBlockLVH(err))
			if failure != "invalidation" {
				require.DeepEqual(t, [][32]byte{f.blks[1].Root()}, InvalidAncestorRoots(err))
				require.Equal(t, false, fc.HasNode(f.blks[1].Root()))
			}
		})
	}
}

func Test_NotifyNewPayload(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx, fcs := tr.ctx, tr.fcs

	zondState, _ := util.DeterministicGenesisStateZond(t, 1)

	blk := &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Slot: 1,
			Body: &qrysmpb.BeaconBlockBodyZond{
				ExecutionPayload: &v1.ExecutionPayloadZond{
					BlockNumber:   1,
					ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
					FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
					StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
					ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
					LogsBloom:     make([]byte, fieldparams.LogsBloomLength),
					PrevRandao:    make([]byte, fieldparams.RandaoMixLength),
					BaseFeePerGas: make([]byte, fieldparams.RootLength),
					BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
				},
			},
		},
	}
	zondBlk, err := consensusblocks.NewSignedBeaconBlock(util.HydrateSignedBeaconBlockZond(blk))
	require.NoError(t, err)
	st := params.BeaconConfig().SlotsPerEpoch.Mul(uint64(epochsSinceFinalitySaveHotStateDB))
	service.genesisTime = time.Now().Add(time.Duration(-1*int64(st)*int64(params.BeaconConfig().SecondsPerSlot)) * time.Second)
	r, err := zondBlk.Block().HashTreeRoot()
	require.NoError(t, err)
	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	state, blkRoot, err := prepareForkchoiceState(ctx, 0, [32]byte{}, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	state, blkRoot, err = prepareForkchoiceState(ctx, 1, r, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))

	tests := []struct {
		postState      bstate.BeaconState
		invalidBlock   bool
		isValidPayload bool
		blk            interfaces.ReadOnlySignedBeaconBlock
		newPayloadErr  error
		errString      string
		name           string
	}{
		{
			name:           "nil beacon block",
			postState:      zondState,
			errString:      "signed beacon block can't be nil",
			isValidPayload: false,
		},
		{
			name:           "new payload with optimistic block",
			postState:      zondState,
			blk:            zondBlk,
			newPayloadErr:  execution.ErrAcceptedSyncingPayloadStatus,
			isValidPayload: false,
		},
		{
			name:           "new payload with invalid block",
			postState:      zondState,
			blk:            zondBlk,
			newPayloadErr:  execution.ErrInvalidPayloadStatus,
			errString:      ErrInvalidPayload.Error(),
			isValidPayload: false,
			invalidBlock:   true,
		},
		{
			name:      "not at merge transition",
			postState: zondState,
			blk: func() interfaces.ReadOnlySignedBeaconBlock {
				blk := &qrysmpb.SignedBeaconBlockZond{
					Block: &qrysmpb.BeaconBlockZond{
						Body: &qrysmpb.BeaconBlockBodyZond{
							ExecutionPayload: &v1.ExecutionPayloadZond{
								ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
								FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
								StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
								ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
								LogsBloom:     make([]byte, fieldparams.LogsBloomLength),
								PrevRandao:    make([]byte, fieldparams.RandaoMixLength),
								BaseFeePerGas: make([]byte, fieldparams.RootLength),
								BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
							},
						},
					},
				}
				b, err := consensusblocks.NewSignedBeaconBlock(blk)
				require.NoError(t, err)
				return b
			}(),
			isValidPayload: true,
		},
		{
			name:      "happy case",
			postState: zondState,
			blk: func() interfaces.ReadOnlySignedBeaconBlock {
				blk := &qrysmpb.SignedBeaconBlockZond{
					Block: &qrysmpb.BeaconBlockZond{
						Body: &qrysmpb.BeaconBlockBodyZond{
							ExecutionPayload: &v1.ExecutionPayloadZond{
								ParentHash: bytesutil.PadTo([]byte{'a'}, fieldparams.ExecutionBlockHashLength),
							},
						},
					},
				}
				b, err := consensusblocks.NewSignedBeaconBlock(blk)
				require.NoError(t, err)
				return b
			}(),
			isValidPayload: true,
		},
		{
			name:      "undefined error from ee",
			postState: zondState,
			blk: func() interfaces.ReadOnlySignedBeaconBlock {
				blk := &qrysmpb.SignedBeaconBlockZond{
					Block: &qrysmpb.BeaconBlockZond{
						Body: &qrysmpb.BeaconBlockBodyZond{
							ExecutionPayload: &v1.ExecutionPayloadZond{
								ParentHash: bytesutil.PadTo([]byte{'a'}, fieldparams.ExecutionBlockHashLength),
							},
						},
					},
				}
				b, err := consensusblocks.NewSignedBeaconBlock(blk)
				require.NoError(t, err)
				return b
			}(),
			newPayloadErr: ErrUndefinedExecutionEngineError,
			errString:     ErrUndefinedExecutionEngineError.Error(),
		},
		{
			name:      "invalid block hash error from ee",
			postState: zondState,
			blk: func() interfaces.ReadOnlySignedBeaconBlock {
				blk := &qrysmpb.SignedBeaconBlockZond{
					Block: &qrysmpb.BeaconBlockZond{
						Body: &qrysmpb.BeaconBlockBodyZond{
							ExecutionPayload: &v1.ExecutionPayloadZond{
								ParentHash: bytesutil.PadTo([]byte{'a'}, fieldparams.ExecutionBlockHashLength),
							},
						},
					},
				}
				b, err := consensusblocks.NewSignedBeaconBlock(blk)
				require.NoError(t, err)
				return b
			}(),
			newPayloadErr: execution.ErrInvalidBlockHashPayloadStatus,
			errString:     ErrInvalidBlockHashPayloadStatus.Error(),
			invalidBlock:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &mockExecution.EngineClient{ErrNewPayload: tt.newPayloadErr, BlockByHashMap: map[[64]byte]*v1.ExecutionBlock{}}
			e.BlockByHashMap[[64]byte{'a'}] = &v1.ExecutionBlock{
				Header: gqrltypes.Header{
					ParentHash: common.BytesToHash512([]byte("b")),
				},
			}
			e.BlockByHashMap[[64]byte{'b'}] = &v1.ExecutionBlock{
				Header: gqrltypes.Header{
					ParentHash: common.BytesToHash512([]byte("3")),
				},
			}
			service.cfg.ExecutionEngineCaller = e
			root := [32]byte{'a'}
			state, blkRoot, err := prepareForkchoiceState(ctx, 0, root, [32]byte{}, params.BeaconConfig().ZeroHash, ojc, ofc)
			require.NoError(t, err)
			require.NoError(t, service.cfg.ForkChoiceStore.InsertNode(ctx, state, blkRoot))
			_, postHeader, err := getStateVersionAndPayload(tt.postState)
			require.NoError(t, err)
			isValidPayload, err := service.notifyNewPayload(ctx, postHeader, tt.blk)
			if tt.errString != "" {
				require.ErrorContains(t, tt.errString, err)
				if tt.invalidBlock {
					require.Equal(t, true, IsInvalidBlock(err))
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.isValidPayload, isValidPayload)
				require.Equal(t, false, IsInvalidBlock(err))
			}
		})
	}
}

func Test_NotifyNewPayload_SetOptimisticToValid(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx := tr.ctx

	zondState, _ := util.DeterministicGenesisStateZond(t, 2)
	blk := &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Body: &qrysmpb.BeaconBlockBodyZond{
				ExecutionPayload: &v1.ExecutionPayloadZond{
					ParentHash: bytesutil.PadTo([]byte{'a'}, fieldparams.ExecutionBlockHashLength),
				},
			},
		},
	}
	zondBlk, err := consensusblocks.NewSignedBeaconBlock(blk)
	require.NoError(t, err)
	e := &mockExecution.EngineClient{BlockByHashMap: map[[64]byte]*v1.ExecutionBlock{}}
	e.BlockByHashMap[[64]byte{'a'}] = &v1.ExecutionBlock{
		Header: gqrltypes.Header{
			ParentHash: common.BytesToHash512([]byte("b")),
		},
	}
	e.BlockByHashMap[[64]byte{'b'}] = &v1.ExecutionBlock{
		Header: gqrltypes.Header{
			ParentHash: common.BytesToHash512([]byte("3")),
		},
	}
	service.cfg.ExecutionEngineCaller = e
	_, postHeader, err := getStateVersionAndPayload(zondState)
	require.NoError(t, err)
	validated, err := service.notifyNewPayload(ctx, postHeader, zondBlk)
	require.NoError(t, err)
	require.Equal(t, true, validated)
}

func Test_reportInvalidBlock(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	params.OverrideBeaconConfig(params.MainnetConfig())
	service, tr := minimalTestService(t)
	ctx, _, fcs := tr.ctx, tr.db, tr.fcs
	jcp := &qrysmpb.Checkpoint{}
	st, root, err := prepareForkchoiceState(ctx, 0, [32]byte{'A'}, [32]byte{}, [32]byte{'a'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))
	st, root, err = prepareForkchoiceState(ctx, 1, [32]byte{'B'}, [32]byte{'A'}, [32]byte{'b'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))
	st, root, err = prepareForkchoiceState(ctx, 2, [32]byte{'C'}, [32]byte{'B'}, [32]byte{'c'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))

	st, root, err = prepareForkchoiceState(ctx, 3, [32]byte{'D'}, [32]byte{'C'}, [32]byte{'d'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))

	require.NoError(t, fcs.SetOptimisticToValid(ctx, [32]byte{'A'}))
	err = service.pruneInvalidBlock(ctx, [32]byte{'D'}, [32]byte{'C'}, [64]byte{'a'})
	require.Equal(t, IsInvalidBlock(err), true)
	require.Equal(t, InvalidBlockLVH(err), [64]byte{'a'})
	invalidRoots := InvalidAncestorRoots(err)
	require.Equal(t, 3, len(invalidRoots))
	require.Equal(t, [32]byte{'D'}, invalidRoots[0])
	require.Equal(t, [32]byte{'C'}, invalidRoots[1])
	require.Equal(t, [32]byte{'B'}, invalidRoots[2])
}

// Test_pruneInvalidBlock_UnderForkchoiceLock is a regression test for the
// self-deadlock where pruneInvalidBlock acquired the forkchoice write lock
// (via the Service.SetOptimisticToInvalid wrapper) while the caller already
// held it. ReceiveBlockBatch holds the forkchoice lock across onBlockBatch, so
// an INVALID execution payload with a non-zero last-valid-hash reached
// handleInvalidExecutionError -> pruneInvalidBlock -> a second Lock() on the
// non-reentrant RWMutex, freezing the node until restart. pruneInvalidBlock now
// calls the forkchoice store directly and requires the caller to hold the lock.
func Test_pruneInvalidBlock_UnderForkchoiceLock(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	params.OverrideBeaconConfig(params.MainnetConfig())
	service, tr := minimalTestService(t)
	ctx, fcs := tr.ctx, tr.fcs
	jcp := &qrysmpb.Checkpoint{}
	st, root, err := prepareForkchoiceState(ctx, 0, [32]byte{'A'}, [32]byte{}, [32]byte{'a'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))
	st, root, err = prepareForkchoiceState(ctx, 1, [32]byte{'B'}, [32]byte{'A'}, [32]byte{'b'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))
	st, root, err = prepareForkchoiceState(ctx, 2, [32]byte{'C'}, [32]byte{'B'}, [32]byte{'c'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))
	st, root, err = prepareForkchoiceState(ctx, 3, [32]byte{'D'}, [32]byte{'C'}, [32]byte{'d'}, jcp, jcp)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, st, root))
	require.NoError(t, fcs.SetOptimisticToValid(ctx, [32]byte{'A'}))

	// Reproduce the ReceiveBlockBatch condition: the forkchoice lock is held
	// across the call to pruneInvalidBlock.
	done := make(chan error, 1)
	go func() {
		fcs.Lock()
		defer fcs.Unlock()
		done <- service.pruneInvalidBlock(ctx, [32]byte{'D'}, [32]byte{'C'}, [64]byte{'a'})
	}()

	select {
	case err := <-done:
		require.Equal(t, true, IsInvalidBlock(err))
		require.Equal(t, [64]byte{'a'}, InvalidBlockLVH(err))
		require.Equal(t, 3, len(InvalidAncestorRoots(err)))
	case <-time.After(15 * time.Second):
		t.Fatal("pruneInvalidBlock deadlocked while the forkchoice lock was held")
	}
}

func Test_GetPayloadAttribute_PrepareAllPayloads(t *testing.T) {
	hook := logTest.NewGlobal()
	resetCfg := features.InitWithReset(&features.Flags{
		PrepareAllPayloads: true,
	})
	defer resetCfg()

	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx := tr.ctx

	st, _ := util.DeterministicGenesisStateZond(t, 1)
	hasPayload, attr, vId := service.getPayloadAttribute(ctx, st, 0, []byte{})
	require.Equal(t, true, hasPayload)
	require.Equal(t, primitives.ValidatorIndex(0), vId)
	require.Equal(t, params.BeaconConfig().QRLBurnAddress, common.BytesToAddress(attr.SuggestedFeeRecipient()).String())
	require.LogsContain(t, hook, "Fee recipient is currently using the burn address")
}

func Test_GetPayloadAttributeV2(t *testing.T) {
	service, tr := minimalTestService(t, WithProposerIdsCache(cache.NewProposerPayloadIDsCache()))
	ctx := tr.ctx

	st, _ := util.DeterministicGenesisStateZond(t, 1)
	hasPayload, _, vId := service.getPayloadAttribute(ctx, st, 0, []byte{})
	require.Equal(t, false, hasPayload)
	require.Equal(t, primitives.ValidatorIndex(0), vId)

	// Cache hit, advance state, no fee recipient
	suggestedVid := primitives.ValidatorIndex(1)
	slot := primitives.Slot(1)
	service.cfg.ProposerSlotIndexCache.SetProposerAndPayloadIDs(slot, suggestedVid, [8]byte{}, [32]byte{})
	hook := logTest.NewGlobal()
	hasPayload, attr, vId := service.getPayloadAttribute(ctx, st, slot, params.BeaconConfig().ZeroHash[:])
	require.Equal(t, true, hasPayload)
	require.Equal(t, suggestedVid, vId)
	require.Equal(t, params.BeaconConfig().QRLBurnAddress, common.BytesToAddress(attr.SuggestedFeeRecipient()).String())
	require.LogsContain(t, hook, "Fee recipient is currently using the burn address")
	a, err := attr.Withdrawals()
	require.NoError(t, err)
	require.Equal(t, 0, len(a))

	// Cache hit, advance state, has fee recipient
	suggestedAddr, err := common.NewAddressFromString("Q00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000123")
	require.NoError(t, err)
	require.NoError(t, service.cfg.BeaconDB.SaveFeeRecipientsByValidatorIDs(ctx, []primitives.ValidatorIndex{suggestedVid}, []common.Address{suggestedAddr}))
	service.cfg.ProposerSlotIndexCache.SetProposerAndPayloadIDs(slot, suggestedVid, [8]byte{}, [32]byte{})
	hasPayload, attr, vId = service.getPayloadAttribute(ctx, st, slot, params.BeaconConfig().ZeroHash[:])
	require.Equal(t, true, hasPayload)
	require.Equal(t, suggestedVid, vId)
	require.Equal(t, suggestedAddr, common.BytesToAddress(attr.SuggestedFeeRecipient()))
	a, err = attr.Withdrawals()
	require.NoError(t, err)
	require.Equal(t, 0, len(a))
}

func Test_UpdateLastValidatedCheckpoint(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	params.OverrideBeaconConfig(params.MainnetConfig())
	service, tr := minimalTestService(t)
	ctx, beaconDB, fcs := tr.ctx, tr.db, tr.fcs

	var genesisStateRoot [32]byte
	genesisBlk := blocks.NewGenesisBlock(genesisStateRoot[:])
	util.SaveBlock(t, ctx, beaconDB, genesisBlk)
	genesisRoot, err := genesisBlk.Block.HashTreeRoot()
	require.NoError(t, err)
	assert.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, genesisRoot))
	ojc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	ofc := &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]}
	fjc := &forkchoicetypes.Checkpoint{Epoch: 0, Root: params.BeaconConfig().ZeroHash}
	require.NoError(t, fcs.UpdateJustifiedCheckpoint(ctx, fjc))
	require.NoError(t, fcs.UpdateFinalizedCheckpoint(fjc))
	state, blkRoot, err := prepareForkchoiceState(ctx, 0, genesisRoot, params.BeaconConfig().ZeroHash, params.BeaconConfig().ZeroHash, ojc, ofc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	fcs.SetOriginRoot(genesisRoot)
	genesisSummary := &qrysmpb.StateSummary{
		Root: genesisStateRoot[:],
		Slot: 0,
	}
	require.NoError(t, beaconDB.SaveStateSummary(ctx, genesisSummary))

	// Get last validated checkpoint
	origCheckpoint, err := service.cfg.BeaconDB.LastValidatedCheckpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, beaconDB.SaveLastValidatedCheckpoint(ctx, origCheckpoint))

	// Optimistic finalized checkpoint
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = 320
	blk.Block.ParentRoot = genesisRoot[:]
	util.SaveBlock(t, ctx, beaconDB, blk)
	opRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)

	opCheckpoint := &qrysmpb.Checkpoint{
		Root:  opRoot[:],
		Epoch: 10,
	}
	opStateSummary := &qrysmpb.StateSummary{
		Root: opRoot[:],
		Slot: 320,
	}
	require.NoError(t, beaconDB.SaveStateSummary(ctx, opStateSummary))
	tenjc := &qrysmpb.Checkpoint{Epoch: 10, Root: genesisRoot[:]}
	tenfc := &qrysmpb.Checkpoint{Epoch: 10, Root: genesisRoot[:]}
	state, blkRoot, err = prepareForkchoiceState(ctx, 320, opRoot, genesisRoot, params.BeaconConfig().ZeroHash, tenjc, tenfc)
	require.NoError(t, err)
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	assert.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, opRoot))
	_, err = service.updateFinalized(ctx, opCheckpoint)
	require.NoError(t, err)
	cp, err := service.cfg.BeaconDB.LastValidatedCheckpoint(ctx)
	require.NoError(t, err)
	require.DeepEqual(t, origCheckpoint.Root, cp.Root)
	require.Equal(t, origCheckpoint.Epoch, cp.Epoch)

	// Validated finalized checkpoint
	blk = util.NewBeaconBlockZond()
	blk.Block.Slot = 640
	blk.Block.ParentRoot = opRoot[:]
	util.SaveBlock(t, ctx, beaconDB, blk)
	validRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)

	validCheckpoint := &qrysmpb.Checkpoint{
		Root:  validRoot[:],
		Epoch: 20,
	}
	validSummary := &qrysmpb.StateSummary{
		Root: validRoot[:],
		Slot: 640,
	}
	require.NoError(t, beaconDB.SaveStateSummary(ctx, validSummary))
	twentyjc := &qrysmpb.Checkpoint{Epoch: 20, Root: validRoot[:]}
	twentyfc := &qrysmpb.Checkpoint{Epoch: 20, Root: validRoot[:]}
	state, blkRoot, err = prepareForkchoiceState(ctx, 640, validRoot, genesisRoot, params.BeaconConfig().ZeroHash, twentyjc, twentyfc)
	require.NoError(t, err)
	fcs.SetBalancesByRooter(func(context.Context, *forkchoicetypes.Checkpoint) (*forkchoicetypes.JustifiedBalances, error) {
		return &forkchoicetypes.JustifiedBalances{}, nil
	})
	require.NoError(t, fcs.InsertNode(ctx, state, blkRoot))
	require.NoError(t, fcs.SetOptimisticToValid(ctx, validRoot))
	assert.NoError(t, beaconDB.SaveGenesisBlockRoot(ctx, validRoot))
	_, err = service.updateFinalized(ctx, validCheckpoint)
	require.NoError(t, err)
	cp, err = service.cfg.BeaconDB.LastValidatedCheckpoint(ctx)
	require.NoError(t, err)

	optimistic, err := service.IsOptimisticForRoot(ctx, validRoot)
	require.NoError(t, err)
	require.Equal(t, false, optimistic)
	require.DeepEqual(t, validCheckpoint.Root, cp.Root)
	require.Equal(t, validCheckpoint.Epoch, cp.Epoch)

	// Checkpoint with a lower epoch
	oldCp, err := service.cfg.BeaconDB.FinalizedCheckpoint(ctx)
	require.NoError(t, err)
	invalidCp := &qrysmpb.Checkpoint{
		Epoch: oldCp.Epoch - 1,
	}
	// Nothing should happen as we no-op on an invalid checkpoint.
	_, err = service.updateFinalized(ctx, invalidCp)
	require.NoError(t, err)
	got, err := service.cfg.BeaconDB.FinalizedCheckpoint(ctx)
	require.NoError(t, err)
	require.DeepEqual(t, oldCp, got)
}

func TestService_removeInvalidBlockAndState(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	// Deleting unknown block should not error.
	require.NoError(t, service.removeInvalidBlockAndState(ctx, [][32]byte{{'a'}, {'b'}, {'c'}}))

	// Happy case
	b1 := util.NewBeaconBlockZond()
	b1.Block.Slot = 1
	blk1 := util.SaveBlock(t, ctx, service.cfg.BeaconDB, b1)
	r1, err := blk1.Block().HashTreeRoot()
	require.NoError(t, err)
	st, _ := util.DeterministicGenesisStateZond(t, 1)
	require.NoError(t, service.cfg.BeaconDB.SaveStateSummary(ctx, &qrysmpb.StateSummary{
		Slot: 1,
		Root: r1[:],
	}))
	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, st, r1))

	b2 := util.NewBeaconBlockZond()
	b2.Block.Slot = 2
	blk2 := util.SaveBlock(t, ctx, service.cfg.BeaconDB, b2)
	r2, err := blk2.Block().HashTreeRoot()
	require.NoError(t, err)
	require.NoError(t, service.cfg.BeaconDB.SaveStateSummary(ctx, &qrysmpb.StateSummary{
		Slot: 2,
		Root: r2[:],
	}))
	require.NoError(t, service.cfg.BeaconDB.SaveState(ctx, st, r2))

	require.NoError(t, service.removeInvalidBlockAndState(ctx, [][32]byte{r1, r2}))

	require.Equal(t, false, service.hasBlock(ctx, r1))
	require.Equal(t, false, service.hasBlock(ctx, r2))
	require.Equal(t, false, service.cfg.BeaconDB.HasStateSummary(ctx, r1))
	require.Equal(t, false, service.cfg.BeaconDB.HasStateSummary(ctx, r2))
	has, err := service.cfg.StateGen.HasState(ctx, r1)
	require.NoError(t, err)
	require.Equal(t, false, has)
	has, err = service.cfg.StateGen.HasState(ctx, r2)
	require.NoError(t, err)
	require.Equal(t, false, has)
}

func TestService_getPayloadHash(t *testing.T) {
	service, tr := minimalTestService(t)
	ctx := tr.ctx

	_, err := service.getPayloadHash(ctx, []byte{})
	require.ErrorIs(t, errBlockNotFoundInCacheOrDB, err)

	b := util.NewBeaconBlockZond()
	r, err := b.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb, err := consensusblocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	require.NoError(t, service.saveInitSyncBlock(ctx, r, wsb))

	h, err := service.getPayloadHash(ctx, r[:])
	require.NoError(t, err)
	require.DeepEqual(t, [64]byte{}, h)

	bb := util.NewBeaconBlockZond()
	h = [64]byte{'a'}
	bb.Block.Body.ExecutionPayload.BlockHash = h[:]
	r, err = b.Block.HashTreeRoot()
	require.NoError(t, err)
	wsb, err = consensusblocks.NewSignedBeaconBlock(bb)
	require.NoError(t, err)
	require.NoError(t, service.saveInitSyncBlock(ctx, r, wsb))

	h, err = service.getPayloadHash(ctx, r[:])
	require.NoError(t, err)
	require.DeepEqual(t, [64]byte{'a'}, h)
}
