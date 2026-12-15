package beacon_api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/theQRL/go-qrl/common/hexutil"
	"github.com/theQRL/qrysm/beacon-chain/rpc/qrl/validator"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/validator/client/beacon-api/mock"
)

func TestDutyDependentRootsProvider_GetDutyDependentRoots(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx := context.Background()
	epoch := primitives.Epoch(3)
	probeValidatorIndices, err := json.Marshal([]string{"0"})
	require.NoError(t, err)

	previousRoot := []byte{1, 2, 3}
	currentRoot := []byte{4, 5, 6}
	jsonRestHandler := mock.NewMockjsonRestHandler(ctrl)
	jsonRestHandler.EXPECT().PostRestJson(
		ctx,
		fmt.Sprintf("/qrl/v1/validator/duties/attester/%d", epoch),
		nil,
		bytes.NewBuffer(probeValidatorIndices),
		&validator.GetAttesterDutiesResponse{},
	).Return(
		nil,
		nil,
	).SetArg(
		4,
		validator.GetAttesterDutiesResponse{DependentRoot: hexutil.Encode(previousRoot)},
	).Times(1)
	jsonRestHandler.EXPECT().GetRestJsonResponse(
		ctx,
		fmt.Sprintf("/qrl/v1/validator/duties/proposer/%d", epoch),
		&validator.GetProposerDutiesResponse{},
	).Return(
		nil,
		nil,
	).SetArg(
		2,
		validator.GetProposerDutiesResponse{DependentRoot: hexutil.Encode(currentRoot)},
	).Times(1)

	provider := &DutyDependentRootsProvider{jsonRestHandler: jsonRestHandler}
	gotPreviousRoot, gotCurrentRoot, err := provider.GetDutyDependentRoots(ctx, epoch)
	require.NoError(t, err)
	assert.DeepEqual(t, previousRoot, gotPreviousRoot)
	assert.DeepEqual(t, currentRoot, gotCurrentRoot)
}

func TestDutyDependentRootsProvider_GetDutyDependentRoots_HTTPRoundTrip(t *testing.T) {
	ctx := context.Background()
	epoch := primitives.Epoch(2)
	wantPrevRoot := bytes.Repeat([]byte{0xaa}, 32)
	wantCurrRoot := bytes.Repeat([]byte{0xbb}, 32)

	mux := http.NewServeMux()
	mux.HandleFunc(fmt.Sprintf("/qrl/v1/validator/duties/attester/%d", epoch), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var indices []string
		if err := json.NewDecoder(r.Body).Decode(&indices); err != nil {
			http.Error(w, "Could not decode request body", http.StatusBadRequest)
			return
		}
		// Match beacon-chain/rpc/qrl/validator/handlers.go GetAttesterDuties validation.
		if len(indices) == 0 {
			http.Error(w, "No data submitted", http.StatusBadRequest)
			return
		}
		for _, ix := range indices {
			if _, err := strconv.ParseUint(ix, 10, 64); err != nil {
				http.Error(w, "Invalid validator index", http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(&validator.GetAttesterDutiesResponse{
			DependentRoot: hexutil.Encode(wantPrevRoot),
			Data:          []*validator.AttesterDuty{},
		}))
	})
	mux.HandleFunc(fmt.Sprintf("/qrl/v1/validator/duties/proposer/%d", epoch), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(&validator.GetProposerDutiesResponse{
			DependentRoot: hexutil.Encode(wantCurrRoot),
			Data:          []*validator.ProposerDuty{},
		}))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	provider := NewDutyDependentRootsProvider(srv.URL, time.Second)
	gotPrevRoot, gotCurrRoot, err := provider.GetDutyDependentRoots(ctx, epoch)
	require.NoError(t, err)
	assert.DeepEqual(t, wantPrevRoot, gotPrevRoot)
	assert.DeepEqual(t, wantCurrRoot, gotCurrRoot)
}
