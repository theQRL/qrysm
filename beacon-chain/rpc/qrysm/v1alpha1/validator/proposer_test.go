package validator

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/theQRL/qrysm/config/features"
	payloadattribute "github.com/theQRL/qrysm/consensus-types/payload-attribute"

	"github.com/pkg/errors"
	logTest "github.com/sirupsen/logrus/hooks/test"
	"github.com/theQRL/go-bitfield"
	"github.com/theQRL/go-qrl/common"
	"github.com/theQRL/go-qrl/common/hexutil"
	mock "github.com/theQRL/qrysm/beacon-chain/blockchain/testing"
	"github.com/theQRL/qrysm/beacon-chain/builder"
	builderTest "github.com/theQRL/qrysm/beacon-chain/builder/testing"
	"github.com/theQRL/qrysm/beacon-chain/cache"
	"github.com/theQRL/qrysm/beacon-chain/cache/depositcache"
	b "github.com/theQRL/qrysm/beacon-chain/core/blocks"
	"github.com/theQRL/qrysm/beacon-chain/core/helpers"
	"github.com/theQRL/qrysm/beacon-chain/core/signing"
	coretime "github.com/theQRL/qrysm/beacon-chain/core/time"
	"github.com/theQRL/qrysm/beacon-chain/core/transition"
	"github.com/theQRL/qrysm/beacon-chain/db"
	dbutil "github.com/theQRL/qrysm/beacon-chain/db/testing"
	mockExecution "github.com/theQRL/qrysm/beacon-chain/execution/testing"
	doublylinkedtree "github.com/theQRL/qrysm/beacon-chain/forkchoice/doubly-linked-tree"
	"github.com/theQRL/qrysm/beacon-chain/operations/attestations"
	"github.com/theQRL/qrysm/beacon-chain/operations/slashings"
	"github.com/theQRL/qrysm/beacon-chain/operations/synccommittee"
	"github.com/theQRL/qrysm/beacon-chain/operations/voluntaryexits"
	mockp2p "github.com/theQRL/qrysm/beacon-chain/p2p/testing"
	"github.com/theQRL/qrysm/beacon-chain/rpc/testutil"
	"github.com/theQRL/qrysm/beacon-chain/state"
	state_native "github.com/theQRL/qrysm/beacon-chain/state/state-native"
	"github.com/theQRL/qrysm/beacon-chain/state/stategen"
	mockSync "github.com/theQRL/qrysm/beacon-chain/sync/initial-sync/testing"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/container/trie"
	"github.com/theQRL/qrysm/crypto/ml_dsa_87"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	"github.com/theQRL/qrysm/encoding/ssz"
	enginev1 "github.com/theQRL/qrysm/proto/engine/v1"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/proto/qrysm/v1alpha1/attestation"
	attaggregation "github.com/theQRL/qrysm/proto/qrysm/v1alpha1/attestation/aggregation/attestations"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
	"github.com/theQRL/qrysm/time/slots"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestServer_GetBeaconBlock_Zond(t *testing.T) {
	db := dbutil.SetupDB(t)
	ctx := context.Background()
	transition.SkipSlotCache.Disable()
	t.Cleanup(transition.SkipSlotCache.Enable)

	params.SetupTestConfigCleanup(t)
	// TestMain selects minimal settings. Plain go test builds the state with
	// mainnet field sizes, so match the vectors used during the epoch transition.
	cfg := params.BeaconConfig().Copy()
	cfg.SlotsPerHistoricalRoot = fieldparams.BlockRootsLength
	cfg.EpochsPerHistoricalVector = fieldparams.RandaoMixesLength
	cfg.EpochsPerSlashingsVector = fieldparams.SlashingsLength
	cfg.SyncCommitteeSize = fieldparams.SyncCommitteeLength
	params.OverrideBeaconConfig(cfg)
	beaconState, privKeys := util.DeterministicGenesisStateZond(t, 64)

	stateRoot, err := beaconState.HashTreeRoot(ctx)
	require.NoError(t, err, "Could not hash genesis state")

	genesis := b.NewGenesisBlock(stateRoot[:])
	util.SaveBlock(t, ctx, db, genesis)

	parentRoot, err := genesis.Block.HashTreeRoot()
	require.NoError(t, err, "Could not get signing root")
	require.NoError(t, db.SaveState(ctx, beaconState, parentRoot), "Could not save genesis state")
	require.NoError(t, db.SaveHeadBlockRoot(ctx, parentRoot), "Could not save genesis state")

	// NOTE(rgeraldes24) the slot must be > fieldparams.SlotsPerEpoch
	zondSlot := primitives.Slot(fieldparams.SlotsPerEpoch + 1)

	var scBits [fieldparams.SyncAggregateSyncCommitteeBytesLength]byte
	blk := &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			Slot:       zondSlot + 1,
			ParentRoot: parentRoot[:],
			StateRoot:  genesis.Block.StateRoot,
			Body: &qrysmpb.BeaconBlockBodyZond{
				RandaoReveal:  genesis.Block.Body.RandaoReveal,
				Graffiti:      genesis.Block.Body.Graffiti,
				ExecutionData: genesis.Block.Body.ExecutionData,
				SyncAggregate: &qrysmpb.SyncAggregate{SyncCommitteeBits: scBits[:], SyncCommitteeSignatures: [][]byte{}},
				ExecutionPayload: &enginev1.ExecutionPayloadZond{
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
		Signature: genesis.Signature, //nolint:unusedwrite // Signature is not used in this test.
	}

	blkRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)
	require.NoError(t, err, "Could not get signing root")
	require.NoError(t, db.SaveState(ctx, beaconState, blkRoot), "Could not save genesis state")
	require.NoError(t, db.SaveHeadBlockRoot(ctx, blkRoot), "Could not save genesis state")

	random, err := helpers.RandaoMix(beaconState, slots.ToEpoch(beaconState.Slot()))
	require.NoError(t, err)
	timeStamp, err := slots.ToTime(beaconState.GenesisTime(), zondSlot+1)
	require.NoError(t, err)
	payload := &enginev1.ExecutionPayloadZond{
		ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
		FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
		StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
		ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
		LogsBloom:     make([]byte, fieldparams.LogsBloomLength),
		PrevRandao:    random,
		BaseFeePerGas: make([]byte, fieldparams.RootLength),
		BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
		Transactions:  make([][]byte, 0),
		ExtraData:     make([]byte, 0),
		BlockNumber:   1,
		GasLimit:      2,
		GasUsed:       3,
		Timestamp:     uint64(timeStamp.Unix()),
	}

	proposerServer := getProposerServer(db, beaconState, parentRoot[:])
	proposerServer.ExecutionEngineCaller = &mockExecution.EngineClient{
		PayloadIDBytes:       &enginev1.PayloadIDBytes{1},
		ExecutionPayloadZond: payload,
	}

	reqSlot := zondSlot + 1
	// A proposer asks for the block of the current slot, so line the mocked
	// clock up with the requested slot.
	proposerServer.TimeFetcher = &testutil.MockGenesisTimeFetcher{
		Genesis: time.Now().Add(-time.Duration(uint64(reqSlot)*params.BeaconConfig().SecondsPerSlot) * time.Second),
	}
	proposerIdx, err := helpers.BeaconProposerIndexAtSlot(ctx, beaconState, reqSlot)
	require.NoError(t, err)
	proposer, err := beaconState.ValidatorAtIndexReadOnly(proposerIdx)
	require.NoError(t, err)
	randaoReveal, err := util.RandaoRevealForKey(privKeys[proposerIdx], proposer.RandaoCommitment())
	require.NoError(t, err)

	graffiti := bytesutil.ToBytes32([]byte("qrl"))
	req := &qrysmpb.BlockRequest{
		Slot:         reqSlot,
		RandaoReveal: randaoReveal,
		Graffiti:     graffiti[:],
	}

	_, err = proposerServer.GetBeaconBlock(ctx, req)
	require.NoError(t, err)
}

func TestServer_GetBeaconBlock_Optimistic(t *testing.T) {
	params.SetupTestConfigCleanup(t)

	zondSlot := primitives.Slot(0)

	mockChainService := &mock.ChainService{ForkChoiceStore: doublylinkedtree.New()}
	proposerServer := &Server{
		OptimisticModeFetcher: &mock.ChainService{Optimistic: true},
		SyncChecker:           &mockSync.Sync{},
		ForkFetcher:           mockChainService,
		ForkchoiceFetcher:     mockChainService,
		TimeFetcher:           &mock.ChainService{}}
	req := &qrysmpb.BlockRequest{
		Slot: zondSlot + 1,
	}
	_, err := proposerServer.GetBeaconBlock(context.Background(), req)
	s, ok := status.FromError(err)
	require.Equal(t, true, ok)
	require.DeepEqual(t, codes.Unavailable, s.Code())
	require.ErrorContains(t, errOptimisticMode.Error(), err)
}

