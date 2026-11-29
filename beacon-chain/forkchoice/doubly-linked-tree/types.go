package doublylinkedtree

import (
	"sync"

	"github.com/theQRL/qrysm/beacon-chain/forkchoice"
	forkchoicetypes "github.com/theQRL/qrysm/beacon-chain/forkchoice/types"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/consensus-types/primitives"
)

// ForkChoice defines the overall fork choice store which includes all block nodes, validator's latest votes and balances.
type ForkChoice struct {
	sync.RWMutex
	store               *Store
	votes               []Vote                      // tracks individual validator's last vote.
	balances            []uint64                    // tracks individual validator's balances last accounted in votes.
	justifiedBalances   []uint64                    // tracks individual validator's last justified balances.
	numActiveValidators uint64                      // tracks the total number of active validators.
	balancesByRoot      forkchoice.BalancesByRooter // handler to obtain the balances of the justified checkpoint state
	lastProcessedEpoch  primitives.Epoch            // last epoch whose checkpoint realization and pruning completed
	pendingEpoch        *primitives.Epoch           // epoch transition awaiting successful realization and pruning
}

// Store defines the fork choice store which includes block nodes and the last view of checkpoint information.
type Store struct {
	justifiedCheckpoint           *forkchoicetypes.Checkpoint                          // latest justified epoch in store.
	unrealizedJustifiedCheckpoint *forkchoicetypes.Checkpoint                          // best unrealized justified checkpoint in store.
	unrealizedFinalizedCheckpoint *forkchoicetypes.Checkpoint                          // best unrealized finalized checkpoint in store.
	prevJustifiedCheckpoint       *forkchoicetypes.Checkpoint                          // previous justified checkpoint in store.
	finalizedCheckpoint           *forkchoicetypes.Checkpoint                          // latest finalized epoch in store.
	proposerBoostRoot             [fieldparams.RootLength]byte                         // latest block root that was boosted after being received in a timely manner.
	previousProposerBoostRoot     [fieldparams.RootLength]byte                         // previous block root that was boosted after being received in a timely manner.
	previousProposerBoostScore    uint64                                               // previous proposer boosted root score.
	finalizedPayloadBlockHash     [fieldparams.ExecutionBlockHashLength]byte           // cached payload hash at the finalized checkpoint. Refreshed before pruning at finalization since the node it resolves from is removed by prune.
	committeeWeight               uint64                                               // tracks the total active validator balance divided by the number of slots per Epoch.
	treeRootNode                  *Node                                                // the root node of the store tree.
	headNode                      *Node                                                // last head Node
	nodeByRoot                    map[[fieldparams.RootLength]byte]*Node               // nodes indexed by roots.
	nodeByPayload                 map[[fieldparams.ExecutionBlockHashLength]byte]*Node // nodes indexed by payload Hash
	slashedIndices                map[primitives.ValidatorIndex]bool                   // the list of equivocating validator indices
	originRoot                    [fieldparams.RootLength]byte                         // The genesis block root
	genesisTime                   uint64
	highestReceivedNode           *Node                                      // The highest slot node.
	receivedBlocksLastEpoch       [fieldparams.SlotsPerEpoch]primitives.Slot // Using `highestReceivedSlot`. The slot of blocks received in the last epoch.
	allTipsAreInvalid             bool                                       // execution invalidation left no viable branch; cleared when a viable head becomes available
}

// Node defines the individual block which includes its block parent, ancestor and how much weight accounted for it.
// This is used as an array based stateful DAG for efficient fork choice look up.
type Node struct {
	slot                     primitives.Slot                            // slot of the block converted to the node.
	root                     [fieldparams.RootLength]byte               // root of the block converted to the node.
	payloadHash              [fieldparams.ExecutionBlockHashLength]byte // payloadHash of the block converted to the node.
	parent                   *Node                                      // parent index of this node.
	children                 []*Node                                    // the list of direct children of this Node
	justifiedEpoch           primitives.Epoch                           // justifiedEpoch of this node.
	unrealizedJustifiedEpoch primitives.Epoch                           // the epoch that would be justified if the block would be advanced to the next epoch.
	unrealizedJustifiedRoot  [fieldparams.RootLength]byte               // root of the unrealized justified checkpoint observed in this node's state.
	finalizedEpoch           primitives.Epoch                           // finalizedEpoch of this node.
	unrealizedFinalizedEpoch primitives.Epoch                           // the epoch that would be finalized if the block would be advanced to the next epoch.
	unrealizedFinalizedRoot  [fieldparams.RootLength]byte               // root of the unrealized finalized checkpoint observed in this node's state.
	balance                  uint64                                     // the balance that voted for this node directly
	weight                   uint64                                     // weight of this node: the total balance including children
	bestDescendant           *Node                                      // bestDescendant node of this node.
	optimistic               bool                                       // whether the block has been fully validated or not
	timestamp                uint64                                     // The timestamp when the node was inserted.
}

// Vote defines an individual validator's vote.
type Vote struct {
	currentRoot [fieldparams.RootLength]byte // current voting root.
	nextRoot    [fieldparams.RootLength]byte // next voting root.
	nextEpoch   primitives.Epoch             // epoch of next voting period.
}
