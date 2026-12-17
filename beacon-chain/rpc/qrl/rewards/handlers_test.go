package rewards

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/theQRL/go-bitfield"
	mock "github.com/theQRL/qrysm/beacon-chain/blockchain/testing"
	"github.com/theQRL/qrysm/beacon-chain/core/altair"
	"github.com/theQRL/qrysm/beacon-chain/core/helpers"
	"github.com/theQRL/qrysm/beacon-chain/core/signing"
	"github.com/theQRL/qrysm/beacon-chain/rpc/testutil"
	"github.com/theQRL/qrysm/beacon-chain/state"
	mockstategen "github.com/theQRL/qrysm/beacon-chain/state/stategen/mock"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/interfaces"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/crypto/ml_dsa_87"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	http2 "github.com/theQRL/qrysm/network/http"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
)

func BlockRewardTestSetup(t *testing.T) (state.BeaconState, interfaces.SignedBeaconBlock) {
	helpers.ClearCache()

	valCount := 256

	st, err := util.NewBeaconStateZond()
	require.NoError(t, st.SetSlot(1))
	require.NoError(t, err)
	validators := make([]*qrysmpb.Validator, 0, valCount)
	balances := make([]uint64, 0, valCount)
	secretKeys := make([]ml_dsa_87.MLDSA87Key, 0, valCount)
	for range valCount {
		mlDSA87Key, err := ml_dsa_87.RandKey()
		require.NoError(t, err)
		secretKeys = append(secretKeys, mlDSA87Key)
		validators = append(validators, &qrysmpb.Validator{
			PublicKey:         mlDSA87Key.PublicKey().Marshal(),
			ExitEpoch:         params.BeaconConfig().FarFutureEpoch,
			WithdrawableEpoch: params.BeaconConfig().FarFutureEpoch,
			EffectiveBalance:  params.BeaconConfig().MaxEffectiveBalance,
		})
		balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
	}
	require.NoError(t, st.SetValidators(validators))
	require.NoError(t, st.SetBalances(balances))
	require.NoError(t, st.SetCurrentParticipationBits(make([]byte, valCount)))
	syncCommittee, err := altair.NextSyncCommittee(context.Background(), st)
	require.NoError(t, err)
	require.NoError(t, st.SetCurrentSyncCommittee(syncCommittee))
	slot0bRoot := bytesutil.PadTo([]byte("slot0root"), 32)
	bRoots := make([][]byte, fieldparams.BlockRootsLength)
	bRoots[0] = slot0bRoot
	require.NoError(t, st.SetBlockRoots(bRoots))

	b := util.HydrateSignedBeaconBlockZond(util.NewBeaconBlockZond())
	b.Block.Slot = 2
	// we have to set the proposer index to the value that will be randomly chosen (fortunately it's deterministic)
	b.Block.ProposerIndex = 12
	b.Block.Body.Attestations = []*qrysmpb.Attestation{
		{
			AggregationBits: bitfield.Bitlist{0b00000111},
			Data:            util.HydrateAttestationData(&qrysmpb.AttestationData{}),
			Signatures:      [][]byte{make([]byte, field_params.MLDSA87SignatureLength), make([]byte, field_params.MLDSA87SignatureLength)},
		},
		{
			AggregationBits: bitfield.Bitlist{0b00000111},
			Data:            util.HydrateAttestationData(&qrysmpb.AttestationData{}),
			Signatures:      [][]byte{make([]byte, field_params.MLDSA87SignatureLength), make([]byte, field_params.MLDSA87SignatureLength)},
		},
	}
	attData1 := util.HydrateAttestationData(&qrysmpb.AttestationData{BeaconBlockRoot: bytesutil.PadTo([]byte("root1"), 32)})
	attData2 := util.HydrateAttestationData(&qrysmpb.AttestationData{BeaconBlockRoot: bytesutil.PadTo([]byte("root2"), 32)})
	domain, err := signing.Domain(st.Fork(), 0, params.BeaconConfig().DomainBeaconAttester, st.GenesisValidatorsRoot())
	require.NoError(t, err)
	sigRoot1, err := signing.ComputeSigningRoot(attData1, domain)
	require.NoError(t, err)
	sigRoot2, err := signing.ComputeSigningRoot(attData2, domain)
	require.NoError(t, err)
	attSig1, err := secretKeys[0].Sign(sigRoot1[:])
	require.NoError(t, err)
	attSig2, err := secretKeys[0].Sign(sigRoot2[:])
	require.NoError(t, err)
	b.Block.Body.AttesterSlashings = []*qrysmpb.AttesterSlashing{
		{
			Attestation_1: &qrysmpb.IndexedAttestation{
				AttestingIndices: []uint64{0},
				Data:             attData1,
				Signatures:       [][]byte{attSig1.Marshal()},
			},
			Attestation_2: &qrysmpb.IndexedAttestation{
				AttestingIndices: []uint64{0},
				Data:             attData2,
				Signatures:       [][]byte{attSig2.Marshal()},
			},
		},
	}
	header1 := &qrysmpb.BeaconBlockHeader{
		Slot:          0,
		ProposerIndex: 1,
		ParentRoot:    bytesutil.PadTo([]byte("root1"), 32),
		StateRoot:     bytesutil.PadTo([]byte("root1"), 32),
		BodyRoot:      bytesutil.PadTo([]byte("root1"), 32),
	}
	header2 := &qrysmpb.BeaconBlockHeader{
		Slot:          0,
		ProposerIndex: 1,
		ParentRoot:    bytesutil.PadTo([]byte("root2"), 32),
		StateRoot:     bytesutil.PadTo([]byte("root2"), 32),
		BodyRoot:      bytesutil.PadTo([]byte("root2"), 32),
	}
	domain, err = signing.Domain(st.Fork(), 0, params.BeaconConfig().DomainBeaconProposer, st.GenesisValidatorsRoot())
	require.NoError(t, err)
	sigRoot1, err = signing.ComputeSigningRoot(header1, domain)
	require.NoError(t, err)
	sigRoot2, err = signing.ComputeSigningRoot(header2, domain)
	require.NoError(t, err)
	hSig1, err := secretKeys[1].Sign(sigRoot1[:])
	require.NoError(t, err)
	hSig2, err := secretKeys[1].Sign(sigRoot2[:])
	require.NoError(t, err)
	b.Block.Body.ProposerSlashings = []*qrysmpb.ProposerSlashing{
		{
			Header_1: &qrysmpb.SignedBeaconBlockHeader{
				Header:    header1,
				Signature: hSig1.Marshal(),
			},
			Header_2: &qrysmpb.SignedBeaconBlockHeader{
				Header:    header2,
				Signature: hSig2.Marshal(),
			},
		},
	}
	scBits := bitfield.NewBitvector128()
	scBits.SetBitAt(10, true)
	scBits.SetBitAt(12, true)
	domain, err = signing.Domain(st.Fork(), 0, params.BeaconConfig().DomainSyncCommittee, st.GenesisValidatorsRoot())
	require.NoError(t, err)
	sszBytes := primitives.SSZBytes(slot0bRoot)
	r, err := signing.ComputeSigningRoot(&sszBytes, domain)
	require.NoError(t, err)
	// Bits set in sync committee bits determine which validators will be treated as participating in sync committee.
	// These validators have to sign the message.
	lsig5, err := secretKeys[149].Sign(r[:])
	require.NoError(t, err)
	sig1 := lsig5.Marshal()
	lsig6, err := secretKeys[48].Sign(r[:])
	require.NoError(t, err)
	sig2 := lsig6.Marshal()
	b.Block.Body.SyncAggregate = &qrysmpb.SyncAggregate{SyncCommitteeBits: scBits, SyncCommitteeSignatures: [][]byte{sig1, sig2}}

	sbb, err := blocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)

	return st, sbb
}