func getProposerServer(db db.HeadAccessDatabase, headState state.BeaconState, headRoot []byte) *Server {
	mockChainService := &mock.ChainService{State: headState, Root: headRoot, ForkChoiceStore: doublylinkedtree.New()}
	return &Server{
		HeadFetcher:           mockChainService,
		SyncChecker:           &mockSync.Sync{IsSyncing: false},
		BlockReceiver:         mockChainService,
		ChainStartFetcher:     &mockExecution.Chain{},
		ExecutionInfoFetcher:  &mockExecution.Chain{},
		ExecutionBlockFetcher: &mockExecution.Chain{},
		FinalizationFetcher:   mockChainService,
		ForkFetcher:           mockChainService,
		ForkchoiceFetcher:     mockChainService,
		MockExecutionVotes:    true,
		AttPool:               attestations.NewPool(),
		SlashingsPool:         slashings.NewPool(),
		ExitPool:              voluntaryexits.NewPool(),
		StateGen:              stategen.New(db, doublylinkedtree.New()),
		SyncCommitteePool:     synccommittee.NewStore(),
		OptimisticModeFetcher: &mock.ChainService{},
		TimeFetcher: &testutil.MockGenesisTimeFetcher{
			Genesis: time.Now(),
		},
		ProposerSlotIndexCache: cache.NewProposerPayloadIDsCache(),
		BeaconDB:               db,
		BlockBuilder:           &builderTest.MockBuilderService{HasConfigured: true},
	}
}

func injectSlashings(t *testing.T, st state.BeaconState, keys []ml_dsa_87.MLDSA87Key, server *Server) ([]*qrysmpb.ProposerSlashing, []*qrysmpb.AttesterSlashing) {
	proposerSlashings := make([]*qrysmpb.ProposerSlashing, params.BeaconConfig().MaxProposerSlashings)
	for i := primitives.ValidatorIndex(0); uint64(i) < params.BeaconConfig().MaxProposerSlashings; i++ {
		proposerSlashing, err := util.GenerateProposerSlashingForValidator(st, keys[i], i /* validator index */)
		require.NoError(t, err)
		proposerSlashings[i] = proposerSlashing
		err = server.SlashingsPool.InsertProposerSlashing(context.Background(), st, proposerSlashing)
		require.NoError(t, err)
	}

	attSlashings := make([]*qrysmpb.AttesterSlashing, params.BeaconConfig().MaxAttesterSlashings)
	for i := uint64(0); i < params.BeaconConfig().MaxAttesterSlashings; i++ {
		attesterSlashing, err := util.GenerateAttesterSlashingForValidator(st, keys[i+params.BeaconConfig().MaxProposerSlashings], primitives.ValidatorIndex(i+params.BeaconConfig().MaxProposerSlashings) /* validator index */)
		require.NoError(t, err)
		attSlashings[i] = attesterSlashing
		err = server.SlashingsPool.InsertAttesterSlashing(context.Background(), st, attesterSlashing)
		require.NoError(t, err)
	}
	return proposerSlashings, attSlashings
}

func TestProposer_ProposeBlock_OK(t *testing.T) {
	tests := []struct {
		name  string
		block func([32]byte) *qrysmpb.GenericSignedBeaconBlock
		err   string
	}{

		{
			name: "blind zond",
			block: func(parent [32]byte) *qrysmpb.GenericSignedBeaconBlock {
				blockToPropose := util.NewBlindedBeaconBlockZond()
				blockToPropose.Block.Slot = 5
				blockToPropose.Block.ParentRoot = parent[:]
				txRoot, err := ssz.TransactionsRoot([][]byte{})
				require.NoError(t, err)
				withdrawalsRoot, err := ssz.WithdrawalSliceRoot([]*enginev1.Withdrawal{}, fieldparams.MaxWithdrawalsPerPayload)
				require.NoError(t, err)
				blockToPropose.Block.Body.ExecutionPayloadHeader.TransactionsRoot = txRoot[:]
				blockToPropose.Block.Body.ExecutionPayloadHeader.WithdrawalsRoot = withdrawalsRoot[:]
				blk := &qrysmpb.GenericSignedBeaconBlock_BlindedZond{BlindedZond: blockToPropose}
				return &qrysmpb.GenericSignedBeaconBlock{Block: blk}
			},
		},
		{
			name: "zond",
			block: func(parent [32]byte) *qrysmpb.GenericSignedBeaconBlock {
				blockToPropose := util.NewBeaconBlockZond()
				blockToPropose.Block.Slot = 5
				blockToPropose.Block.ParentRoot = parent[:]
				blk := &qrysmpb.GenericSignedBeaconBlock_Zond{Zond: blockToPropose}
				return &qrysmpb.GenericSignedBeaconBlock{Block: blk}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			numDeposits := uint64(64)
			beaconState, _ := util.DeterministicGenesisStateZond(t, numDeposits)
			bsRoot, err := beaconState.HashTreeRoot(ctx)
			require.NoError(t, err)

			c := &mock.ChainService{Root: bsRoot[:], State: beaconState}
			db := dbutil.SetupDB(t)
			proposerServer := &Server{
				BlockReceiver: c,
				BlockNotifier: c.BlockNotifier(),
				P2P:           mockp2p.NewTestP2P(t),
				BlockBuilder:  &builderTest.MockBuilderService{HasConfigured: true, PayloadZond: emptyPayloadZond()},
				BeaconDB:      db,
			}
			blockToPropose := tt.block(bsRoot)
			res, err := proposerServer.ProposeBeaconBlock(context.Background(), blockToPropose)
			if tt.err != "" { // Expecting an error
				require.ErrorContains(t, tt.err, err)
			} else {
				assert.NoError(t, err, "Could not propose block correctly")
				if res == nil || len(res.BlockRoot) == 0 {
					t.Error("No block root was returned")
				}
			}
		})
	}
}

func TestProposer_ComputeStateRoot_OK(t *testing.T) {
	db := dbutil.SetupDB(t)
	ctx := context.Background()

	beaconState, parentRoot, privKeys := util.DeterministicGenesisStateZondWithGenesisBlock(t, ctx, db, 100)

	proposerServer := &Server{
		ChainStartFetcher:     &mockExecution.Chain{},
		ExecutionInfoFetcher:  &mockExecution.Chain{},
		ExecutionBlockFetcher: &mockExecution.Chain{},
		StateGen:              stategen.New(db, doublylinkedtree.New()),
	}
	req := util.NewBeaconBlockZond()
	req.Block.ParentRoot = parentRoot[:]
	req.Block.Slot = 1
	require.NoError(t, beaconState.SetSlot(beaconState.Slot()+1))
	randaoReveal, err := util.RandaoReveal(beaconState, 0, privKeys)
	require.NoError(t, err)
	proposerIdx, err := helpers.BeaconProposerIndex(ctx, beaconState)
	require.NoError(t, err)
	require.NoError(t, beaconState.SetSlot(beaconState.Slot()-1))
	req.Block.ProposerIndex = proposerIdx
	req.Block.Body.RandaoReveal = randaoReveal
	currentEpoch := coretime.CurrentEpoch(beaconState)
	req.Signature, err = signing.ComputeDomainAndSign(beaconState, currentEpoch, req.Block, params.BeaconConfig().DomainBeaconProposer, privKeys[proposerIdx])
	require.NoError(t, err)

	wsb, err := blocks.NewSignedBeaconBlock(req)
	require.NoError(t, err)
	_, err = proposerServer.computeStateRoot(context.Background(), wsb)
	require.NoError(t, err)
}

