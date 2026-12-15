package synccommittee

import (
	"sync"
	"testing"

	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/require"
)

func TestSyncCommitteeContributionCache_Nil(t *testing.T) {
	store := NewStore()
	require.Equal(t, errNilContribution, store.SaveSyncCommitteeContribution(nil))
}

func TestSyncCommitteeContributionCache_RoundTrip(t *testing.T) {
	store := NewStore()

	conts := []*qrysmpb.SyncCommitteeContribution{
		{Slot: 1, SubcommitteeIndex: 0, Signatures: [][]byte{{'a'}}},
		{Slot: 1, SubcommitteeIndex: 1, Signatures: [][]byte{{'b'}}},
		{Slot: 2, SubcommitteeIndex: 0, Signatures: [][]byte{{'c'}}},
		{Slot: 2, SubcommitteeIndex: 1, Signatures: [][]byte{{'d'}}},
		{Slot: 3, SubcommitteeIndex: 0, Signatures: [][]byte{{'e'}}},
		{Slot: 3, SubcommitteeIndex: 1, Signatures: [][]byte{{'f'}}},
		{Slot: 4, SubcommitteeIndex: 0, Signatures: [][]byte{{'g'}}},
		{Slot: 4, SubcommitteeIndex: 1, Signatures: [][]byte{{'h'}}},
		{Slot: 5, SubcommitteeIndex: 0, Signatures: [][]byte{{'i'}}},
		{Slot: 5, SubcommitteeIndex: 1, Signatures: [][]byte{{'j'}}},
		{Slot: 6, SubcommitteeIndex: 0, Signatures: [][]byte{{'k'}}},
		{Slot: 6, SubcommitteeIndex: 1, Signatures: [][]byte{{'l'}}},
	}

	for _, sig := range conts {
		require.NoError(t, store.SaveSyncCommitteeContribution(sig))
	}

	conts, err := store.SyncCommitteeContributions(1)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{}, conts)

	conts, err = store.SyncCommitteeContributions(2)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{}, conts)

	conts, err = store.SyncCommitteeContributions(3)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 3, SubcommitteeIndex: 0, Signatures: [][]byte{{'e'}}},
		{Slot: 3, SubcommitteeIndex: 1, Signatures: [][]byte{{'f'}}},
	}, conts)

	conts, err = store.SyncCommitteeContributions(4)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 4, SubcommitteeIndex: 0, Signatures: [][]byte{{'g'}}},
		{Slot: 4, SubcommitteeIndex: 1, Signatures: [][]byte{{'h'}}},
	}, conts)

	conts, err = store.SyncCommitteeContributions(5)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 5, SubcommitteeIndex: 0, Signatures: [][]byte{{'i'}}},
		{Slot: 5, SubcommitteeIndex: 1, Signatures: [][]byte{{'j'}}},
	}, conts)

	conts, err = store.SyncCommitteeContributions(6)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 6, SubcommitteeIndex: 0, Signatures: [][]byte{{'k'}}},
		{Slot: 6, SubcommitteeIndex: 1, Signatures: [][]byte{{'l'}}},
	}, conts)

	// All the contributions should persist after get.
	conts, err = store.SyncCommitteeContributions(1)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{}, conts)
	conts, err = store.SyncCommitteeContributions(2)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{}, conts)

	conts, err = store.SyncCommitteeContributions(3)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 3, SubcommitteeIndex: 0, Signatures: [][]byte{{'e'}}},
		{Slot: 3, SubcommitteeIndex: 1, Signatures: [][]byte{{'f'}}},
	}, conts)

	conts, err = store.SyncCommitteeContributions(4)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 4, SubcommitteeIndex: 0, Signatures: [][]byte{{'g'}}},
		{Slot: 4, SubcommitteeIndex: 1, Signatures: [][]byte{{'h'}}},
	}, conts)

	conts, err = store.SyncCommitteeContributions(5)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 5, SubcommitteeIndex: 0, Signatures: [][]byte{{'i'}}},
		{Slot: 5, SubcommitteeIndex: 1, Signatures: [][]byte{{'j'}}},
	}, conts)

	conts, err = store.SyncCommitteeContributions(6)
	require.NoError(t, err)
	require.DeepSSZEqual(t, []*qrysmpb.SyncCommitteeContribution{
		{Slot: 6, SubcommitteeIndex: 0, Signatures: [][]byte{{'k'}}},
		{Slot: 6, SubcommitteeIndex: 1, Signatures: [][]byte{{'l'}}},
	}, conts)
}

func TestSyncCommitteeContributionCache_DedupCapAndConcurrency(t *testing.T) {
	store := NewStore()

	// Exact duplicates for the same slot, subcommittee, block root, and bits are collapsed.
	dup := &qrysmpb.SyncCommitteeContribution{
		Slot:              10,
		SubcommitteeIndex: 0,
		BlockRoot:         []byte{1, 2, 3},
		AggregationBits:   []byte{0x01},
		Signatures:        [][]byte{{'a'}},
	}
	require.NoError(t, store.SaveSyncCommitteeContribution(dup))
	require.NoError(t, store.SaveSyncCommitteeContribution(dup))
	got, err := store.SyncCommitteeContributions(10)
	require.NoError(t, err)
	require.Equal(t, 1, len(got))

	// Per-slot contribution count is bounded by maxSyncCommitteeContributionsPerSlot.
	for i := range maxSyncCommitteeContributionsPerSlot + 20 {
		bits := make([]byte, 16)
		bits[0] = byte(i)
		bits[1] = byte(i >> 8)
		require.NoError(t, store.SaveSyncCommitteeContribution(&qrysmpb.SyncCommitteeContribution{
			Slot:              11,
			SubcommitteeIndex: 0,
			BlockRoot:         []byte{9},
			AggregationBits:   bits,
			Signatures:        [][]byte{{'s'}},
		}))
	}
	got, err = store.SyncCommitteeContributions(11)
	require.NoError(t, err)
	require.Equal(t, maxSyncCommitteeContributionsPerSlot, len(got))

	// Concurrent reads and writes must not race on the returned slices.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 50 {
			bits := []byte{byte(i + 1), 0xff}
			_ = store.SaveSyncCommitteeContribution(&qrysmpb.SyncCommitteeContribution{
				Slot:              12,
				SubcommitteeIndex: 0,
				BlockRoot:         []byte{7},
				AggregationBits:   bits,
				Signatures:        [][]byte{{'x'}},
			})
			msg := &qrysmpb.SyncCommitteeMessage{
				Slot:      12,
				BlockRoot: []byte{7},
				Signature: []byte{'m'},
			}
			if i%2 == 1 {
				msg.ValidatorIndex = 1
			}
			_ = store.SaveSyncCommitteeMessage(msg)
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			cs, err := store.SyncCommitteeContributions(12)
			if err == nil {
				for _, c := range cs {
					_ = c.Slot
				}
			}
			ms, err := store.SyncCommitteeMessages(12)
			if err == nil {
				for _, m := range ms {
					_ = m.ValidatorIndex
				}
			}
		}
	}()
	wg.Wait()
}