func TestBlockRewards(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		st, sbb := BlockRewardTestSetup(t)

		blkRoot, err := sbb.Block().HashTreeRoot()
		require.NoError(t, err)
		mockChainService := &mock.ChainService{OptimisticRoots: map[[32]byte]bool{blkRoot: true}}
		s := &Server{
			Blocker: &testutil.MockBlocker{SlotBlockMap: map[primitives.Slot]interfaces.ReadOnlySignedBeaconBlock{
				2: sbb,
			}},
			OptimisticModeFetcher: mockChainService,
			FinalizationFetcher:   mockChainService,
			ReplayerBuilder:       mockstategen.NewMockReplayerBuilder(mockstategen.WithMockState(st)),
		}

		url := "http://only.the.slot.number.at.the.end.is.important/2"
		request := httptest.NewRequest("GET", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.BlockRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &BlockRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		assert.Equal(t, "12", resp.Data.ProposerIndex)
		assert.Equal(t, "112934", resp.Data.Total)
		assert.Equal(t, "0", resp.Data.Attestations)
		assert.Equal(t, "112934", resp.Data.SyncAggregate)
		assert.Equal(t, "0", resp.Data.AttesterSlashings)
		assert.Equal(t, "0", resp.Data.ProposerSlashings)
		assert.Equal(t, true, resp.ExecutionOptimistic)
		assert.Equal(t, false, resp.Finalized)
	})
	t.Run("genesis slot returns bad request", func(t *testing.T) {
		b := util.HydrateSignedBeaconBlockZond(util.NewBeaconBlockZond())
		b.Block.Slot = 0
		sbb, err := blocks.NewSignedBeaconBlock(b)
		require.NoError(t, err)

		s := &Server{
			Blocker: &testutil.MockBlocker{SlotBlockMap: map[primitives.Slot]interfaces.ReadOnlySignedBeaconBlock{
				0: sbb,
			}},
		}
		request := httptest.NewRequest("GET", "http://only.the.slot.number.at.the.end.is.important/0", nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.BlockRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
	})
}