func TestProposer_PendingDeposits_ExecutionDataVoteOK(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	newHeight := big.NewInt(height.Int64() + 11000)
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()):    []byte("0x0"),
			int(newHeight.Int64()): []byte("0x1"),
		},
	}

	var votes []*qrysmpb.ExecutionData

	blockHash := make([]byte, 64)
	copy(blockHash, "0x1")
	vote := &qrysmpb.ExecutionData{
		DepositRoot:  make([]byte, 32),
		BlockHash:    blockHash,
		DepositCount: 3,
	}
	period := uint64(params.BeaconConfig().SlotsPerEpoch.Mul(uint64(params.BeaconConfig().EpochsPerExecutionVotingPeriod)))
	for i := 0; i <= int(period/2); i++ {
		votes = append(votes, vote)
	}

	blockHash = make([]byte, 64)
	copy(blockHash, "0x0")
	beaconState, err := util.NewBeaconStateZond()
	require.NoError(t, err)
	require.NoError(t, beaconState.SetExecutionDepositIndex(2))
	require.NoError(t, beaconState.SetExecutionData(&qrysmpb.ExecutionData{
		DepositRoot:  make([]byte, 32),
		BlockHash:    blockHash,
		DepositCount: 2,
	}))
	require.NoError(t, beaconState.SetExecutionDataVotes(votes))

	blk := util.NewBeaconBlockZond()
	blkRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)

	bs := &Server{
		ChainStartFetcher:     p,
		ExecutionInfoFetcher:  p,
		ExecutionBlockFetcher: p,
		BlockReceiver:         &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:           &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	// It should also return the recent deposits after their follow window.
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	_, executionHeight, err := bs.canonicalExecutionData(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)

	assert.Equal(t, 0, executionHeight.Cmp(height))

	newState, err := b.ProcessExecutionDataInBlock(ctx, beaconState, blk.Block.Body.ExecutionData)
	require.NoError(t, err)

	if proto.Equal(newState.ExecutionData(), vote) {
		t.Errorf("executiondata in the state equal to vote, when not expected to"+
			"have majority: Got %v", vote)
	}

	blk.Block.Body.ExecutionData = vote

	_, executionHeight, err = bs.canonicalExecutionData(ctx, beaconState, vote)
	require.NoError(t, err)
	assert.Equal(t, 0, executionHeight.Cmp(newHeight))

	newState, err = b.ProcessExecutionDataInBlock(ctx, beaconState, blk.Block.Body.ExecutionData)
	require.NoError(t, err)

	if !proto.Equal(newState.ExecutionData(), vote) {
		t.Errorf("executiondata in the state not of the expected kind: Got %v but wanted %v", newState.ExecutionData(), vote)
	}
}

func TestProposer_PendingDeposits_OutsideExecutionFollowWindow(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:   bytesutil.PadTo([]byte("0x0"), 64),
			DepositRoot: make([]byte, 32),
		},
		ExecutionDepositIndex: 2,
	})
	require.NoError(t, err)

	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	// Using the merkleTreeIndex as the block number for this test...
	readyDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                0,
			ExecutionBlockHeight: 2,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                1,
			ExecutionBlockHeight: 8,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	recentDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                2,
			ExecutionBlockHeight: 400,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("c"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                3,
			ExecutionBlockHeight: 600,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("d"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")
	for _, dp := range append(readyDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root)
	}

	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()

	blkRoot, err := blk.HashTreeRoot()
	require.NoError(t, err)

	bs := &Server{
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	deposits, err := bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)
	assert.Equal(t, 0, len(deposits), "Received unexpected list of deposits")

	// It should not return the recent deposits after their follow window.
	// as latest block number makes no difference in retrieval of deposits
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	deposits, err = bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)
	assert.Equal(t, 0, len(deposits), "Received unexpected number of pending deposits")
}

func TestProposer_PendingDeposits_FollowsCorrectExecutionBlock(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	newHeight := big.NewInt(height.Int64() + 11000)
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()):    []byte("0x0"),
			int(newHeight.Int64()): []byte("0x1"),
		},
	}

	var votes []*qrysmpb.ExecutionData

	vote := &qrysmpb.ExecutionData{
		BlockHash:    bytesutil.PadTo([]byte("0x1"), 64),
		DepositRoot:  make([]byte, 32),
		DepositCount: 7,
	}
	period := uint64(params.BeaconConfig().SlotsPerEpoch.Mul(uint64(params.BeaconConfig().EpochsPerExecutionVotingPeriod)))
	for i := 0; i <= int(period/2); i++ {
		votes = append(votes, vote)
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:    []byte("0x0"),
			DepositRoot:  make([]byte, 32),
			DepositCount: 5,
		},
		ExecutionDepositIndex: 1,
		ExecutionDataVotes:    votes,
	})
	require.NoError(t, err)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()

	blkRoot, err := blk.HashTreeRoot()
	require.NoError(t, err)

	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	// Using the merkleTreeIndex as the block number for this test...
	readyDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                0,
			ExecutionBlockHeight: 8,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                1,
			ExecutionBlockHeight: 14,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	recentDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                2,
			ExecutionBlockHeight: 5000,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("c"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                3,
			ExecutionBlockHeight: 6000,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("d"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")
	for _, dp := range append(readyDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root)
	}

	bs := &Server{
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	deposits, err := bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)
	assert.Equal(t, 0, len(deposits), "Received unexpected list of deposits")

	// It should also return the recent deposits after their follow window.
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	// we should get our pending deposits once this vote pushes the vote tally to include
	// the updated execution data.
	deposits, err = bs.deposits(ctx, beaconState, vote)
	require.NoError(t, err)
	assert.Equal(t, len(recentDeposits), len(deposits), "Received unexpected number of pending deposits")
}

func TestProposer_PendingDeposits_CantReturnBelowStateExecutionDepositIndex(t *testing.T) {
	ctx := context.Background()
	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
	}

	beaconState, err := util.NewBeaconStateZond()
	require.NoError(t, err)
	require.NoError(t, beaconState.SetExecutionData(&qrysmpb.ExecutionData{
		BlockHash:    bytesutil.PadTo([]byte("0x0"), 64),
		DepositRoot:  make([]byte, 32),
		DepositCount: 100,
	}))
	require.NoError(t, beaconState.SetExecutionDepositIndex(10))
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()
	blkRoot, err := blk.HashTreeRoot()
	require.NoError(t, err)

	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	readyDeposits := []*qrysmpb.DepositContainer{
		{
			Index: 0,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index: 1,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	var recentDeposits []*qrysmpb.DepositContainer
	for i := int64(2); i < 16; i++ {
		recentDeposits = append(recentDeposits, &qrysmpb.DepositContainer{
			Index: i,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte{byte(i)}, field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		})
	}
	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	for _, dp := range append(readyDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, uint64(dp.Index), dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, uint64(dp.Index), dp.Index, root)
	}

	bs := &Server{
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	// It should also return the recent deposits after their follow window.
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	deposits, err := bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)

	expectedDeposits := 6
	assert.Equal(t, expectedDeposits, len(deposits), "Received unexpected number of pending deposits")
}

func TestProposer_PendingDeposits_CantReturnMoreThanMax(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:    bytesutil.PadTo([]byte("0x0"), 64),
			DepositRoot:  make([]byte, 32),
			DepositCount: 100,
		},
		ExecutionDepositIndex: 2,
	})
	require.NoError(t, err)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()
	blkRoot, err := blk.HashTreeRoot()
	require.NoError(t, err)
	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	readyDeposits := []*qrysmpb.DepositContainer{
		{
			Index: 0,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index: 1,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	var recentDeposits []*qrysmpb.DepositContainer
	for i := int64(2); i < 22; i++ {
		recentDeposits = append(recentDeposits, &qrysmpb.DepositContainer{
			Index: i,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte{byte(i)}, field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		})
	}
	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	for _, dp := range append(readyDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, height.Uint64(), dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, height.Uint64(), dp.Index, root)
	}

	bs := &Server{
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	// It should also return the recent deposits after their follow window.
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	deposits, err := bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)
	assert.Equal(t, params.BeaconConfig().MaxDeposits, uint64(len(deposits)), "Received unexpected number of pending deposits")
}

func TestProposer_PendingDeposits_CantReturnMoreThanDepositCount(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:    bytesutil.PadTo([]byte("0x0"), 64),
			DepositRoot:  make([]byte, 32),
			DepositCount: 5,
		},
		ExecutionDepositIndex: 2,
	})
	require.NoError(t, err)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()
	blkRoot, err := blk.HashTreeRoot()
	require.NoError(t, err)
	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	readyDeposits := []*qrysmpb.DepositContainer{
		{
			Index: 0,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index: 1,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	var recentDeposits []*qrysmpb.DepositContainer
	for i := int64(2); i < 22; i++ {
		recentDeposits = append(recentDeposits, &qrysmpb.DepositContainer{
			Index: i,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte{byte(i)}, field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		})
	}
	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	for _, dp := range append(readyDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, uint64(dp.Index), dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, uint64(dp.Index), dp.Index, root)
	}

	bs := &Server{
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
	}

	// It should also return the recent deposits after their follow window.
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	deposits, err := bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)
	assert.Equal(t, 3, len(deposits), "Received unexpected number of pending deposits")
}

func TestProposer_DepositTrie_UtilizesCachedFinalizedDeposits(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:    bytesutil.PadTo([]byte("0x0"), 64),
			DepositRoot:  make([]byte, 32),
			DepositCount: 4,
		},
		ExecutionDepositIndex: 1,
	})
	require.NoError(t, err)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()

	blkRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)

	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	// Using the merkleTreeIndex as the block number for this test...
	finalizedDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                0,
			ExecutionBlockHeight: 10,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                1,
			ExecutionBlockHeight: 10,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	recentDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                2,
			ExecutionBlockHeight: 11,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("c"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                3,
			ExecutionBlockHeight: 11,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("d"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")
	for _, dp := range append(finalizedDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root)
	}

	bs := &Server{
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	dt, err := bs.depositTrie(ctx, &qrysmpb.ExecutionData{}, big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance)))
	require.NoError(t, err)

	actualRoot, err := dt.HashTreeRoot()
	require.NoError(t, err)
	expectedRoot, err := depositTrie.HashTreeRoot()
	require.NoError(t, err)
	assert.Equal(t, expectedRoot, actualRoot, "Incorrect deposit trie root")
}

