package rewards

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/theQRL/qrysm/beacon-chain/core/altair"
	coreblocks "github.com/theQRL/qrysm/beacon-chain/core/blocks"
	"github.com/theQRL/qrysm/beacon-chain/core/epoch/precompute"
	"github.com/theQRL/qrysm/beacon-chain/core/validators"
	"github.com/theQRL/qrysm/beacon-chain/rpc/qrl/shared"
	"github.com/theQRL/qrysm/beacon-chain/state"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	bytesutil2 "github.com/theQRL/qrysm/encoding/bytesutil"
	http2 "github.com/theQRL/qrysm/network/http"
	"github.com/theQRL/qrysm/time/slots"
	"github.com/wealdtech/go-bytesutil"
)

// BlockRewards is an HTTP handler for Beacon API getBlockRewards.
func (s *Server) BlockRewards(w http.ResponseWriter, r *http.Request) {
	segments := strings.Split(r.URL.Path, "/")
	blockId := segments[len(segments)-1]

	blk, err := s.Blocker.Block(r.Context(), []byte(blockId))
	if !shared.WriteBlockFetchError(w, blk, err) {
		return
	}
	if blk.Block().Slot() == 0 {
		http2.HandleError(w, "Block rewards are not supported for the genesis block", http.StatusBadRequest)
		return
	}

	// We want to run several block processing functions that update the proposer's balance.
	// This will allow us to calculate proposer rewards for each operation (atts, slashings etc).
	// To do this, we replay the state up to the block's slot, but before processing the block.
	st, err := s.ReplayerBuilder.ReplayerForSlot(blk.Block().Slot()-1).ReplayToSlot(r.Context(), blk.Block().Slot())
	if err != nil {
		http2.HandleError(w, "Could not get state: "+err.Error(), http.StatusInternalServerError)
		return
	}

	proposerIndex := blk.Block().ProposerIndex()
	initBalance, err := st.BalanceAtIndex(proposerIndex)
	if err != nil {
		http2.HandleError(w, "Could not get proposer's balance: "+err.Error(), http.StatusInternalServerError)
		return
	}
	st, err = altair.ProcessAttestationsNoVerifySignature(r.Context(), st, blk)
	if err != nil {
		http2.HandleError(w, "Could not get attestation rewards"+err.Error(), http.StatusInternalServerError)
		return
	}
	attBalance, err := st.BalanceAtIndex(proposerIndex)
	if err != nil {
		http2.HandleError(w, "Could not get proposer's balance: "+err.Error(), http.StatusInternalServerError)
		return
	}
	st, err = coreblocks.ProcessAttesterSlashingsNoVerify(r.Context(), st, blk.Block().Body().AttesterSlashings(), validators.SlashValidator)
	if err != nil {
		http2.HandleError(w, "Could not get attester slashing rewards: "+err.Error(), http.StatusInternalServerError)
		return
	}
	attSlashingsBalance, err := st.BalanceAtIndex(proposerIndex)
	if err != nil {
		http2.HandleError(w, "Could not get proposer's balance: "+err.Error(), http.StatusInternalServerError)
		return
	}
	st, err = coreblocks.ProcessProposerSlashingsNoVerify(r.Context(), st, blk.Block().Body().ProposerSlashings(), validators.SlashValidator)
	if err != nil {
		http2.HandleError(w, "Could not get proposer slashing rewards"+err.Error(), http.StatusInternalServerError)
		return
	}
	proposerSlashingsBalance, err := st.BalanceAtIndex(proposerIndex)
	if err != nil {
		http2.HandleError(w, "Could not get proposer's balance: "+err.Error(), http.StatusInternalServerError)
		return
	}
	sa, err := blk.Block().Body().SyncAggregate()
	if err != nil {
		http2.HandleError(w, "Could not get sync aggregate: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var syncCommitteeReward uint64
	_, syncCommitteeReward, err = altair.ProcessSyncAggregateNoVerifySig(r.Context(), st, sa)
	if err != nil {
		http2.HandleError(w, "Could not get sync aggregate rewards: "+err.Error(), http.StatusInternalServerError)
		return
	}

	blkRoot, err := blk.Block().HashTreeRoot()
	if err != nil {
		http2.HandleError(w, "Could not get block root: "+err.Error(), http.StatusInternalServerError)
		return
	}
	optimistic, err := s.OptimisticModeFetcher.IsOptimisticForRoot(r.Context(), blkRoot)
	if err != nil {
		http2.HandleError(w, "Could not get optimistic mode info: "+err.Error(), http.StatusInternalServerError)
		return
	}

	response := &BlockRewardsResponse{
		Data: BlockRewards{
			ProposerIndex:     strconv.FormatUint(uint64(proposerIndex), 10),
			Total:             strconv.FormatUint(proposerSlashingsBalance-initBalance+syncCommitteeReward, 10),
			Attestations:      strconv.FormatUint(attBalance-initBalance, 10),
			SyncAggregate:     strconv.FormatUint(syncCommitteeReward, 10),
			ProposerSlashings: strconv.FormatUint(proposerSlashingsBalance-attSlashingsBalance, 10),
			AttesterSlashings: strconv.FormatUint(attSlashingsBalance-attBalance, 10),
		},
		ExecutionOptimistic: optimistic,
		Finalized:           s.FinalizationFetcher.IsFinalized(r.Context(), blkRoot),
	}
	http2.WriteJson(w, response)
}

// AttestationRewards retrieves attestation reward info for validators specified by array of public keys or validator index.
// If no array is provided, return reward info for every validator.
func (s *Server) AttestationRewards(w http.ResponseWriter, r *http.Request) {
	st, ok := s.attRewardsState(w, r)
	if !ok {
		return
	}
	bal, vals, valIndices, ok := attRewardsBalancesAndVals(w, r, st)
	if !ok {
		return
	}
	totalRewards, ok := totalAttRewards(w, st, bal, vals, valIndices)
	if !ok {
		return
	}
	idealRewards, ok := idealAttRewards(w, st, bal, vals)
	if !ok {
		return
	}

	// The state served here is replayed to the last slot of the epoch, so its
	// latest block header may carry a zero state root and hash to a root that
	// was never stored (a skipped slot, or the header of the block whose post
	// state this is). Resolve the block root through fork choice from the head
	// instead, which always yields a root that exists in the DB. (upstream #17112)
	headRoot, err := s.HeadFetcher.HeadRoot(r.Context())
	if err != nil {
		http2.HandleError(w, "Could not get head root: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ancestor, err := s.ForkchoiceFetcher.Ancestor(r.Context(), headRoot, st.Slot())
	if err != nil {
		http2.HandleError(w, "Could not get block root: "+err.Error(), http.StatusInternalServerError)
		return
	}
	blkRoot := bytesutil2.ToBytes32(ancestor)

	optimistic, err := s.OptimisticModeFetcher.IsOptimistic(r.Context())
	if err != nil {
		http2.HandleError(w, "Could not get optimistic mode info: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if optimistic {
		optimistic, err = s.OptimisticModeFetcher.IsOptimisticForRoot(r.Context(), blkRoot)
		if err != nil {
			http2.HandleError(w, "Could not get optimistic mode info: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	resp := &AttestationRewardsResponse{
		Data: AttestationRewards{
			IdealRewards: idealRewards,
			TotalRewards: totalRewards,
		},
		ExecutionOptimistic: optimistic,
		Finalized:           s.FinalizationFetcher.IsFinalized(r.Context(), blkRoot),
	}
	http2.WriteJson(w, resp)
}

// SyncCommitteeRewards retrieves rewards info for sync committee members specified by array of public keys or validator index.
// If no array is provided, return reward info for every committee member.
func (s *Server) SyncCommitteeRewards(w http.ResponseWriter, r *http.Request) {
	segments := strings.Split(r.URL.Path, "/")
	blockId := segments[len(segments)-1]

	blk, err := s.Blocker.Block(r.Context(), []byte(blockId))
	if !shared.WriteBlockFetchError(w, blk, err) {
		return
	}
	if blk.Block().Slot() == 0 {
		http2.HandleError(w, "Sync committee rewards are not supported for the genesis block", http.StatusBadRequest)
		return
	}

	st, err := s.ReplayerBuilder.ReplayerForSlot(blk.Block().Slot()-1).ReplayToSlot(r.Context(), blk.Block().Slot())
	if err != nil {
		http2.HandleError(w, "Could not get state: "+err.Error(), http.StatusInternalServerError)
		return
	}
	sa, err := blk.Block().Body().SyncAggregate()
	if err != nil {
		http2.HandleError(w, "Could not get sync aggregate: "+err.Error(), http.StatusInternalServerError)
		return
	}

	vals, valIndices, ok := syncRewardsVals(w, r, st)
	if !ok {
		return
	}

	preProcessBals := make([]uint64, len(vals))
	for i, valIdx := range valIndices {
		preProcessBals[i], err = st.BalanceAtIndex(valIdx)
		if err != nil {
			http2.HandleError(w, "Could not get validator's balance: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	_, proposerReward, err := altair.ProcessSyncAggregateNoVerifySig(r.Context(), st, sa)
	if err != nil {
		http2.HandleError(w, "Could not get sync aggregate rewards: "+err.Error(), http.StatusInternalServerError)
		return
	}

	rewards := make([]int, len(preProcessBals))
	proposerIndex := blk.Block().ProposerIndex()
	for i, valIdx := range valIndices {
		bal, err := st.BalanceAtIndex(valIdx)
		if err != nil {
			http2.HandleError(w, "Could not get validator's balance: "+err.Error(), http.StatusInternalServerError)
			return
		}
		rewards[i] = int(bal - preProcessBals[i]) // lint:ignore uintcast
		if valIdx == proposerIndex {
			rewards[i] = rewards[i] - int(proposerReward) // lint:ignore uintcast
		}
	}

	blkRoot, err := blk.Block().HashTreeRoot()
	if err != nil {
		http2.HandleError(w, "Could not get block root: "+err.Error(), http.StatusInternalServerError)
		return
	}
	optimistic, err := s.OptimisticModeFetcher.IsOptimisticForRoot(r.Context(), blkRoot)
	if err != nil {
		http2.HandleError(w, "Could not get optimistic mode info: "+err.Error(), http.StatusInternalServerError)
		return
	}

	scRewards := make([]SyncCommitteeReward, len(valIndices))
	for i, valIdx := range valIndices {
		scRewards[i] = SyncCommitteeReward{
			ValidatorIndex: strconv.FormatUint(uint64(valIdx), 10),
			Reward:         strconv.Itoa(rewards[i]),
		}
	}
	response := &SyncCommitteeRewardsResponse{
		Data:                scRewards,
		ExecutionOptimistic: optimistic,
		Finalized:           s.FinalizationFetcher.IsFinalized(r.Context(), blkRoot),
	}
	http2.WriteJson(w, response)
}

func (s *Server) attRewardsState(w http.ResponseWriter, r *http.Request) (state.BeaconState, bool) {
	segments := strings.Split(r.URL.Path, "/")
	requestedEpoch, err := strconv.ParseUint(segments[len(segments)-1], 10, 64)
	if err != nil {
		http2.HandleError(w, "Could not decode epoch: "+err.Error(), http.StatusBadRequest)
		return nil, false
	}
	currentEpoch := uint64(slots.ToEpoch(s.TimeFetcher.CurrentSlot()))
	if currentEpoch < 2 || requestedEpoch > currentEpoch-2 {
		http2.HandleError(w,
			"Attestation rewards are available after two epoch transitions to ensure all attestations have a chance of inclusion",
			http.StatusNotFound)
		return nil, false
	}
	// Defense-in-depth against overflow if the gate above is ever loosened.
	// (upstream PR #15970)
	nextEpoch, err := primitives.Epoch(requestedEpoch).SafeAdd(1)
	if err != nil {
		http2.HandleError(w, "Could not increment epoch: "+err.Error(), http.StatusNotFound)
		return nil, false
	}
	nextEpochEnd, err := slots.EpochEnd(nextEpoch)
	if err != nil {
		http2.HandleError(w, "Could not get next epoch's ending slot: "+err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	st, err := s.Stater.StateBySlot(r.Context(), nextEpochEnd)
	if err != nil {
		shared.WriteStateFetchError(w, err)
		return nil, false
	}
	return st, true
}

func attRewardsBalancesAndVals(
	w http.ResponseWriter,
	r *http.Request,
	st state.BeaconState,
) (*precompute.Balance, []*precompute.Validator, []primitives.ValidatorIndex, bool) {
	allVals, bal, err := altair.InitializePrecomputeValidators(r.Context(), st)
	if err != nil {
		http2.HandleError(w, "Could not initialize precompute validators: "+err.Error(), http.StatusBadRequest)
		return nil, nil, nil, false
	}
	allVals, bal, err = altair.ProcessEpochParticipation(r.Context(), st, bal, allVals)
	if err != nil {
		http2.HandleError(w, "Could not process epoch participation: "+err.Error(), http.StatusBadRequest)
		return nil, nil, nil, false
	}
	valIndices, allRequested, ok := requestedValIndices(w, r, st, allVals)
	if !ok {
		return nil, nil, nil, false
	}
	if _, err = precompute.ProcessJustificationAndFinalizationPreCompute(st, bal); err != nil {
		http2.HandleError(w, "Could not process justification and finalization: "+err.Error(), http.StatusInternalServerError)
		return nil, nil, nil, false
	}
	if _, allVals, err = altair.ProcessInactivityScores(r.Context(), st, allVals); err != nil {
		http2.HandleError(w, "Could not process inactivity updates: "+err.Error(), http.StatusInternalServerError)
		return nil, nil, nil, false
	}
	if allRequested {
		return bal, allVals, valIndices, true
	}
	filteredVals := make([]*precompute.Validator, len(valIndices))
	for i, valIx := range valIndices {
		filteredVals[i] = allVals[valIx]
	}
	return bal, filteredVals, valIndices, true
}

// idealAttRewards returns rewards for hypothetical, perfectly voting validators
// whose effective balances are over EJECTION_BALANCE and match balances in passed in validators.
func idealAttRewards(
	w http.ResponseWriter,
	st state.BeaconState,
	bal *precompute.Balance,
	vals []*precompute.Validator,
) ([]IdealAttestationReward, bool) {
	cfg := params.BeaconConfig()
	increment := cfg.EffectiveBalanceIncrement
	minIdealBalance := cfg.EjectionBalance/increment + 1
	maxIdealBalance := cfg.MaxEffectiveBalance / increment

	seenBalances := make(map[uint64]struct{})
	distinctBalances := make([]uint64, 0)
	for _, v := range vals {
		b := v.CurrentEpochEffectiveBalance / increment
		if b < minIdealBalance || b > maxIdealBalance {
			continue
		}
		if _, ok := seenBalances[b]; ok {
			continue
		}
		seenBalances[b] = struct{}{}
		distinctBalances = append(distinctBalances, b)
	}
	slices.Sort(distinctBalances)

	idealRewards := make([]IdealAttestationReward, 0, len(distinctBalances))
	idealVals := make([]*precompute.Validator, 0, len(distinctBalances))
	for _, b := range distinctBalances {
		effectiveBalance := b * increment
		idealVals = append(idealVals, &precompute.Validator{
			IsActivePrevEpoch:            true,
			IsSlashed:                    false,
			CurrentEpochEffectiveBalance: effectiveBalance,
			IsPrevEpochSourceAttester:    true,
			IsPrevEpochTargetAttester:    true,
			IsPrevEpochHeadAttester:      true,
		})
		idealRewards = append(idealRewards, IdealAttestationReward{
			EffectiveBalance: strconv.FormatUint(effectiveBalance, 10),
			Inactivity:       strconv.FormatUint(0, 10),
		})
	}
	deltas, err := altair.AttestationsDelta(st, bal, idealVals)
	if err != nil {
		http2.HandleError(w, "Could not get attestations delta: "+err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	for i, d := range deltas {
		idealRewards[i].Head = strconv.FormatUint(d.HeadReward, 10)
		if d.SourcePenalty > 0 {
			idealRewards[i].Source = fmt.Sprintf("-%s", strconv.FormatUint(d.SourcePenalty, 10))
		} else {
			idealRewards[i].Source = strconv.FormatUint(d.SourceReward, 10)
		}
		if d.TargetPenalty > 0 {
			idealRewards[i].Target = fmt.Sprintf("-%s", strconv.FormatUint(d.TargetPenalty, 10))
		} else {
			idealRewards[i].Target = strconv.FormatUint(d.TargetReward, 10)
		}
		if d.InactivityPenalty > 0 {
			idealRewards[i].Inactivity = fmt.Sprintf("-%s", strconv.FormatUint(d.InactivityPenalty, 10))
		} else {
			idealRewards[i].Inactivity = strconv.FormatUint(d.InactivityPenalty, 10)
		}
	}
	return idealRewards, true
}

func totalAttRewards(
	w http.ResponseWriter,
	st state.BeaconState,
	bal *precompute.Balance,
	vals []*precompute.Validator,
	valIndices []primitives.ValidatorIndex,
) ([]TotalAttestationReward, bool) {
	totalRewards := make([]TotalAttestationReward, len(valIndices))
	for i, v := range valIndices {
		totalRewards[i] = TotalAttestationReward{ValidatorIndex: strconv.FormatUint(uint64(v), 10)}
	}
	deltas, err := altair.AttestationsDelta(st, bal, vals)
	if err != nil {
		http2.HandleError(w, "Could not get attestations delta: "+err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	for i, d := range deltas {
		totalRewards[i].Head = strconv.FormatUint(d.HeadReward, 10)
		if d.SourcePenalty > 0 {
			totalRewards[i].Source = fmt.Sprintf("-%s", strconv.FormatUint(d.SourcePenalty, 10))
		} else {
			totalRewards[i].Source = strconv.FormatUint(d.SourceReward, 10)
		}
		if d.TargetPenalty > 0 {
			totalRewards[i].Target = fmt.Sprintf("-%s", strconv.FormatUint(d.TargetPenalty, 10))
		} else {
			totalRewards[i].Target = strconv.FormatUint(d.TargetReward, 10)
		}
		if d.InactivityPenalty > 0 {
			totalRewards[i].Inactivity = fmt.Sprintf("-%s", strconv.FormatUint(d.InactivityPenalty, 10))
		} else {
			totalRewards[i].Inactivity = strconv.FormatUint(d.InactivityPenalty, 10)
		}
	}
	return totalRewards, true
}

func syncRewardsVals(
	w http.ResponseWriter,
	r *http.Request,
	st state.BeaconState,
) ([]*precompute.Validator, []primitives.ValidatorIndex, bool) {
	allVals, _, err := altair.InitializePrecomputeValidators(r.Context(), st)
	if err != nil {
		http2.HandleError(w, "Could not initialize precompute validators: "+err.Error(), http.StatusBadRequest)
		return nil, nil, false
	}
	valIndices, _, ok := requestedValIndices(w, r, st, allVals)
	if !ok {
		return nil, nil, false
	}

	sc, err := st.CurrentSyncCommittee()
	if err != nil {
		http2.HandleError(w, "Could not get current sync committee: "+err.Error(), http.StatusBadRequest)
		return nil, nil, false
	}
	allScIndices := make([]primitives.ValidatorIndex, len(sc.Pubkeys))
	for i, pk := range sc.Pubkeys {
		valIdx, ok := st.ValidatorIndexByPubkey(bytesutil2.ToBytes2592(pk))
		if !ok {
			http2.HandleError(w, fmt.Sprintf("No validator index found for pubkey %#x", pk), http.StatusBadRequest)
			return nil, nil, false
		}
		allScIndices[i] = valIdx
	}

	scIndices := make([]primitives.ValidatorIndex, 0, len(allScIndices))
	scVals := make([]*precompute.Validator, 0, len(allScIndices))
	for _, valIdx := range valIndices {
		if slices.Contains(allScIndices, valIdx) {
			scVals = append(scVals, allVals[valIdx])
			scIndices = append(scIndices, valIdx)
		}
	}

	return scVals, scIndices, true
}

func requestedValIndices(w http.ResponseWriter, r *http.Request, st state.BeaconState, allVals []*precompute.Validator) ([]primitives.ValidatorIndex, bool, bool) {
	var rawValIds []string
	if r.Body != http.NoBody {
		if err := json.NewDecoder(r.Body).Decode(&rawValIds); err != nil {
			http2.HandleError(w, "Could not decode validators: "+err.Error(), http.StatusBadRequest)
			return nil, false, false
		}
	}
	if len(rawValIds) == 0 {
		valIndices := make([]primitives.ValidatorIndex, len(allVals))
		for i := range allVals {
			valIndices[i] = primitives.ValidatorIndex(i)
		}
		return valIndices, true, true
	}

	valIndices := make([]primitives.ValidatorIndex, 0, len(rawValIds))
	seen := make(map[primitives.ValidatorIndex]struct{}, len(rawValIds))
	for _, v := range rawValIds {
		var valIdx primitives.ValidatorIndex
		index, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			pubkey, err := bytesutil.FromHexString(v)
			if err != nil || len(pubkey) != field_params.MLDSA87PubkeyLength {
				http2.HandleError(w, fmt.Sprintf("%s is not a validator index or pubkey", v), http.StatusBadRequest)
				return nil, false, false
			}
			var ok bool
			valIdx, ok = st.ValidatorIndexByPubkey(bytesutil2.ToBytes2592(pubkey))
			if !ok {
				http2.HandleError(w, fmt.Sprintf("No validator index found for pubkey %#x", pubkey), http.StatusBadRequest)
				return nil, false, false
			}
		} else {
			if index >= uint64(st.NumValidators()) {
				http2.HandleError(w, fmt.Sprintf("Validator index %d is too large. Maximum allowed index is %d", index, st.NumValidators()-1), http.StatusBadRequest)
				return nil, false, false
			}
			valIdx = primitives.ValidatorIndex(index)
		}
		if _, dup := seen[valIdx]; dup {
			continue
		}
		seen[valIdx] = struct{}{}
		valIndices = append(valIndices, valIdx)
	}

	return valIndices, false, true
}