func TestAttestationRewards(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	helpers.ClearCache()

	valCount := 64

	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)
	require.NoError(t, st.SetSlot(params.BeaconConfig().SlotsPerEpoch*3-1))
	validators := make([]*qrysmpb.Validator, 0, valCount)
	balances := make([]uint64, 0, valCount)
	secretKeys := make([]ml_dsa_87.MLDSA87Key, 0, valCount)
	for i := range valCount {
		mlDSA87Key, err := ml_dsa_87.RandKey()
		require.NoError(t, err)
		secretKeys = append(secretKeys, mlDSA87Key)
		validators = append(validators, &qrysmpb.Validator{
			PublicKey:         mlDSA87Key.PublicKey().Marshal(),
			ExitEpoch:         params.BeaconConfig().FarFutureEpoch,
			WithdrawableEpoch: params.BeaconConfig().FarFutureEpoch,
			EffectiveBalance:  params.BeaconConfig().MaxEffectiveBalance / 64 * uint64(i+1),
		})
		balances = append(balances, params.BeaconConfig().MaxEffectiveBalance/64*uint64(i+1))
	}
	require.NoError(t, st.SetValidators(validators))
	require.NoError(t, st.SetBalances(balances))
	require.NoError(t, st.SetInactivityScores(make([]uint64, len(validators))))
	participation := make([]byte, len(validators))
	for i := range participation {
		participation[i] = 0b111
	}
	require.NoError(t, st.SetCurrentParticipationBits(participation))
	require.NoError(t, st.SetPreviousParticipationBits(participation))

	attBlkRoot, err := st.LatestBlockHeader().HashTreeRoot()
	require.NoError(t, err)
	currentSlot := params.BeaconConfig().SlotsPerEpoch * 3
	headRoot := [32]byte{'h'}
	mockChainService := &mock.ChainService{
		Optimistic:      true,
		OptimisticRoots: map[[32]byte]bool{attBlkRoot: true},
		Slot:            &currentSlot,
		Root:            headRoot[:],
		Ancestors:       map[[32]byte][32]byte{headRoot: attBlkRoot},
	}
	s := &Server{
		Stater: &testutil.MockStater{StatesBySlot: map[primitives.Slot]state.BeaconState{
			params.BeaconConfig().SlotsPerEpoch*3 - 1: st,
		}},
		TimeFetcher:           mockChainService,
		OptimisticModeFetcher: mockChainService,
		FinalizationFetcher:   mockChainService,
		HeadFetcher:           mockChainService,
		ForkchoiceFetcher:     mockChainService,
	}

	t.Run("ideal rewards", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 32, len(resp.Data.IdealRewards))
		sum := uint64(0)
		for _, r := range resp.Data.IdealRewards {
			hr, err := strconv.ParseUint(r.Head, 10, 64)
			require.NoError(t, err)
			sr, err := strconv.ParseUint(r.Source, 10, 64)
			require.NoError(t, err)
			tr, err := strconv.ParseUint(r.Target, 10, 64)
			require.NoError(t, err)
			sum += hr + sr + tr
		}
		assert.Equal(t, uint64(46488068391), sum)
	})

	t.Run("filtered vals", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		var body bytes.Buffer
		pubkey := fmt.Sprintf("%#x", secretKeys[10].PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"20", pubkey})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 2, len(resp.Data.TotalRewards))
		sum := uint64(0)
		for _, r := range resp.Data.TotalRewards {
			hr, err := strconv.ParseUint(r.Head, 10, 64)
			require.NoError(t, err)
			sr, err := strconv.ParseUint(r.Source, 10, 64)
			require.NoError(t, err)
			tr, err := strconv.ParseUint(r.Target, 10, 64)
			require.NoError(t, err)
			sum += hr + sr + tr
		}
		assert.Equal(t, uint64(958516872), sum)
	})
	t.Run("all vals", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 64, len(resp.Data.TotalRewards))
		sum := uint64(0)
		for _, r := range resp.Data.TotalRewards {
			hr, err := strconv.ParseUint(r.Head, 10, 64)
			require.NoError(t, err)
			sr, err := strconv.ParseUint(r.Source, 10, 64)
			require.NoError(t, err)
			tr, err := strconv.ParseUint(r.Target, 10, 64)
			require.NoError(t, err)
			sum += hr + sr + tr
		}
		assert.Equal(t, uint64(62303596782), sum)
	})
	t.Run("penalty", func(t *testing.T) {
		st := st.Copy()
		validators := st.Validators()
		validators[63].Slashed = true
		require.NoError(t, st.SetValidators(validators))

		s := &Server{
			Stater: &testutil.MockStater{StatesBySlot: map[primitives.Slot]state.BeaconState{
				params.BeaconConfig().SlotsPerEpoch*3 - 1: st,
			}},
			TimeFetcher:           mockChainService,
			OptimisticModeFetcher: mockChainService,
			FinalizationFetcher:   mockChainService,
			HeadFetcher:           mockChainService,
			ForkchoiceFetcher:     mockChainService,
		}

		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		var body bytes.Buffer
		valIds, err := json.Marshal([]string{"63"})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		assert.Equal(t, "0", resp.Data.TotalRewards[0].Head)
		assert.Equal(t, "-497008750", resp.Data.TotalRewards[0].Source)
		assert.Equal(t, "-923016250", resp.Data.TotalRewards[0].Target)
		assert.Equal(t, "0", resp.Data.TotalRewards[0].Inactivity)
	})
	t.Run("inactivity", func(t *testing.T) {
		st := st.Copy()
		validators := st.Validators()
		validators[63].Slashed = true
		require.NoError(t, st.SetValidators(validators))
		inactivityScores, err := st.InactivityScores()
		require.NoError(t, err)
		// Outside a leak the score rises by 4 and recovers by 16 before the
		// penalty is charged, so it is charged at 10.
		inactivityScores[63] = 22
		require.NoError(t, st.SetInactivityScores(inactivityScores))

		s := &Server{
			Stater: &testutil.MockStater{StatesBySlot: map[primitives.Slot]state.BeaconState{
				params.BeaconConfig().SlotsPerEpoch*3 - 1: st,
			}},
			TimeFetcher:           mockChainService,
			OptimisticModeFetcher: mockChainService,
			FinalizationFetcher:   mockChainService,
			HeadFetcher:           mockChainService,
			ForkchoiceFetcher:     mockChainService,
		}

		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		var body bytes.Buffer
		valIds, err := json.Marshal([]string{"63"})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		assert.Equal(t, "-1525878906", resp.Data.TotalRewards[0].Inactivity)
	})
	t.Run("matches epoch processing in a leak", func(t *testing.T) {
		// Epoch 0 is finalized, so this is a leak: offline scores go 8 to 12.
		expectRewardsMatchEpochProcessing(t, epochRewardsState(t, 32, 8))
	})
	t.Run("matches epoch processing that ends the leak", func(t *testing.T) {
		// Epoch 6 is justified and 7/8 vote in both epochs, so processing
		// justifies 7, finalizes 6 and ends the leak: timely votes earn again,
		// and offline scores go 20 to 24, then recover to 8.
		st := epochRewardsState(t, 8, 20)
		justified := &qrysmpb.Checkpoint{Epoch: 6, Root: make([]byte, fieldparams.RootLength)}
		require.NoError(t, st.SetCurrentJustifiedCheckpoint(justified))
		expectRewardsMatchEpochProcessing(t, st)
	})
	t.Run("zero state root (state at skipped slot) uses ancestor root", func(t *testing.T) {
		// A state replayed past the last block of the epoch carries a header
		// whose state root is zero; its hash tree root is not a stored block
		// root, so looking it up used to fail with "could not find block in
		// DB" (500). The root must come from fork choice instead. (upstream #17112)
		st := st.Copy()
		header := st.LatestBlockHeader()
		header.StateRoot = params.BeaconConfig().ZeroHash[:]
		require.NoError(t, st.SetLatestBlockHeader(header))
		headerRoot, err := header.HashTreeRoot()
		require.NoError(t, err)
		ancestorRoot := [32]byte{'a'}
		require.NotEqual(t, ancestorRoot, headerRoot)

		chain := &mock.ChainService{
			Optimistic:      true,
			OptimisticRoots: map[[32]byte]bool{ancestorRoot: true},
			Slot:            &currentSlot,
			Root:            headRoot[:],
			Ancestors:       map[[32]byte][32]byte{headRoot: ancestorRoot},
		}
		server := &Server{
			Stater: &testutil.MockStater{StatesBySlot: map[primitives.Slot]state.BeaconState{
				params.BeaconConfig().SlotsPerEpoch*3 - 1: st,
			}},
			TimeFetcher:           chain,
			OptimisticModeFetcher: chain,
			FinalizationFetcher:   chain,
			HeadFetcher:           chain,
			ForkchoiceFetcher:     chain,
		}

		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		server.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		assert.Equal(t, true, resp.ExecutionOptimistic)
		assert.Equal(t, ancestorRoot, chain.OptimisticCheckRootReceived)
	})
	t.Run("node not optimistic skips per-root lookup", func(t *testing.T) {
		chain := &mock.ChainService{
			Optimistic:      false,
			OptimisticRoots: map[[32]byte]bool{attBlkRoot: true},
			Slot:            &currentSlot,
			Root:            headRoot[:],
			Ancestors:       map[[32]byte][32]byte{headRoot: attBlkRoot},
		}
		server := &Server{
			Stater: &testutil.MockStater{StatesBySlot: map[primitives.Slot]state.BeaconState{
				params.BeaconConfig().SlotsPerEpoch*3 - 1: st,
			}},
			TimeFetcher:           chain,
			OptimisticModeFetcher: chain,
			FinalizationFetcher:   chain,
			HeadFetcher:           chain,
			ForkchoiceFetcher:     chain,
		}

		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		server.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		assert.Equal(t, false, resp.ExecutionOptimistic)
		assert.Equal(t, [32]byte{}, chain.OptimisticCheckRootReceived)
	})
	t.Run("invalid validator index/pubkey", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		var body bytes.Buffer
		valIds, err := json.Marshal([]string{"10", "foo"})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, "foo is not a validator index or pubkey", e.Message)
	})
	t.Run("unknown validator pubkey", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		var body bytes.Buffer
		privkey, err := ml_dsa_87.RandKey()
		require.NoError(t, err)
		pubkey := fmt.Sprintf("%#x", privkey.PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"10", pubkey})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, "No validator index found for pubkey "+pubkey, e.Message)
	})
	t.Run("validator index too large", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		var body bytes.Buffer
		valIds, err := json.Marshal([]string{"10", "999"})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, "Validator index 999 is too large. Maximum allowed index is 63", e.Message)
	})
	t.Run("invalid epoch", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/foo"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, true, strings.Contains(e.Message, "Could not decode epoch"))
	})
	t.Run("previous epoch", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/2"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusNotFound, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusNotFound, e.Code)
		assert.Equal(t, "Attestation rewards are available after two epoch transitions to ensure all attestations have a chance of inclusion", e.Message)
	})
	t.Run("overflow future epoch", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/18446744073709551615"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		assert.Equal(t, http.StatusNotFound, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusNotFound, e.Code)
		assert.Equal(t, "Attestation rewards are available after two epoch transitions to ensure all attestations have a chance of inclusion", e.Message)
	})
	t.Run("deduplicates repeated validator IDs", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"
		pubkey := fmt.Sprintf("%#x", secretKeys[10].PublicKey().Marshal())
		// Repeat the same validator enough times to equal valCount to also verify
		// that the all-validators fast path is never triggered by duplicates.
		ids := make([]string, 0, valCount)
		for range valCount - 1 {
			ids = append(ids, "10")
		}
		ids = append(ids, pubkey)
		valIds, err := json.Marshal(ids)
		require.NoError(t, err)

		request := httptest.NewRequest("POST", url, bytes.NewReader(valIds))
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.AttestationRewards(writer, request)
		require.Equal(t, http.StatusOK, writer.Code)
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 1, len(resp.Data.TotalRewards))
		assert.Equal(t, "10", resp.Data.TotalRewards[0].ValidatorIndex)
	})
	t.Run("preserves rewards for all validators in non-canonical order", func(t *testing.T) {
		url := "http://only.the.epoch.number.at.the.end.is.important/1"

		// Fetch canonical order baseline.
		allReq := httptest.NewRequest("POST", url, nil)
		allWriter := httptest.NewRecorder()
		allWriter.Body = &bytes.Buffer{}
		s.AttestationRewards(allWriter, allReq)
		require.Equal(t, http.StatusOK, allWriter.Code)
		allResp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(allWriter.Body.Bytes(), allResp))
		require.Equal(t, valCount, len(allResp.Data.TotalRewards))

		// Request all validators in reverse order.
		revIds := make([]string, valCount)
		for i := range valCount {
			revIds[i] = strconv.Itoa(valCount - 1 - i)
		}
		rawRev, err := json.Marshal(revIds)
		require.NoError(t, err)

		revReq := httptest.NewRequest("POST", url, bytes.NewReader(rawRev))
		revWriter := httptest.NewRecorder()
		revWriter.Body = &bytes.Buffer{}
		s.AttestationRewards(revWriter, revReq)
		require.Equal(t, http.StatusOK, revWriter.Code)
		revResp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(revWriter.Body.Bytes(), revResp))
		require.Equal(t, valCount, len(revResp.Data.TotalRewards))

		for i := range valCount {
			assert.DeepEqual(t, allResp.Data.TotalRewards[valCount-1-i], revResp.Data.TotalRewards[i])
		}
	})
}

