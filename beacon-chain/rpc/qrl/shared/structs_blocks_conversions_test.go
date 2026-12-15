package shared_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/theQRL/qrysm/beacon-chain/rpc/qrl/shared"
	rpctesting "github.com/theQRL/qrysm/beacon-chain/rpc/qrl/shared/testing"
	"github.com/theQRL/qrysm/testing/require"
)

func TestDepositsToConsensus_NilElement(t *testing.T) {
	_, err := shared.DepositsToConsensus([]*shared.Deposit{nil})
	require.ErrorContains(t, "[0]", err)
}

// A published JSON block with a `null` deposit must be refused by the
// conversion, like every other null operation element, not panic in the handler.
func TestSignedBeaconBlockZond_ToGeneric_NullDepositElement(t *testing.T) {
	var b shared.SignedBeaconBlockZond
	require.NoError(t, json.Unmarshal([]byte(rpctesting.ZondBlock), &b))
	b.Message.Body.Deposits = []*shared.Deposit{nil}
	_, err := b.ToGeneric()
	require.ErrorContains(t, "Deposits.[0]", err)
}

func TestSignedBeaconBlockZond_ToGeneric_NullWithdrawalElement(t *testing.T) {
	var b shared.SignedBeaconBlockZond
	require.NoError(t, json.Unmarshal([]byte(rpctesting.ZondBlock), &b))
	b.Message.Body.ExecutionPayload.Withdrawals = []*shared.Withdrawal{nil}
	_, err := b.ToGeneric()
	require.ErrorContains(t, "Withdrawals[0]", err)
}

// The hash and roots of a blinded block's execution payload header have a fixed
// size. A shorter value, such as a 32-byte block hash from before the widening
// to 64 bytes, must be refused by the conversion and not reach the consensus type.
func TestSignedBlindedBeaconBlockZond_ToGeneric_HeaderHashLengths(t *testing.T) {
	blindedBlock := func(t *testing.T) *shared.SignedBlindedBeaconBlockZond {
		var b shared.SignedBlindedBeaconBlockZond
		require.NoError(t, json.Unmarshal([]byte(rpctesting.BlindedZondBlock), &b))
		return &b
	}
	hexOfLength := func(n int) string { return "0x" + strings.Repeat("ab", n) }

	t.Run("fixture converts", func(t *testing.T) {
		_, err := blindedBlock(t).ToGeneric()
		require.NoError(t, err)
	})
	t.Run("32-byte block hash", func(t *testing.T) {
		b := blindedBlock(t)
		b.Message.Body.ExecutionPayloadHeader.BlockHash = hexOfLength(32)
		_, err := b.ToGeneric()
		require.ErrorContains(t, "Body.ExecutionPayloadHeader.BlockHash", err)
	})
	t.Run("short transactions root", func(t *testing.T) {
		b := blindedBlock(t)
		b.Message.Body.ExecutionPayloadHeader.TransactionsRoot = hexOfLength(31)
		_, err := b.ToGeneric()
		require.ErrorContains(t, "Body.ExecutionPayloadHeader.TransactionsRoot", err)
	})
	t.Run("short withdrawals root", func(t *testing.T) {
		b := blindedBlock(t)
		b.Message.Body.ExecutionPayloadHeader.WithdrawalsRoot = hexOfLength(31)
		_, err := b.ToGeneric()
		require.ErrorContains(t, "Body.ExecutionPayloadHeader.WithdrawalsRoot", err)
	})
}