func TestProposer_DepositTrie_RebuildTrie(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:    bytesutil.PadTo([]byte("0x0"), 64),
			DepositRoot:  make([]byte, 32),
			DepositCount: 4,
		},
		ExecutionDepositIndex: 1,
	})
	require.NoError(t, err)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()

	blkRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)

	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	// Using the merkleTreeIndex as the block number for this test...
	finalizedDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                0,
			ExecutionBlockHeight: 10,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                1,
			ExecutionBlockHeight: 10,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	recentDeposits := []*qrysmpb.DepositContainer{
		{
			Index:                2,
			ExecutionBlockHeight: 11,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("c"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index:                3,
			ExecutionBlockHeight: 11,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("d"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")
	for _, dp := range append(finalizedDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, dp.ExecutionBlockHeight, dp.Index, root)
	}
	d := depositCache.AllDepositContainers(ctx)
	origDeposit, ok := proto.Clone(d[0].Deposit).(*qrysmpb.Deposit)
	assert.Equal(t, true, ok)
	invalidWithdrawalRecipient := mockWithdrawalRecipient
	copy(invalidWithdrawalRecipient[:1], []byte{'A'})
	// Mutate it since its a pointer
	d[0].Deposit.Data.WithdrawalRecipient = invalidWithdrawalRecipient[:]
	// Insert junk to corrupt trie.
	err = depositCache.InsertFinalizedDeposits(ctx, 2, [64]byte{}, 0)
	require.NoError(t, err)

	// Add original back
	d[0].Deposit = origDeposit

	bs := &Server{
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
	}

	dt, err := bs.depositTrie(ctx, &qrysmpb.ExecutionData{}, big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance)))
	require.NoError(t, err)

	expectedRoot, err := depositTrie.HashTreeRoot()
	require.NoError(t, err)
	actualRoot, err := dt.HashTreeRoot()
	require.NoError(t, err)
	assert.Equal(t, expectedRoot, actualRoot, "Incorrect deposit trie root")

}

func TestProposer_ValidateDepositTrie(t *testing.T) {
	tt := []struct {
		name                 string
		executionDataCreator func() *qrysmpb.ExecutionData
		trieCreator          func() *trie.SparseMerkleTrie
		success              bool
	}{
		{
			name: "invalid trie items",
			executionDataCreator: func() *qrysmpb.ExecutionData {
				return &qrysmpb.ExecutionData{DepositRoot: []byte{}, DepositCount: 10, BlockHash: []byte{}}
			},
			trieCreator: func() *trie.SparseMerkleTrie {
				newTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
				assert.NoError(t, err)
				return newTrie
			},
			success: false,
		},
		{
			name: "invalid deposit root",
			executionDataCreator: func() *qrysmpb.ExecutionData {
				newTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
				assert.NoError(t, err)
				assert.NoError(t, newTrie.Insert([]byte{'a'}, 0))
				assert.NoError(t, newTrie.Insert([]byte{'b'}, 1))
				assert.NoError(t, newTrie.Insert([]byte{'c'}, 2))
				return &qrysmpb.ExecutionData{DepositRoot: []byte{'B'}, DepositCount: 3, BlockHash: []byte{}}
			},
			trieCreator: func() *trie.SparseMerkleTrie {
				newTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
				assert.NoError(t, err)
				assert.NoError(t, newTrie.Insert([]byte{'a'}, 0))
				assert.NoError(t, newTrie.Insert([]byte{'b'}, 1))
				assert.NoError(t, newTrie.Insert([]byte{'c'}, 2))
				return newTrie
			},
			success: false,
		},
		{
			name: "valid deposit trie",
			executionDataCreator: func() *qrysmpb.ExecutionData {
				newTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
				assert.NoError(t, err)
				assert.NoError(t, newTrie.Insert([]byte{'a'}, 0))
				assert.NoError(t, newTrie.Insert([]byte{'b'}, 1))
				assert.NoError(t, newTrie.Insert([]byte{'c'}, 2))
				rt, err := newTrie.HashTreeRoot()
				require.NoError(t, err)
				return &qrysmpb.ExecutionData{DepositRoot: rt[:], DepositCount: 3, BlockHash: []byte{}}
			},
			trieCreator: func() *trie.SparseMerkleTrie {
				newTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
				assert.NoError(t, err)
				assert.NoError(t, newTrie.Insert([]byte{'a'}, 0))
				assert.NoError(t, newTrie.Insert([]byte{'b'}, 1))
				assert.NoError(t, newTrie.Insert([]byte{'c'}, 2))
				return newTrie
			},
			success: true,
		},
	}

	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			valid, err := validateDepositTrie(test.trieCreator(), test.executionDataCreator())
			assert.Equal(t, test.success, valid)
			if valid {
				assert.NoError(t, err)
			}
		})
	}
}

func TestProposer_ExecutionData_MajorityVote_SpansGenesis(t *testing.T) {
	ctx := context.Background()
	// Voting period will span genesis, causing the special case for pre-mined genesis to kick in.
	// In other words some part of the valid time range is before genesis, so querying the block cache would fail
	// without the special case added to allow this for testnets.
	slot := primitives.Slot(0)
	earliestValidTime, latestValidTime := majorityVoteBoundaryTime(slot)

	p := mockExecution.New().
		InsertBlock(50, earliestValidTime, []byte("earliest")).
		InsertBlock(100, latestValidTime, []byte("latest"))

	headBlockHash := []byte("headb")
	depositCache, err := depositcache.New()
	require.NoError(t, err)
	ps := &Server{
		ChainStartFetcher:     p,
		ExecutionInfoFetcher:  p,
		ExecutionBlockFetcher: p,
		BlockFetcher:          p,
		DepositFetcher:        depositCache,
		HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{BlockHash: headBlockHash, DepositCount: 0}},
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		Slot: slot,
		ExecutionDataVotes: []*qrysmpb.ExecutionData{
			{BlockHash: []byte("earliest"), DepositCount: 1},
		},
	})
	require.NoError(t, err)
	majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
	require.NoError(t, err)
	assert.DeepEqual(t, headBlockHash, majorityVoteExecutionData.BlockHash)
}