// epochRewardsState returns a state at the end of epoch 7, with epoch 0
// finalized. The last offline validators cast no vote and have the given
// inactivity score.
func epochRewardsState(t *testing.T, offline int, score uint64) state.BeaconState {
	t.Helper()
	const valCount = 64
	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)
	require.NoError(t, st.SetSlot(params.BeaconConfig().SlotsPerEpoch*8-1))
	validators := make([]*qrysmpb.Validator, valCount)
	balances := make([]uint64, valCount)
	scores := make([]uint64, valCount)
	participation := make([]byte, valCount)
	for i := range valCount {
		validators[i] = &qrysmpb.Validator{
			PublicKey:         bytesutil.PadTo([]byte{byte(i)}, fieldparams.MLDSA87PubkeyLength),
			ExitEpoch:         params.BeaconConfig().FarFutureEpoch,
			WithdrawableEpoch: params.BeaconConfig().FarFutureEpoch,
			EffectiveBalance:  params.BeaconConfig().MaxEffectiveBalance,
		}
		balances[i] = params.BeaconConfig().MaxEffectiveBalance
		if i >= valCount-offline {
			scores[i] = score
		} else {
			participation[i] = 0b111
		}
	}
	require.NoError(t, st.SetValidators(validators))
	require.NoError(t, st.SetBalances(balances))
	require.NoError(t, st.SetInactivityScores(scores))
	require.NoError(t, st.SetPreviousParticipationBits(participation))
	require.NoError(t, st.SetCurrentParticipationBits(participation))
	return st
}

