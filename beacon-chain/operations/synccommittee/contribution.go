package synccommittee

import (
	"bytes"
	"slices"
	"strconv"

	"github.com/pkg/errors"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/container/queue"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
)

// To give two slots tolerance for objects that arrive earlier.
// This account for previous slot, current slot, two future slots.
const syncCommitteeMaxQueueSize = 4

// maxSyncCommitteeContributionsPerSlot bounds the number of distinct
// contributions retained for a single slot.
const maxSyncCommitteeContributionsPerSlot = 512

// SaveSyncCommitteeContribution saves a sync committee contribution in to a priority queue.
// The priority queue is capped at syncCommitteeMaxQueueSize contributions.
func (s *Store) SaveSyncCommitteeContribution(cont *qrysmpb.SyncCommitteeContribution) error {
	if cont == nil {
		return errNilContribution
	}

	s.contributionLock.Lock()
	defer s.contributionLock.Unlock()

	item, err := s.contributionCache.PopByKey(syncCommitteeKey(cont.Slot))
	if err != nil {
		return err
	}

	copied := qrysmpb.CopySyncCommitteeContribution(cont)

	// Contributions exist in the queue. Append instead of insert new.
	if item != nil {
		contributions, ok := item.Value.([]*qrysmpb.SyncCommitteeContribution)
		if !ok {
			return errors.New("not typed []qrysmpb.SyncCommitteeContribution")
		}

		// Deduplicate exact (subcommittee, block root, aggregation bits) entries
		// and bound per-slot capacity.
		for _, existing := range contributions {
			if existing.SubcommitteeIndex == copied.SubcommitteeIndex &&
				bytes.Equal(existing.BlockRoot, copied.BlockRoot) &&
				bytes.Equal(existing.AggregationBits, copied.AggregationBits) {
				return s.contributionCache.Push(&queue.Item{
					Key:      syncCommitteeKey(cont.Slot),
					Value:    contributions,
					Priority: int64(cont.Slot),
				})
			}
		}
		if len(contributions) < maxSyncCommitteeContributionsPerSlot {
			contributions = append(contributions, copied)
			savedSyncCommitteeContributionTotal.Inc()
		}
		return s.contributionCache.Push(&queue.Item{
			Key:      syncCommitteeKey(cont.Slot),
			Value:    contributions,
			Priority: int64(cont.Slot),
		})
	}

	// Contribution does not exist. Insert new.
	if err := s.contributionCache.Push(&queue.Item{
		Key:      syncCommitteeKey(cont.Slot),
		Value:    []*qrysmpb.SyncCommitteeContribution{copied},
		Priority: int64(cont.Slot),
	}); err != nil {
		return err
	}
	savedSyncCommitteeContributionTotal.Inc()

	// Trim contributions in queue down to syncCommitteeMaxQueueSize.
	if s.contributionCache.Len() > syncCommitteeMaxQueueSize {
		if _, err := s.contributionCache.Pop(); err != nil {
			return err
		}
	}

	return nil
}

// SyncCommitteeContributions returns sync committee contributions by slot from the priority queue.
// Upon retrieval, the contribution is removed from the queue.
func (s *Store) SyncCommitteeContributions(slot primitives.Slot) ([]*qrysmpb.SyncCommitteeContribution, error) {
	s.contributionLock.RLock()
	defer s.contributionLock.RUnlock()

	item := s.contributionCache.RetrieveByKey(syncCommitteeKey(slot))
	if item == nil {
		return []*qrysmpb.SyncCommitteeContribution{}, nil
	}

	contributions, ok := item.Value.([]*qrysmpb.SyncCommitteeContribution)
	if !ok {
		return nil, errors.New("not typed []qrysmpb.SyncCommitteeContribution")
	}

	return slices.Clone(contributions), nil
}

func syncCommitteeKey(slot primitives.Slot) string {
	return strconv.FormatUint(uint64(slot), 10)
}