func TestProposer_ExecutionData_MajorityVote(t *testing.T) {
	followDistanceSecs := params.BeaconConfig().ExecutionFollowDistance * params.BeaconConfig().SecondsPerExecutionBlock
	followSlots := followDistanceSecs / params.BeaconConfig().SecondsPerSlot
	slot := primitives.Slot(256 + followSlots)
	earliestValidTime, latestValidTime := majorityVoteBoundaryTime(slot)

	dc := qrysmpb.DepositContainer{
		Index:                0,
		ExecutionBlockHeight: 0,
		Deposit: &qrysmpb.Deposit{
			Data: &qrysmpb.Deposit_Data{
				PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
				Signature:           make([]byte, field_params.MLDSA87SignatureLength),
				WithdrawalRecipient: make([]byte, 64),

				RandaoCommitment: make([]byte, 64),
			}},
	}
	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err)
	depositCache, err := depositcache.New()
	require.NoError(t, err)
	root, err := depositTrie.HashTreeRoot()
	require.NoError(t, err)
	assert.NoError(t, depositCache.InsertDeposit(context.Background(), dc.Deposit, dc.ExecutionBlockHeight, dc.Index, root))

	t.Run("choose highest count", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(52, earliestValidTime+2, []byte("second")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("first"), DepositCount: 1},
				{BlockHash: []byte("first"), DepositCount: 1},
				{BlockHash: []byte("second"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("first")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("highest count at earliest valid time - choose highest count", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(52, earliestValidTime+2, []byte("second")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("earliest"), DepositCount: 1},
				{BlockHash: []byte("earliest"), DepositCount: 1},
				{BlockHash: []byte("second"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("earliest")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("highest count at latest valid time - choose highest count", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("first"), DepositCount: 1},
				{BlockHash: []byte("latest"), DepositCount: 1},
				{BlockHash: []byte("latest"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("latest")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("highest count before range - choose highest count within range", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(49, earliestValidTime-1, []byte("before_range")).
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("before_range"), DepositCount: 1},
				{BlockHash: []byte("before_range"), DepositCount: 1},
				{BlockHash: []byte("first"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("first")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("highest count after range - choose highest count within range", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(100, latestValidTime, []byte("latest")).
			InsertBlock(101, latestValidTime+1, []byte("after_range"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("first"), DepositCount: 1},
				{BlockHash: []byte("after_range"), DepositCount: 1},
				{BlockHash: []byte("after_range"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("first")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("highest count on unknown block - choose known block with highest count", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(52, earliestValidTime+2, []byte("second")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("unknown"), DepositCount: 1},
				{BlockHash: []byte("unknown"), DepositCount: 1},
				{BlockHash: []byte("first"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("first")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("no blocks in range - choose current executiondata", func(t *testing.T) {
		p := mockExecution.New().
			InsertBlock(49, earliestValidTime-1, []byte("before_range")).
			InsertBlock(101, latestValidTime+1, []byte("after_range"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
		})
		require.NoError(t, err)

		currentExecutionData := &qrysmpb.ExecutionData{DepositCount: 1, BlockHash: []byte("current")}
		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: currentExecutionData},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("current")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("no votes in range - choose most recent block", func(t *testing.T) {
		p := mockExecution.New().
			InsertBlock(49, earliestValidTime-1, []byte("before_range")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(52, earliestValidTime+2, []byte("second")).
			InsertBlock(101, latestValidTime+1, []byte("after_range"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("before_range"), DepositCount: 1},
				{BlockHash: []byte("after_range"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := make([]byte, 64)
		copy(expectedHash, "second")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("no votes - choose more recent block", func(t *testing.T) {
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot:               slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{}})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := make([]byte, 64)
		copy(expectedHash, "latest")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("no votes and more recent block has less deposits - choose current executiondata", func(t *testing.T) {
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
		})
		require.NoError(t, err)

		// Set the deposit count in current executiondata to exceed the latest most recent block's deposit count.
		currentExecutionData := &qrysmpb.ExecutionData{DepositCount: 2, BlockHash: []byte("current")}
		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: currentExecutionData},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("current")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("same count - choose more recent block", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(52, earliestValidTime+2, []byte("second")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("first"), DepositCount: 1},
				{BlockHash: []byte("second"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("second")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("highest count on block with less deposits - choose another block", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(51, earliestValidTime+1, []byte("first")).
			InsertBlock(52, earliestValidTime+2, []byte("second")).
			InsertBlock(100, latestValidTime, []byte("latest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("no_new_deposits"), DepositCount: 0},
				{BlockHash: []byte("no_new_deposits"), DepositCount: 0},
				{BlockHash: []byte("second"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("second")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("only one block at earliest valid time - choose this block", func(t *testing.T) {
		t.Skip()
		p := mockExecution.New().InsertBlock(50, earliestValidTime, []byte("earliest"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("earliest"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("earliest")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("vote on last block before range - choose next block", func(t *testing.T) {
		p := mockExecution.New().
			InsertBlock(49, earliestValidTime-1, []byte("before_range")).
			// It is important to have height `50` with time `earliestValidTime+1` and not `earliestValidTime`
			// because of earliest block increment in the algorithm.
			InsertBlock(50, earliestValidTime+1, []byte("first"))

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("before_range"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 1}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := make([]byte, 64)
		copy(expectedHash, "first")
		assert.DeepEqual(t, expectedHash, hash)
	})

	t.Run("no deposits - choose chain start executiondata", func(t *testing.T) {
		p := mockExecution.New().
			InsertBlock(50, earliestValidTime, []byte("earliest")).
			InsertBlock(100, latestValidTime, []byte("latest"))
		p.ExecutionData = &qrysmpb.ExecutionData{
			BlockHash: []byte("executionData"),
		}

		depositCache, err := depositcache.New()
		require.NoError(t, err)

		beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
			Slot: slot,
			ExecutionDataVotes: []*qrysmpb.ExecutionData{
				{BlockHash: []byte("earliest"), DepositCount: 1},
			},
		})
		require.NoError(t, err)

		ps := &Server{
			ChainStartFetcher:     p,
			ExecutionInfoFetcher:  p,
			ExecutionBlockFetcher: p,
			BlockFetcher:          p,
			DepositFetcher:        depositCache,
			HeadFetcher:           &mock.ChainService{ExecutionData: &qrysmpb.ExecutionData{DepositCount: 0}},
		}

		ctx := context.Background()
		majorityVoteExecutionData, err := ps.executionDataMajorityVote(ctx, beaconState)
		require.NoError(t, err)

		hash := majorityVoteExecutionData.BlockHash

		expectedHash := []byte("executionData")
		assert.DeepEqual(t, expectedHash, hash)
	})
}

func TestProposer_FilterAttestation(t *testing.T) {
	genesis := util.NewBeaconBlockZond()

	numValidators := uint64(64)
	st, privKeys := util.DeterministicGenesisStateZond(t, numValidators)
	require.NoError(t, st.SetGenesisValidatorsRoot(params.BeaconConfig().ZeroHash[:]))
	assert.NoError(t, st.SetSlot(1))

	genesisRoot, err := genesis.Block.HashTreeRoot()
	require.NoError(t, err)

	tests := []struct {
		name         string
		wantedErr    string
		inputAtts    func() []*qrysmpb.Attestation
		expectedAtts func(inputAtts []*qrysmpb.Attestation) []*qrysmpb.Attestation
	}{
		{
			name: "nil attestations",
			inputAtts: func() []*qrysmpb.Attestation {
				return nil
			},
			expectedAtts: func(inputAtts []*qrysmpb.Attestation) []*qrysmpb.Attestation {
				return []*qrysmpb.Attestation{}
			},
		},
		{
			name: "invalid attestations",
			inputAtts: func() []*qrysmpb.Attestation {
				atts := make([]*qrysmpb.Attestation, 10)
				for i := range atts {
					atts[i] = util.HydrateAttestation(&qrysmpb.Attestation{
						Data: &qrysmpb.AttestationData{
							CommitteeIndex: primitives.CommitteeIndex(i),
						},
					})
				}
				return atts
			},
			expectedAtts: func(inputAtts []*qrysmpb.Attestation) []*qrysmpb.Attestation {
				return []*qrysmpb.Attestation{}
			},
		},
		{
			name: "filter aggregates ok",
			inputAtts: func() []*qrysmpb.Attestation {
				atts := make([]*qrysmpb.Attestation, 10)
				committeesPerSlot := helpers.SlotCommitteeCount(numValidators)
				for i := range atts {
					atts[i] = util.HydrateAttestation(&qrysmpb.Attestation{
						Data: &qrysmpb.AttestationData{
							CommitteeIndex: primitives.CommitteeIndex(i),
							Source:         &qrysmpb.Checkpoint{Root: params.BeaconConfig().ZeroHash[:]},
						},
						AggregationBits: bitfield.Bitlist{0b00010010},
					})
					// Only committee indices below the per-slot count exist; the
					// rest are rejected on the index before signatures are checked.
					if uint64(i) >= committeesPerSlot {
						continue
					}
					committee, err := helpers.BeaconCommitteeFromState(context.Background(), st, atts[i].Data.Slot, atts[i].Data.CommitteeIndex)
					assert.NoError(t, err)
					attestingIndices, err := attestation.AttestingIndices(atts[i].AggregationBits, committee)
					require.NoError(t, err)
					assert.NoError(t, err)
					domain, err := signing.Domain(st.Fork(), 0, params.BeaconConfig().DomainBeaconAttester, params.BeaconConfig().ZeroHash[:])
					require.NoError(t, err)
					sigs := make([][]byte, len(attestingIndices))
					var zeroSig [field_params.MLDSA87SignatureLength]byte
					atts[i].Signatures = [][]byte{zeroSig[:]}

					for j, indice := range attestingIndices {
						hashTreeRoot, err := signing.ComputeSigningRoot(atts[i].Data, domain)
						require.NoError(t, err)
						lsig1, err := privKeys[indice].Sign(hashTreeRoot[:])
						require.NoError(t, err)
						sig := lsig1.Marshal()
						sigs[j] = sig
					}
					atts[i].Signatures = sigs
				}
				return atts
			},
			expectedAtts: func(inputAtts []*qrysmpb.Attestation) []*qrysmpb.Attestation {
				return []*qrysmpb.Attestation{inputAtts[0], inputAtts[1]}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proposerServer := &Server{
				AttPool:     attestations.NewPool(),
				HeadFetcher: &mock.ChainService{State: st, Root: genesisRoot[:]},
			}
			atts := tt.inputAtts()
			received, err := proposerServer.validateAndDeleteAttsInPool(context.Background(), st, atts)
			if tt.wantedErr != "" {
				assert.ErrorContains(t, tt.wantedErr, err)
				assert.Equal(t, nil, received)
			} else {
				assert.NoError(t, err)
				assert.DeepEqual(t, tt.expectedAtts(atts), received)
			}
		})
	}
}

func TestProposer_Deposits_ReturnsEmptyList_IfLatestExecutionDataEqGenesisExecution1Block(t *testing.T) {
	ctx := context.Background()

	height := big.NewInt(int64(params.BeaconConfig().ExecutionFollowDistance))
	p := &mockExecution.Chain{
		LatestBlockNumber: height,
		HashesByHeight: map[int][]byte{
			int(height.Int64()): []byte("0x0"),
		},
		GenesisExecutionBlock: height,
	}

	beaconState, err := state_native.InitializeFromProtoZond(&qrysmpb.BeaconStateZond{
		ExecutionData: &qrysmpb.ExecutionData{
			BlockHash:   bytesutil.PadTo([]byte("0x0"), 64),
			DepositRoot: make([]byte, 32),
		},
		ExecutionDepositIndex: 2,
	})
	require.NoError(t, err)
	blk := util.NewBeaconBlockZond()
	blk.Block.Slot = beaconState.Slot()
	blkRoot, err := blk.Block.HashTreeRoot()
	require.NoError(t, err)

	var mockSig [field_params.MLDSA87SignatureLength]byte
	var mockWithdrawalRecipient [field_params.WithdrawalRecipientLength]byte

	readyDeposits := []*qrysmpb.DepositContainer{
		{
			Index: 0,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("a"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
		{
			Index: 1,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte("b"), field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		},
	}

	var recentDeposits []*qrysmpb.DepositContainer
	for i := int64(2); i < 22; i++ {
		recentDeposits = append(recentDeposits, &qrysmpb.DepositContainer{
			Index: i,
			Deposit: &qrysmpb.Deposit{
				Data: &qrysmpb.Deposit_Data{
					PublicKey:           bytesutil.PadTo([]byte{byte(i)}, field_params.MLDSA87PubkeyLength),
					Signature:           mockSig[:],
					WithdrawalRecipient: mockWithdrawalRecipient[:],

					RandaoCommitment: make([]byte, 64),
				}},
		})
	}
	depositTrie, err := trie.NewTrie(params.BeaconConfig().DepositContractTreeDepth)
	require.NoError(t, err, "Could not setup deposit trie")

	depositCache, err := depositcache.New()
	require.NoError(t, err)

	for _, dp := range append(readyDeposits, recentDeposits...) {
		depositHash, err := dp.Deposit.Data.HashTreeRoot()
		require.NoError(t, err, "Unable to determine hashed value of deposit")

		assert.NoError(t, depositTrie.Insert(depositHash[:], int(dp.Index)))
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		assert.NoError(t, depositCache.InsertDeposit(ctx, dp.Deposit, uint64(dp.Index), dp.Index, root))
	}
	for _, dp := range recentDeposits {
		root, err := depositTrie.HashTreeRoot()
		require.NoError(t, err)
		depositCache.InsertPendingDeposit(ctx, dp.Deposit, uint64(dp.Index), dp.Index, root)
	}

	bs := &Server{
		BlockReceiver:          &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		HeadFetcher:            &mock.ChainService{State: beaconState, Root: blkRoot[:]},
		ChainStartFetcher:      p,
		ExecutionInfoFetcher:   p,
		ExecutionBlockFetcher:  p,
		DepositFetcher:         depositCache,
		PendingDepositsFetcher: depositCache,
	}

	// It should also return the recent deposits after their follow window.
	p.LatestBlockNumber = big.NewInt(0).Add(p.LatestBlockNumber, big.NewInt(10000))
	deposits, err := bs.deposits(ctx, beaconState, &qrysmpb.ExecutionData{})
	require.NoError(t, err)
	assert.Equal(t, 0, len(deposits), "Received unexpected number of pending deposits")
}

func TestProposer_DeleteAttsInPool_Aggregated(t *testing.T) {
	s := &Server{
		AttPool: attestations.NewPool(),
	}
	priv, err := ml_dsa_87.RandKey()
	require.NoError(t, err)
	lsig2, err := priv.Sign([]byte("foo"))
	require.NoError(t, err)
	sig := lsig2.Marshal()
	aggregatedAtts := []*qrysmpb.Attestation{
		util.HydrateAttestation(&qrysmpb.Attestation{Data: &qrysmpb.AttestationData{Slot: 1}, AggregationBits: bitfield.Bitlist{0b10101}, Signatures: [][]byte{sig, sig}}),
		util.HydrateAttestation(&qrysmpb.Attestation{Data: &qrysmpb.AttestationData{Slot: 1}, AggregationBits: bitfield.Bitlist{0b11010}, Signatures: [][]byte{sig, sig}})}
	unaggregatedAtts := []*qrysmpb.Attestation{
		util.HydrateAttestation(&qrysmpb.Attestation{Data: &qrysmpb.AttestationData{Slot: 1}, AggregationBits: bitfield.Bitlist{0b10010}, Signatures: [][]byte{sig}}),
		util.HydrateAttestation(&qrysmpb.Attestation{Data: &qrysmpb.AttestationData{Slot: 1}, AggregationBits: bitfield.Bitlist{0b10100}, Signatures: [][]byte{sig}})}

	require.NoError(t, s.AttPool.SaveAggregatedAttestations(aggregatedAtts))
	require.NoError(t, s.AttPool.SaveUnaggregatedAttestations(unaggregatedAtts))

	aa, err := attaggregation.Aggregate(aggregatedAtts)
	require.NoError(t, err)
	require.NoError(t, s.deleteAttsInPool(context.Background(), append(aa, unaggregatedAtts...)))
	assert.Equal(t, 0, len(s.AttPool.AggregatedAttestations()), "Did not delete aggregated attestation")
	atts, err := s.AttPool.UnaggregatedAttestations()
	require.NoError(t, err)
	assert.Equal(t, 0, len(atts), "Did not delete unaggregated attestation")
}

func TestProposer_GetSyncAggregate_OK(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	// TestMain selects minimal runtime settings, but plain go test uses the
	// mainnet protobuf types. Match this test's committee size to the binary.
	cfg := params.BeaconConfig().Copy()
	cfg.SyncCommitteeSize = fieldparams.SyncCommitteeLength
	params.OverrideBeaconConfig(cfg)
	aggregationBits := func(mask byte) []byte {
		bits := qrysmpb.NewSyncCommitteeAggregationBits()
		bits[0] = mask
		return bits
	}

	proposerServer := &Server{
		SyncChecker:       &mockSync.Sync{IsSyncing: false},
		SyncCommitteePool: synccommittee.NewStore(),
	}

	priv, err := ml_dsa_87.RandKey()
	require.NoError(t, err)
	sigsLen := 8
	sigs := make([][]byte, 0, sigsLen)
	for i := range sigsLen {
		lsig3, err := priv.Sign(fmt.Appendf(nil, "foo%d", i))
		require.NoError(t, err)
		sigs = append(sigs, lsig3.Marshal())
	}

	r := params.BeaconConfig().ZeroHash

	conts := []*qrysmpb.SyncCommitteeContribution{
		{Slot: 1, SubcommitteeIndex: 0, Signatures: [][]byte{sigs[0]}, AggregationBits: aggregationBits(0b0001), BlockRoot: r[:]},
		{Slot: 1, SubcommitteeIndex: 0, Signatures: [][]byte{sigs[0], sigs[3]}, AggregationBits: aggregationBits(0b1001), BlockRoot: r[:]},
		{Slot: 1, SubcommitteeIndex: 0, Signatures: [][]byte{sigs[1], sigs[2], sigs[3]}, AggregationBits: aggregationBits(0b1110), BlockRoot: r[:]},
		{Slot: 2, SubcommitteeIndex: 0, Signatures: [][]byte{sigs[1], sigs[3], sigs[5], sigs[7]}, AggregationBits: aggregationBits(0b10101010), BlockRoot: r[:]},
	}

	for _, cont := range conts {
		require.NoError(t, proposerServer.SyncCommitteePool.SaveSyncCommitteeContribution(cont))
	}

	for _, tt := range []struct {
		slot       primitives.Slot
		mask       byte
		signatures [][]byte
	}{
		{slot: 1, mask: 0xf, signatures: sigs[:4]},
		{slot: 2, mask: 0xaa, signatures: [][]byte{sigs[1], sigs[3], sigs[5], sigs[7]}},
		{slot: 3, mask: 0, signatures: [][]byte{}},
	} {
		t.Run(fmt.Sprintf("slot_%d", tt.slot), func(t *testing.T) {
			aggregate, err := proposerServer.getSyncAggregate(context.Background(), tt.slot, r, nil)
			require.NoError(t, err)
			want := &qrysmpb.SyncAggregate{
				SyncCommitteeBits:       aggregationBits(tt.mask),
				SyncCommitteeSignatures: tt.signatures,
			}
			require.DeepEqual(t, want, aggregate)
			_, err = aggregate.MarshalSSZ()
			require.NoError(t, err)
		})
	}
}

func TestProposer_PrepareBeaconProposer(t *testing.T) {
	type args struct {
		request *qrysmpb.PrepareBeaconProposerRequest
	}
	tests := []struct {
		name    string
		args    args
		wantErr string
	}{
		{
			name: "Happy Path",
			args: args{
				request: &qrysmpb.PrepareBeaconProposerRequest{
					Recipients: []*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{
						{
							FeeRecipient:   make([]byte, fieldparams.FeeRecipientLength),
							ValidatorIndex: 1,
						},
					},
				},
			},
			wantErr: "",
		},
		{
			name: "invalid fee recipient length",
			args: args{
				request: &qrysmpb.PrepareBeaconProposerRequest{
					Recipients: []*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{
						{
							FeeRecipient:   make([]byte, field_params.MLDSA87PubkeyLength),
							ValidatorIndex: 1,
						},
					},
				},
			},
			wantErr: "Invalid fee recipient address",
		},
		{
			name: "validator index not in the registry",
			args: args{
				request: &qrysmpb.PrepareBeaconProposerRequest{
					Recipients: []*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{
						{
							FeeRecipient:   make([]byte, fieldparams.FeeRecipientLength),
							ValidatorIndex: 1 << 40,
						},
					},
				},
			},
			wantErr: "is not in the registry",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := dbutil.SetupDB(t)
			ctx := context.Background()
			headState, _ := util.DeterministicGenesisStateZond(t, 4)
			proposerServer := &Server{BeaconDB: db, HeadFetcher: &mock.ChainService{State: headState}}
			_, err := proposerServer.PrepareBeaconProposer(ctx, tt.args.request)
			if tt.wantErr != "" {
				require.ErrorContains(t, tt.wantErr, err)
				return
			}
			require.NoError(t, err)
			address, err := proposerServer.BeaconDB.FeeRecipientByValidatorID(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, common.BytesToAddress(tt.args.request.Recipients[0].FeeRecipient), address)

		})
	}
}

func TestProposer_PrepareBeaconProposerOverlapping(t *testing.T) {
	hook := logTest.NewGlobal()
	db := dbutil.SetupDB(t)
	ctx := context.Background()
	headState, _ := util.DeterministicGenesisStateZond(t, 4)
	proposerServer := &Server{BeaconDB: db, HeadFetcher: &mock.ChainService{State: headState}}

	// New validator
	f := bytesutil.PadTo([]byte{0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF}, fieldparams.FeeRecipientLength)
	req := &qrysmpb.PrepareBeaconProposerRequest{
		Recipients: []*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{
			{FeeRecipient: f, ValidatorIndex: 1},
		},
	}
	_, err := proposerServer.PrepareBeaconProposer(ctx, req)
	require.NoError(t, err)
	require.LogsContain(t, hook, "Updated fee recipient addresses for validator indices")

	// Same validator
	hook.Reset()
	_, err = proposerServer.PrepareBeaconProposer(ctx, req)
	require.NoError(t, err)
	require.LogsDoNotContain(t, hook, "Updated fee recipient addresses for validator indices")

	// Same validator with different fee recipient
	hook.Reset()
	f = bytesutil.PadTo([]byte{0x01, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF}, fieldparams.FeeRecipientLength)
	req = &qrysmpb.PrepareBeaconProposerRequest{
		Recipients: []*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{
			{FeeRecipient: f, ValidatorIndex: 1},
		},
	}
	_, err = proposerServer.PrepareBeaconProposer(ctx, req)
	require.NoError(t, err)
	require.LogsContain(t, hook, "Updated fee recipient addresses for validator indices")

	// More than one validator
	hook.Reset()
	f = bytesutil.PadTo([]byte{0x01, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF}, fieldparams.FeeRecipientLength)
	req = &qrysmpb.PrepareBeaconProposerRequest{
		Recipients: []*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{
			{FeeRecipient: f, ValidatorIndex: 1},
			{FeeRecipient: f, ValidatorIndex: 2},
		},
	}
	_, err = proposerServer.PrepareBeaconProposer(ctx, req)
	require.NoError(t, err)
	require.LogsContain(t, hook, "Updated fee recipient addresses for validator indices")

	// Same validators
	hook.Reset()
	_, err = proposerServer.PrepareBeaconProposer(ctx, req)
	require.NoError(t, err)
	require.LogsDoNotContain(t, hook, "Updated fee recipient addresses for validator indices")
}

func BenchmarkServer_PrepareBeaconProposer(b *testing.B) {
	db := dbutil.SetupDB(b)
	ctx := context.Background()
	proposerServer := &Server{BeaconDB: db}

	f := bytesutil.PadTo([]byte{0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF, 0x01, 0xFF}, fieldparams.FeeRecipientLength)
	recipients := make([]*qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer, 0)
	for i := range 10000 {
		recipients = append(recipients, &qrysmpb.PrepareBeaconProposerRequest_FeeRecipientContainer{FeeRecipient: f, ValidatorIndex: primitives.ValidatorIndex(i)})
	}

	req := &qrysmpb.PrepareBeaconProposerRequest{
		Recipients: recipients,
	}

	for b.Loop() {
		_, err := proposerServer.PrepareBeaconProposer(ctx, req)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestProposer_SubmitValidatorRegistrations(t *testing.T) {
	ctx := context.Background()
	proposerServer := &Server{}
	reg := &qrysmpb.SignedValidatorRegistrationsV1{}
	_, err := proposerServer.SubmitValidatorRegistrations(ctx, reg)
	require.ErrorContains(t, builder.ErrNoBuilder.Error(), err)
	proposerServer = &Server{BlockBuilder: &builderTest.MockBuilderService{}}
	_, err = proposerServer.SubmitValidatorRegistrations(ctx, reg)
	require.ErrorContains(t, builder.ErrNoBuilder.Error(), err)
	proposerServer = &Server{BlockBuilder: &builderTest.MockBuilderService{HasConfigured: true}}
	_, err = proposerServer.SubmitValidatorRegistrations(ctx, reg)
	require.NoError(t, err)
	proposerServer = &Server{BlockBuilder: &builderTest.MockBuilderService{HasConfigured: true, ErrRegisterValidator: errors.New("bad")}}
	_, err = proposerServer.SubmitValidatorRegistrations(ctx, reg)
	require.ErrorContains(t, "bad", err)
}

func majorityVoteBoundaryTime(slot primitives.Slot) (uint64, uint64) {
	s := params.BeaconConfig().SlotsPerEpoch.Mul(uint64(params.BeaconConfig().EpochsPerExecutionVotingPeriod))
	slotStartTime := uint64(mockExecution.GenesisTime) + uint64((slot - (slot % (s))).Mul(params.BeaconConfig().SecondsPerSlot))
	earliestValidTime := slotStartTime - 2*params.BeaconConfig().SecondsPerExecutionBlock*params.BeaconConfig().ExecutionFollowDistance
	latestValidTime := slotStartTime - params.BeaconConfig().SecondsPerExecutionBlock*params.BeaconConfig().ExecutionFollowDistance

	return earliestValidTime, latestValidTime
}

func TestProposer_GetFeeRecipientByPubKey(t *testing.T) {
	db := dbutil.SetupDB(t)
	ctx := context.Background()
	numDeposits := uint64(64)
	beaconState, _ := util.DeterministicGenesisStateZond(t, numDeposits)
	bsRoot, err := beaconState.HashTreeRoot(ctx)
	require.NoError(t, err)
	proposerServer := &Server{
		BeaconDB:    db,
		HeadFetcher: &mock.ChainService{Root: bsRoot[:], State: beaconState},
	}
	pubkey, err := hexutil.Decode("0xa057816155ad77931185101128655c0191bd0214c201ca48ed887f6c4c6adf334070efcd75140eada5ac83a92506dd7a")
	require.NoError(t, err)
	resp, err := proposerServer.GetFeeRecipientByPubKey(ctx, &qrysmpb.FeeRecipientByPubKeyRequest{
		PublicKey: pubkey,
	})
	require.NoError(t, err)

	require.Equal(t, params.BeaconConfig().DefaultFeeRecipient.Hex(), hexutil.EncodeQ(resp.FeeRecipient))
	defaultFeeRecipient, err := common.NewAddressFromString("Q0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000046Fb65722E7b2455012BFEBf6177F1D2e9728D9")
	require.NoError(t, err)
	params.BeaconConfig().DefaultFeeRecipient = defaultFeeRecipient
	resp, err = proposerServer.GetFeeRecipientByPubKey(ctx, &qrysmpb.FeeRecipientByPubKeyRequest{
		PublicKey: beaconState.Validators()[0].PublicKey,
	})
	require.NoError(t, err)

	require.Equal(t, params.BeaconConfig().DefaultFeeRecipient.Hex(), common.BytesToAddress(resp.FeeRecipient).Hex())
	index, err := proposerServer.ValidatorIndex(ctx, &qrysmpb.ValidatorIndexRequest{
		PublicKey: beaconState.Validators()[0].PublicKey,
	})
	require.NoError(t, err)
	feeRecipient, err := common.NewAddressFromString("Q0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000055Fb65722E7b2455012BFEBf6177F1D2e9728D8")
	require.NoError(t, err)
	err = proposerServer.BeaconDB.SaveFeeRecipientsByValidatorIDs(ctx, []primitives.ValidatorIndex{index.Index}, []common.Address{feeRecipient})
	require.NoError(t, err)
	resp, err = proposerServer.GetFeeRecipientByPubKey(ctx, &qrysmpb.FeeRecipientByPubKeyRequest{
		PublicKey: beaconState.Validators()[0].PublicKey,
	})
	require.NoError(t, err)

	require.Equal(t, feeRecipient.Hex(), common.BytesToAddress(resp.FeeRecipient).Hex())
}

func TestServer_GetBeaconBlock_FarFutureSlotRejected(t *testing.T) {
	currentSlot := primitives.Slot(10)
	maxSlot := currentSlot + 2*params.BeaconConfig().SlotsPerEpoch
	proposerServer := &Server{
		TimeFetcher: &mock.ChainService{Slot: &currentSlot},
		SyncChecker: &mockSync.Sync{IsSyncing: true},
	}

	// Beyond the bound: rejected before any other dependency is consulted.
	_, err := proposerServer.GetBeaconBlock(context.Background(), &qrysmpb.BlockRequest{Slot: maxSlot + 1})
	require.NotNil(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	// At the bound: passes the check and reaches the syncing check.
	_, err = proposerServer.GetBeaconBlock(context.Background(), &qrysmpb.BlockRequest{Slot: maxSlot})
	require.NotNil(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
}

// exitPoolSignal closes done once exit selection has run. In BuildBlockParallel
// exit selection follows slashing selection in the consensus-fields goroutine,
// so this marks the point after which that goroutine's state mutations exist.
type exitPoolSignal struct {
	voluntaryexits.PoolManager
	once sync.Once
	done chan struct{}
}

func (p *exitPoolSignal) ExitsForInclusion(st state.ReadOnlyBeaconState, slot primitives.Slot) ([]*qrysmpb.SignedVoluntaryExit, error) {
	defer p.once.Do(func() { close(p.done) })
	return p.PoolManager.ExitsForInclusion(st, slot)
}

// feeRecipientGate parks getLocalPayload's fee-recipient lookup, which precedes
// its withdrawal calculation, until wait is closed.
type feeRecipientGate struct {
	db.HeadAccessDatabase
	wait   <-chan struct{}
	waited bool
}

func (g *feeRecipientGate) FeeRecipientByValidatorID(ctx context.Context, id primitives.ValidatorIndex) (common.Address, error) {
	select {
	case <-g.wait:
		g.waited = true
	case <-time.After(30 * time.Second):
	}
	return g.HeadAccessDatabase.FeeRecipientByValidatorID(ctx, id)
}

// recordingEngine keeps the withdrawals the proposer asked the execution
// client to build the payload with.
type recordingEngine struct {
	*mockExecution.EngineClient
	withdrawals []*enginev1.Withdrawal
}

func (e *recordingEngine) ForkchoiceUpdated(ctx context.Context, fcs *enginev1.ForkchoiceState, attr payloadattribute.Attributer) (*enginev1.PayloadIDBytes, []byte, error) {
	w, err := attr.Withdrawals()
	if err != nil {
		return nil, nil, err
	}
	e.withdrawals = w
	return e.EngineClient.ForkchoiceUpdated(ctx, fcs, attr)
}

func requireSameWithdrawals(t *testing.T, want, got []*enginev1.Withdrawal) {
	t.Helper()
	require.Equal(t, len(want), len(got), "withdrawal count")
	for i := range want {
		require.Equal(t, want[i].Index, got[i].Index)
		require.Equal(t, want[i].ValidatorIndex, got[i].ValidatorIndex)
		require.Equal(t, want[i].Amount, got[i].Amount)
		require.DeepEqual(t, want[i].Address, got[i].Address)
	}
}

// The consensus-fields goroutine applies pending slashings to the state it
// selects from. The payload's withdrawals must still come from the state as it
// was before this block's operations, even when slashing selection finishes
// first, and exits conflicting with those slashings must still be excluded.
func TestServer_BuildBlockParallel_PayloadWithdrawalsUnaffectedBySlashingSelection(t *testing.T) {
	for _, experimental := range []bool{false, true} {
		t.Run(fmt.Sprintf("experimental=%t", experimental), func(t *testing.T) {
			reset := features.InitWithReset(&features.Flags{EnableExperimentalState: experimental})
			t.Cleanup(reset)
			ctx := context.Background()
			beaconDB := dbutil.SetupDB(t)
			cfg := params.BeaconConfig()

			head, keys := util.DeterministicGenesisStateZond(t, 64)
			// Old enough for the validators to exit.
			require.NoError(t, head.SetSlot(cfg.SlotsPerEpoch.Mul(uint64(cfg.ShardCommitteePeriod))))
			// Validator 0 is first in the withdrawal sweep with excess balance, so
			// the payload must carry its partial withdrawal. Slashing it wipes the
			// excess, so a payload built from a slashed state would omit it.
			require.NoError(t, head.SetNextWithdrawalValidatorIndex(0))
			require.NoError(t, head.UpdateBalancesAtIndex(0, cfg.MaxEffectiveBalance+cfg.EffectiveBalanceIncrement))
			expected, err := head.ExpectedWithdrawals()
			require.NoError(t, err)
			require.Equal(t, 1, len(expected), "fixture: exactly validator 0 has a pending withdrawal")

			parentRoot := bytesutil.PadTo([]byte("parent"), 32)
			vs := getProposerServer(beaconDB, head, parentRoot)
			ps0, err := util.GenerateProposerSlashingForValidator(head, keys[0], 0)
			require.NoError(t, err)
			require.NoError(t, vs.SlashingsPool.InsertProposerSlashing(ctx, head, ps0))
			exit0, err := util.GenerateVoluntaryExits(head, keys[0], 0)
			require.NoError(t, err)
			exit1, err := util.GenerateVoluntaryExits(head, keys[1], 1)
			require.NoError(t, err)
			vs.ExitPool.InsertVoluntaryExit(exit0)
			vs.ExitPool.InsertVoluntaryExit(exit1)

			// Deterministic ordering: the payload's withdrawal calculation waits
			// until slashing and exit selection have finished.
			consensusDone := make(chan struct{})
			vs.ExitPool = &exitPoolSignal{PoolManager: vs.ExitPool, done: consensusDone}
			gate := &feeRecipientGate{HeadAccessDatabase: beaconDB, wait: consensusDone}
			vs.BeaconDB = gate

			random, err := helpers.RandaoMix(head, slots.ToEpoch(head.Slot()))
			require.NoError(t, err)
			blockSlot := head.Slot() + 1
			timeStamp, err := slots.ToTime(head.GenesisTime(), blockSlot)
			require.NoError(t, err)
			engine := &recordingEngine{EngineClient: &mockExecution.EngineClient{
				PayloadIDBytes: &enginev1.PayloadIDBytes{1},
				ExecutionPayloadZond: &enginev1.ExecutionPayloadZond{
					ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
					FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
					StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
					ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
					LogsBloom:     make([]byte, fieldparams.LogsBloomLength),
					PrevRandao:    random,
					BaseFeePerGas: make([]byte, fieldparams.RootLength),
					BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
					Transactions:  make([][]byte, 0),
					ExtraData:     make([]byte, 0),
					BlockNumber:   1,
					GasLimit:      2,
					GasUsed:       3,
					Timestamp:     uint64(timeStamp.Unix()),
				},
			}}
			vs.ExecutionEngineCaller = engine

			sBlk, err := getEmptyBlock(blockSlot)
			require.NoError(t, err)
			sBlk.SetSlot(blockSlot)
			sBlk.SetParentRoot(parentRoot)
			idx, err := helpers.BeaconProposerIndex(ctx, head)
			require.NoError(t, err)
			sBlk.SetProposerIndex(idx)

			// Payload-cache miss: the proposer payload ID cache is empty.
			require.NoError(t, vs.BuildBlockParallel(ctx, sBlk, head, true /* skipMevBoost */))
			require.Equal(t, true, gate.waited, "ordering hook did not fire: slashing selection was not forced first")

			// Payload withdrawals match the state before this block's operations.
			requireSameWithdrawals(t, expected, engine.withdrawals)
			// The state handed to payload construction was never mutated.
			after, err := head.ExpectedWithdrawals()
			require.NoError(t, err)
			requireSameWithdrawals(t, expected, after)
			// The slashing was packed and the conflicting exit excluded.
			require.Equal(t, 1, len(sBlk.Block().Body().ProposerSlashings()))
			exits := sBlk.Block().Body().VoluntaryExits()
			require.Equal(t, 1, len(exits))
			require.Equal(t, primitives.ValidatorIndex(1), exits[0].Exit.ValidatorIndex)
		})
	}
}