// expectRewardsMatchEpochProcessing checks the handler against epoch
// processing: each validator's head, source, target and inactivity must sum
// to its balance change. It also checks that a request naming only validators
// 0 and 63 returns the figures those two have in the request for all.
func expectRewardsMatchEpochProcessing(t *testing.T, pre state.BeaconState) {
	t.Helper()
	attBlkRoot, err := pre.LatestBlockHeader().HashTreeRoot()
	require.NoError(t, err)
	currentSlot := params.BeaconConfig().SlotsPerEpoch * 8
	headRoot := [32]byte{'h'}
	chainService := &mock.ChainService{
		Slot:      &currentSlot,
		Root:      headRoot[:],
		Ancestors: map[[32]byte][32]byte{headRoot: attBlkRoot},
	}
	s := &Server{
		TimeFetcher:           chainService,
		OptimisticModeFetcher: chainService,
		FinalizationFetcher:   chainService,
		HeadFetcher:           chainService,
		ForkchoiceFetcher:     chainService,
	}
	rewardsOf := func(body io.Reader) AttestationRewards {
		request := httptest.NewRequest("POST", "http://only.the.epoch.number.at.the.end.is.important/6", body)
		writer := httptest.NewRecorder()
		// The handler changes its state, so each request gets a copy.
		s.Stater = &testutil.MockStater{StatesBySlot: map[primitives.Slot]state.BeaconState{pre.Slot(): pre.Copy()}}
		s.AttestationRewards(writer, request)
		require.Equal(t, http.StatusOK, writer.Code, writer.Body.String())
		resp := &AttestationRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		return resp.Data
	}

	all := rewardsOf(nil)
	require.Equal(t, pre.NumValidators(), len(all.TotalRewards))
	post, err := altair.ProcessEpoch(context.Background(), pre.Copy())
	require.NoError(t, err)
	for i, reward := range all.TotalRewards {
		var total int64
		for _, value := range []string{reward.Head, reward.Source, reward.Target, reward.Inactivity} {
			parsed, err := strconv.ParseInt(value, 10, 64)
			require.NoError(t, err)
			total += parsed
		}
		applied := int64(post.Balances()[i]) - int64(pre.Balances()[i])
		require.Equal(t, applied, total, "validator %d", i)
	}

	two := rewardsOf(strings.NewReader(`["0","63"]`))
	require.DeepEqual(t, []TotalAttestationReward{all.TotalRewards[0], all.TotalRewards[63]}, two.TotalRewards)

	// Deduplication must preserve first-seen order and each validator's rewards.
	repeated := rewardsOf(strings.NewReader(`["63","0","63","0"]`))
	require.DeepEqual(t, []TotalAttestationReward{all.TotalRewards[63], all.TotalRewards[0]}, repeated.TotalRewards)
}

func TestSyncCommiteeRewards(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	helpers.ClearCache()

	const valCount = 1024
	// we have to set the proposer index to the value that will be randomly chosen (fortunately it's deterministic)
	const proposerIndex = 7

	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)
	require.NoError(t, st.SetSlot(params.BeaconConfig().SlotsPerEpoch-1))
	validators := make([]*qrysmpb.Validator, 0, valCount)
	secretKeys := make([]ml_dsa_87.MLDSA87Key, 0, valCount)
	for range valCount {
		mlDSA87Key, err := ml_dsa_87.RandKey()
		require.NoError(t, err)
		secretKeys = append(secretKeys, mlDSA87Key)
		validators = append(validators, &qrysmpb.Validator{
			PublicKey:         mlDSA87Key.PublicKey().Marshal(),
			ExitEpoch:         params.BeaconConfig().FarFutureEpoch,
			WithdrawableEpoch: params.BeaconConfig().FarFutureEpoch,
			EffectiveBalance:  params.BeaconConfig().MaxEffectiveBalance,
		})
	}
	require.NoError(t, st.SetValidators(validators))
	require.NoError(t, st.SetInactivityScores(make([]uint64, len(validators))))
	syncCommitteePubkeys := make([][]byte, fieldparams.SyncCommitteeLength)
	for i := range fieldparams.SyncCommitteeLength {
		syncCommitteePubkeys[i] = secretKeys[i].PublicKey().Marshal()
	}
	require.NoError(t, err)
	require.NoError(t, st.SetCurrentSyncCommittee(&qrysmpb.SyncCommittee{
		Pubkeys: syncCommitteePubkeys,
	}))

	b := util.HydrateSignedBeaconBlockZond(util.NewBeaconBlockZond())
	b.Block.Slot = 128
	b.Block.ProposerIndex = proposerIndex
	scBits := bitfield.NewBitvector128()
	// last 10 sync committee members didn't perform their duty
	for i := range uint64(fieldparams.SyncCommitteeLength - 2) {
		scBits.SetBitAt(i, true)
	}
	domain, err := signing.Domain(st.Fork(), 0, params.BeaconConfig().DomainSyncCommittee, st.GenesisValidatorsRoot())
	require.NoError(t, err)
	sszBytes := primitives.SSZBytes("")
	r, err := signing.ComputeSigningRoot(&sszBytes, domain)
	require.NoError(t, err)
	// Bits set in sync committee bits determine which validators will be treated as participating in sync committee.
	// These validators have to sign the message.
	sigs := make([][]byte, fieldparams.SyncCommitteeLength-2)
	for i := range sigs {
		lsig7, err := secretKeys[i].Sign(r[:])
		require.NoError(t, err)
		sigs[i] = lsig7.Marshal()
	}
	b.Block.Body.SyncAggregate = &qrysmpb.SyncAggregate{SyncCommitteeBits: scBits, SyncCommitteeSignatures: sigs}
	sbb, err := blocks.NewSignedBeaconBlock(b)
	require.NoError(t, err)
	scBlkRoot, err := sbb.Block().HashTreeRoot()
	require.NoError(t, err)

	currentSlot := params.BeaconConfig().SlotsPerEpoch
	mockChainService := &mock.ChainService{OptimisticRoots: map[[32]byte]bool{scBlkRoot: true}, Slot: &currentSlot}
	s := &Server{
		Blocker: &testutil.MockBlocker{SlotBlockMap: map[primitives.Slot]interfaces.ReadOnlySignedBeaconBlock{
			128: sbb,
		}},
		OptimisticModeFetcher: mockChainService,
		FinalizationFetcher:   mockChainService,
		ReplayerBuilder:       mockstategen.NewMockReplayerBuilder(mockstategen.WithMockState(st)),
	}

	t.Run("ok - filtered vals", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		var body bytes.Buffer
		pubkey := fmt.Sprintf("%#x", secretKeys[10].PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"5", pubkey})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &SyncCommitteeRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 2, len(resp.Data))
		sum := uint64(0)
		for _, scReward := range resp.Data {
			r, err := strconv.ParseUint(scReward.Reward, 10, 64)
			require.NoError(t, err)
			sum += r
		}
		assert.Equal(t, uint64(1581092), sum)
		assert.Equal(t, true, resp.ExecutionOptimistic)
		assert.Equal(t, false, resp.Finalized)
	})
	t.Run("ok - all vals", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		request := httptest.NewRequest("POST", url, nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &SyncCommitteeRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 128, len(resp.Data))
		sum := 0
		for _, scReward := range resp.Data {
			r, err := strconv.Atoi(scReward.Reward)
			require.NoError(t, err)
			sum += r
		}
		// The state's proposer at this slot is outside the sync committee, so its reward
		// is not in the sum, while the block's proposer has it deducted.
		assert.Equal(t, 83797894, sum)
	})
	t.Run("ok - validator outside sync committee is ignored", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		var body bytes.Buffer
		pubkey := fmt.Sprintf("%#x", secretKeys[10].PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"12", "999", pubkey})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &SyncCommitteeRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 2, len(resp.Data))
		sum := 0
		for _, scReward := range resp.Data {
			r, err := strconv.Atoi(scReward.Reward)
			require.NoError(t, err)
			sum += r
		}
		assert.Equal(t, 1581092, sum)
	})

	t.Run("ok - proposer reward is deducted", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		var body bytes.Buffer
		pubkey := fmt.Sprintf("%#x", secretKeys[10].PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"5", "7", pubkey})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusOK, writer.Code)
		resp := &SyncCommitteeRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 3, len(resp.Data))
		sum := 0
		for _, scReward := range resp.Data {
			r, err := strconv.Atoi(scReward.Reward)
			require.NoError(t, err)
			sum += r
		}
		assert.Equal(t, -11858172, sum)
	})
	t.Run("invalid validator index/pubkey", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		var body bytes.Buffer
		valIds, err := json.Marshal([]string{"10", "foo"})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, "foo is not a validator index or pubkey", e.Message)
	})

	t.Run("unknown validator pubkey", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		var body bytes.Buffer
		privkey, err := ml_dsa_87.RandKey()
		require.NoError(t, err)
		pubkey := fmt.Sprintf("%#x", privkey.PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"10", pubkey})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, "No validator index found for pubkey "+pubkey, e.Message)
	})
	t.Run("validator index too large", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		var body bytes.Buffer
		valIds, err := json.Marshal([]string{"10", "9999"})
		require.NoError(t, err)
		_, err = body.Write(valIds)
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, &body)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
		e := &http2.DefaultErrorJson{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), e))
		assert.Equal(t, http.StatusBadRequest, e.Code)
		assert.Equal(t, "Validator index 9999 is too large. Maximum allowed index is 1023", e.Message)
	})
	t.Run("deduplicates repeated validator IDs", func(t *testing.T) {
		balances := make([]uint64, 0, valCount)
		for range valCount {
			balances = append(balances, params.BeaconConfig().MaxEffectiveBalance)
		}
		require.NoError(t, st.SetBalances(balances))

		url := "http://only.the.slot.number.at.the.end.is.important/128"
		pubkey := fmt.Sprintf("%#x", secretKeys[5].PublicKey().Marshal())
		valIds, err := json.Marshal([]string{"5", "5", pubkey})
		require.NoError(t, err)
		request := httptest.NewRequest("POST", url, bytes.NewReader(valIds))
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		s.SyncCommitteeRewards(writer, request)
		require.Equal(t, http.StatusOK, writer.Code)
		resp := &SyncCommitteeRewardsResponse{}
		require.NoError(t, json.Unmarshal(writer.Body.Bytes(), resp))
		require.Equal(t, 1, len(resp.Data))
		assert.Equal(t, "5", resp.Data[0].ValidatorIndex)
	})
	t.Run("genesis slot returns bad request", func(t *testing.T) {
		gb := util.HydrateSignedBeaconBlockZond(util.NewBeaconBlockZond())
		gb.Block.Slot = 0
		gsbb, err := blocks.NewSignedBeaconBlock(gb)
		require.NoError(t, err)

		genesisServer := &Server{
			Blocker: &testutil.MockBlocker{SlotBlockMap: map[primitives.Slot]interfaces.ReadOnlySignedBeaconBlock{
				0: gsbb,
			}},
		}
		request := httptest.NewRequest("POST", "http://only.the.slot.number.at.the.end.is.important/0", nil)
		writer := httptest.NewRecorder()
		writer.Body = &bytes.Buffer{}

		genesisServer.SyncCommitteeRewards(writer, request)
		assert.Equal(t, http.StatusBadRequest, writer.Code)
	})
}
