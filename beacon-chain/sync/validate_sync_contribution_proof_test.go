package sync

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/golang/snappy"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/theQRL/go-bitfield"
	mockChain "github.com/theQRL/qrysm/beacon-chain/blockchain/testing"
	"github.com/theQRL/qrysm/beacon-chain/core/altair"
	"github.com/theQRL/qrysm/beacon-chain/core/feed"
	opfeed "github.com/theQRL/qrysm/beacon-chain/core/feed/operation"
	"github.com/theQRL/qrysm/beacon-chain/core/signing"
	"github.com/theQRL/qrysm/beacon-chain/core/transition"
	"github.com/theQRL/qrysm/beacon-chain/db"
	testingdb "github.com/theQRL/qrysm/beacon-chain/db/testing"
	doublylinkedtree "github.com/theQRL/qrysm/beacon-chain/forkchoice/doubly-linked-tree"
	"github.com/theQRL/qrysm/beacon-chain/p2p"
	"github.com/theQRL/qrysm/beacon-chain/p2p/encoder"
	mockp2p "github.com/theQRL/qrysm/beacon-chain/p2p/testing"
	p2ptypes "github.com/theQRL/qrysm/beacon-chain/p2p/types"
	"github.com/theQRL/qrysm/beacon-chain/startup"
	"github.com/theQRL/qrysm/beacon-chain/state"
	"github.com/theQRL/qrysm/beacon-chain/state/stategen"
	mockSync "github.com/theQRL/qrysm/beacon-chain/sync/initial-sync/testing"
	field_params "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	"github.com/theQRL/qrysm/crypto/ml_dsa_87"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
	"github.com/theQRL/qrysm/time/slots"
)

func TestRejectInvalidSelectionProof_Cancellation(t *testing.T) {
	key, err := ml_dsa_87.RandKey()
	require.NoError(t, err)
	domain, err := signing.ComputeDomain(params.BeaconConfig().DomainSyncCommitteeSelectionProof, nil, nil)
	require.NoError(t, err)
	m := &qrysmpb.SignedContributionAndProof{Message: &qrysmpb.ContributionAndProof{
		Contribution:   &qrysmpb.SyncCommitteeContribution{},
		SelectionProof: make([]byte, field_params.MLDSA87SignatureLength),
	}}
	for _, mode := range []string{"invalid proof", "caller canceled", "deadline", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			svc := newSignatureVerifierService(t)
			svc.cfg = &config{chain: &mockChain.ChainService{
				PublicKey:                bytesutil.ToBytes2592(key.PublicKey().Marshal()),
				SyncSelectionProofDomain: domain,
			}}
			startSignatureTestWorkers(t, svc, 1, (*ml_dsa_87.SignatureBatch).VerifySequential)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch mode {
			case "caller canceled":
				cancel()
			case "deadline":
				var cancelDeadline context.CancelFunc
				ctx, cancelDeadline = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancelDeadline()
			case "shutdown":
				svc.cancel()
			}
			result, err := svc.rejectInvalidSelectionProof(m)(ctx)
			require.NotNil(t, err)
			if mode == "invalid proof" {
				require.Equal(t, pubsub.ValidationReject, result)
			} else {
				require.Equal(t, pubsub.ValidationIgnore, result, "local cancellation must not penalize the peer")
			}
		})
	}
}

func TestSyncSelection_SignatureRetriesCannotChangeEligibility(t *testing.T) {
	key, err := ml_dsa_87.SecretKeyFromSeed(bytes.Repeat([]byte{42}, field_params.MLDSA87SeedLength))
	require.NoError(t, err)
	cfg := params.BeaconConfig()
	domain, err := signing.ComputeDomain(cfg.DomainSyncCommitteeSelectionProof, nil, nil)
	require.NoError(t, err)
	syncDomain, err := signing.ComputeDomain(cfg.DomainSyncCommittee, nil, nil)
	require.NoError(t, err)
	contributionDomain, err := signing.ComputeDomain(cfg.DomainContributionAndProof, nil, nil)
	require.NoError(t, err)
	chain := &mockChain.ChainService{
		PublicKey:                   bytesutil.ToBytes2592(key.PublicKey().Marshal()),
		SyncCommitteeIndices:        []primitives.CommitteeIndex{0},
		SyncCommitteePubkeys:        [][]byte{key.PublicKey().Marshal()},
		SyncSelectionProofDomain:    domain,
		SyncCommitteeDomain:         syncDomain,
		SyncContributionProofDomain: contributionDomain,
		AggregatorSelectionSeed:     [32]byte{42},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &Service{
		ctx: ctx, cancel: cancel,
		signatureChan: make(chan *signatureVerifier, verifierLimit),
		cfg:           &config{chain: chain},
	}
	go svc.verifierRoutine()

	for _, selected := range []bool{false, true} {
		data := &qrysmpb.SyncAggregatorSelectionData{}
		for ; data.Slot < 256; data.Slot++ {
			eligible, err := altair.IsSyncCommitteeAggregator(chain.AggregatorSelectionSeed[:], data.Slot, 0, 0)
			require.NoError(t, err)
			if eligible == selected {
				break
			}
		}
		require.NotEqual(t, primitives.Slot(256), data.Slot, "expected both selected and unselected slots")
		root, err := signing.ComputeSigningRoot(data, domain)
		require.NoError(t, err)
		bits := bitfield.NewBitvector128()
		bits.SetBitAt(0, true)
		m := &qrysmpb.SignedContributionAndProof{Message: &qrysmpb.ContributionAndProof{
			AggregatorIndex: 0,
			Contribution: &qrysmpb.SyncCommitteeContribution{
				Slot: data.Slot, BlockRoot: make([]byte, 32), AggregationBits: bits,
			},
		}}
		var previous []byte
		for range 32 {
			proof, err := key.Sign(root[:])
			require.NoError(t, err)
			require.Equal(t, true, proof.Verify(key.PublicKey(), root[:]))
			require.DeepNotEqual(t, previous, proof.Marshal())
			previous = proof.Marshal()
			m.Message.SelectionProof = proof.Marshal()
			result, err := svc.rejectInvalidAggregator(m)(ctx)
			require.NoError(t, err)
			if selected {
				require.Equal(t, pubsub.ValidationAccept, result)
			} else {
				require.Equal(t, pubsub.ValidationReject, result)
			}
		}
		if !selected {
			continue
		}
		blockRoot := p2ptypes.SSZBytes(m.Message.Contribution.BlockRoot)
		messageRoot, err := signing.ComputeSigningRoot(&blockRoot, syncDomain)
		require.NoError(t, err)
		messageSig, err := key.Sign(messageRoot[:])
		require.NoError(t, err)
		m.Message.Contribution.Signatures = [][]byte{messageSig.Marshal()}
		contributionRoot, err := signing.ComputeSigningRoot(m.Message, contributionDomain)
		require.NoError(t, err)
		contributionSig, err := key.Sign(contributionRoot[:])
		require.NoError(t, err)
		m.Signature = contributionSig.Marshal()

		result, err := validationPipeline(ctx,
			rejectIncorrectSubcommitteeIndex(m), rejectEmptyContribution(m),
			svc.rejectInvalidAggregator(m), svc.rejectInvalidIndexInSubCommittee(m),
			svc.rejectInvalidSelectionProof(m), svc.rejectInvalidContributionSignature(m),
			svc.rejectInvalidSyncAggregateSignature(m),
		)
		require.NoError(t, err)
		require.Equal(t, pubsub.ValidationAccept, result)

		// A selected member still needs a selection signature for this exact duty.
		data.Slot++
		wrongRoot, err := signing.ComputeSigningRoot(data, domain)
		require.NoError(t, err)
		wrongProof, err := key.Sign(wrongRoot[:])
		require.NoError(t, err)
		m.Message.SelectionProof = wrongProof.Marshal()
		result, err = svc.rejectInvalidSelectionProof(m)(ctx)
		require.Equal(t, pubsub.ValidationReject, result)
		require.NotNil(t, err)
	}
}

func TestRejectInvalidAggregator_OldHead(t *testing.T) {
	cfg := params.BeaconConfig()
	seed := [32]byte{42}
	epochStart := cfg.SlotsPerEpoch * 10
	// Slots of epoch 10 for which validator 0 is, and is not, an aggregator.
	slotFor := func(selected bool) primitives.Slot {
		for slot := epochStart; slot < epochStart+cfg.SlotsPerEpoch; slot++ {
			isAggregator, err := altair.IsSyncCommitteeAggregator(seed[:], slot, 0, 0)
			require.NoError(t, err)
			if isAggregator == selected {
				return slot
			}
		}
		t.Fatal("no such slot in the epoch")
		return 0
	}

	tests := []struct {
		name     string
		selected bool
		headSlot primitives.Slot
		want     pubsub.ValidationResult
	}{
		{name: "not an aggregator, head in the same epoch", headSlot: epochStart, want: pubsub.ValidationReject},
		{name: "not an aggregator, head one epoch behind", headSlot: epochStart - cfg.SlotsPerEpoch, want: pubsub.ValidationReject},
		{name: "not an aggregator, head two epochs behind", headSlot: epochStart - cfg.SlotsPerEpoch - 1, want: pubsub.ValidationIgnore},
		{name: "aggregator, head in the same epoch", selected: true, headSlot: epochStart, want: pubsub.ValidationAccept},
		{name: "aggregator, head one epoch behind", selected: true, headSlot: epochStart - cfg.SlotsPerEpoch, want: pubsub.ValidationAccept},
		{name: "aggregator, head two epochs behind", selected: true, headSlot: epochStart - cfg.SlotsPerEpoch - 1, want: pubsub.ValidationIgnore},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := util.NewBeaconStateZond()
			require.NoError(t, err)
			require.NoError(t, st.SetSlot(tt.headSlot))
			svc := &Service{cfg: &config{chain: &mockChain.ChainService{State: st, AggregatorSelectionSeed: seed}}}
			m := &qrysmpb.SignedContributionAndProof{Message: &qrysmpb.ContributionAndProof{
				Contribution: &qrysmpb.SyncCommitteeContribution{Slot: slotFor(tt.selected)},
			}}
			result, _ := svc.rejectInvalidAggregator(m)(context.Background())
			require.Equal(t, tt.want, result)
		})
	}
}

// TODO(now.youtrack.cloud/issue/TQ-14)
func TestService_ValidateSyncContributionAndProof(t *testing.T) {
	database := testingdb.SetupDB(t)
	headRoot, keys := fillUpBlocksAndState(context.Background(), t, database)
	defaultTopic := fmt.Sprintf(p2p.SyncContributionAndProofSubnetTopicFormat, []byte{0xAB, 0x00, 0xCC, 0x9E}) + "/" + encoder.ProtocolSuffixSSZSnappy
	chainService := &mockChain.ChainService{
		Genesis:        time.Now(),
		ValidatorsRoot: [32]byte{'A'},
	}
	var emptySig [field_params.MLDSA87SignatureLength]byte
	type args struct {
		pid   peer.ID
		msg   *qrysmpb.SignedContributionAndProof
		topic string
	}
	tests := []struct {
		name     string
		svcopts  []Option
		setupSvc func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock)
		clock    *startup.Clock
		args     args
		want     pubsub.ValidationResult
	}{
		{
			name: "Is syncing",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: true}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				msg.Message.Contribution.BlockRoot = headRoot[:]
				s.cfg.beaconDB = database
				s.initCaches()
				return s, startup.NewClock(time.Now(), [32]byte{})
			},
			args: args{
				pid:   "random",
				topic: "junk",
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationIgnore,
		},
		{
			name: "Bad Topic",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				msg.Message.Contribution.BlockRoot = headRoot[:]
				s.cfg.beaconDB = database
				s.initCaches()
				return s, startup.NewClock(time.Now(), [32]byte{})
			},
			args: args{
				pid:   "random",
				topic: "junk",
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Future Slot Message",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				s.initCaches()
				return s, startup.NewClock(time.Now(), [32]byte{})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              30,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationIgnore,
		},
		{
			name: "Already Seen Message",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				s.initCaches()
				s.cfg.chain = &mockChain.ChainService{}
				msg.Message.Contribution.BlockRoot = headRoot[:]
				msg.Message.Contribution.AggregationBits.SetBitAt(1, true)

				s.setSyncContributionIndexSlotSeen(1, 1, 0)
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 0,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationIgnore,
		},
		{
			name: "Invalid Subcommittee Index",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				s.initCaches()
				s.cfg.chain = &mockChain.ChainService{}
				msg.Message.Contribution.BlockRoot = headRoot[:]
				msg.Message.Contribution.AggregationBits.SetBitAt(1, true)
				msg.Message.Contribution.SubcommitteeIndex = 20

				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Invalid Selection Proof",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				s.initCaches()
				s.cfg.chain = &mockChain.ChainService{}
				msg.Message.Contribution.BlockRoot = headRoot[:]
				incorrectProof := [field_params.MLDSA87SignatureLength]byte{0xBB}
				msg.Message.SelectionProof = incorrectProof[:]
				msg.Message.Contribution.AggregationBits.SetBitAt(1, true)

				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Invalid Aggregator",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				s.initCaches()
				s.cfg.chain = &mockChain.ChainService{}
				msg.Message.Contribution.BlockRoot = headRoot[:]
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if !isAggregator {
							msg.Message.AggregatorIndex = idx
							break
						}
					}
				}
				msg.Message.Contribution.AggregationBits.SetBitAt(1, true)
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Failed Selection Proof Verification ",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				msg.Message.Contribution.BlockRoot = headRoot[:]
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if isAggregator {
							msg.Message.AggregatorIndex = idx
							break
						}
					}
				}
				subCommitteeSize := params.BeaconConfig().SyncCommitteeSize / params.BeaconConfig().SyncCommitteeSubnetCount
				s.cfg.chain = &mockChain.ChainService{
					SyncCommitteeIndices: []primitives.CommitteeIndex{primitives.CommitteeIndex(msg.Message.Contribution.SubcommitteeIndex * subCommitteeSize)},
				}
				msg.Message.Contribution.AggregationBits.SetBitAt(1, true)

				s.initCaches()
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Invalid Proof Signature",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				s.cfg.chain = chainService
				msg.Message.Contribution.BlockRoot = headRoot[:]
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				var pubkey []byte
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						rt, err := syncSelectionProofSigningRoot(hState, slots.PrevSlot(hState.Slot()), primitives.CommitteeIndex(i))
						assert.NoError(t, err)
						sig, err := keys[idx].Sign(rt[:])
						require.NoError(t, err)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if isAggregator {
							infiniteSig := [field_params.MLDSA87SignatureLength]byte{0xC0}
							pubkey = keys[idx].PublicKey().Marshal()
							msg.Message.AggregatorIndex = idx
							msg.Message.SelectionProof = sig.Marshal()
							msg.Message.Contribution.Slot = slots.PrevSlot(hState.Slot())
							msg.Message.Contribution.SubcommitteeIndex = i
							msg.Message.Contribution.Signatures = [][]byte{infiniteSig[:]}
							msg.Message.Contribution.BlockRoot = headRoot[:]
							msg.Message.Contribution.AggregationBits = bitfield.NewBitvector128()
							msg.Message.Contribution.AggregationBits.SetBitAt(1, true)
							msg.Signature = infiniteSig[:]
							break
						}
					}
				}
				d, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainSyncCommitteeSelectionProof, hState.GenesisValidatorsRoot())
				require.NoError(t, err)
				subCommitteeSize := params.BeaconConfig().SyncCommitteeSize / params.BeaconConfig().SyncCommitteeSubnetCount
				s.cfg.chain = &mockChain.ChainService{
					SyncCommitteeIndices:     []primitives.CommitteeIndex{primitives.CommitteeIndex(msg.Message.Contribution.SubcommitteeIndex * subCommitteeSize)},
					PublicKey:                bytesutil.ToBytes2592(pubkey),
					SyncSelectionProofDomain: d,
				}

				s.initCaches()
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Invalid Sync Aggregate",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				s.cfg.beaconDB = database
				msg.Message.Contribution.BlockRoot = headRoot[:]
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						rt, err := syncSelectionProofSigningRoot(hState, slots.PrevSlot(hState.Slot()), primitives.CommitteeIndex(i))
						assert.NoError(t, err)
						sig, err := keys[idx].Sign(rt[:])
						require.NoError(t, err)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if isAggregator {
							infiniteSig := [4627]byte{0xC0}
							junkRoot := [32]byte{'A'}
							badSig, err := keys[idx].Sign(junkRoot[:])
							require.NoError(t, err)
							msg.Message.AggregatorIndex = idx
							msg.Message.SelectionProof = sig.Marshal()
							msg.Message.Contribution.Slot = slots.PrevSlot(hState.Slot())
							msg.Message.Contribution.SubcommitteeIndex = i
							msg.Message.Contribution.Signatures = [][]byte{badSig.Marshal()}
							msg.Message.Contribution.BlockRoot = headRoot[:]
							msg.Message.Contribution.AggregationBits = bitfield.NewBitvector128()
							msg.Message.Contribution.AggregationBits.SetBitAt(1, true)
							msg.Signature = infiniteSig[:]

							d, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainContributionAndProof, hState.GenesisValidatorsRoot())
							assert.NoError(t, err)
							sigRoot, err := signing.ComputeSigningRoot(msg.Message, d)
							assert.NoError(t, err)
							contrSig, err := keys[idx].Sign(sigRoot[:])
							require.NoError(t, err)

							msg.Signature = contrSig.Marshal()
							break
						}
					}
				}
				s.cfg.chain = &mockChain.ChainService{
					SyncCommitteeIndices: []primitives.CommitteeIndex{1},
				}

				s.initCaches()
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Invalid Signed Sync Contribution And Proof - Zero Bits Set",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				msg.Message.Contribution.BlockRoot = headRoot[:]
				s.cfg.beaconDB = database
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				cd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainContributionAndProof, hState.GenesisValidatorsRoot())
				assert.NoError(t, err)
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						rt, err := syncSelectionProofSigningRoot(hState, slots.PrevSlot(hState.Slot()), primitives.CommitteeIndex(i))
						assert.NoError(t, err)
						sig, err := keys[idx].Sign(rt[:])
						require.NoError(t, err)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if isAggregator {
							infiniteSig := [field_params.MLDSA87SignatureLength]byte{0xC0}
							msg.Message.AggregatorIndex = idx
							msg.Message.SelectionProof = sig.Marshal()
							msg.Message.Contribution.Slot = slots.PrevSlot(hState.Slot())
							msg.Message.Contribution.SubcommitteeIndex = i
							msg.Message.Contribution.Signatures = [][]byte{infiniteSig[:]}
							msg.Message.Contribution.BlockRoot = headRoot[:]
							msg.Message.Contribution.AggregationBits = bitfield.NewBitvector128()
							sigRoot, err := signing.ComputeSigningRoot(msg.Message, cd)
							assert.NoError(t, err)
							contrSig, err := keys[idx].Sign(sigRoot[:])
							require.NoError(t, err)

							msg.Signature = contrSig.Marshal()
							break
						}
					}
				}

				d, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainSyncCommitteeSelectionProof, hState.GenesisValidatorsRoot())
				require.NoError(t, err)
				subCommitteeSize := params.BeaconConfig().SyncCommitteeSize / params.BeaconConfig().SyncCommitteeSubnetCount
				s.cfg.chain = &mockChain.ChainService{
					SyncCommitteeIndices:        []primitives.CommitteeIndex{primitives.CommitteeIndex(msg.Message.Contribution.SubcommitteeIndex * subCommitteeSize)},
					PublicKey:                   bytesutil.ToBytes2592(keys[msg.Message.AggregatorIndex].PublicKey().Marshal()),
					SyncSelectionProofDomain:    d,
					SyncContributionProofDomain: cd,
					SyncCommitteeDomain:         make([]byte, 32),
				}
				s.initCaches()
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationReject,
		},
		{
			name: "Valid Signed Sync Contribution And Proof - Single Bit Set",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				msg.Message.Contribution.BlockRoot = headRoot[:]
				s.cfg.beaconDB = database
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				cd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainContributionAndProof, hState.GenesisValidatorsRoot())
				assert.NoError(t, err)
				d, err := signing.Domain(hState.Fork(), slots.ToEpoch(hState.Slot()), params.BeaconConfig().DomainSyncCommittee, hState.GenesisValidatorsRoot())
				assert.NoError(t, err)
				var pubkeys [][]byte
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					pubkeys = coms
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						rt, err := syncSelectionProofSigningRoot(hState, slots.PrevSlot(hState.Slot()), primitives.CommitteeIndex(i))
						assert.NoError(t, err)
						sig, err := keys[idx].Sign(rt[:])
						require.NoError(t, err)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if isAggregator {
							msg.Message.AggregatorIndex = idx
							msg.Message.SelectionProof = sig.Marshal()
							msg.Message.Contribution.Slot = slots.PrevSlot(hState.Slot())
							msg.Message.Contribution.SubcommitteeIndex = i
							msg.Message.Contribution.BlockRoot = headRoot[:]
							msg.Message.Contribution.AggregationBits = bitfield.NewBitvector128()
							// Only Sign for 1 validator.
							rawBytes := p2ptypes.SSZBytes(headRoot[:])
							sigRoot, err := signing.ComputeSigningRoot(&rawBytes, d)
							assert.NoError(t, err)
							valIdx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(coms[0]))
							assert.Equal(t, true, ok)
							lsig1, err := keys[valIdx].Sign(sigRoot[:])
							require.NoError(t, err)
							sig = lsig1
							msg.Message.Contribution.AggregationBits.SetBitAt(uint64(0), true)
							msg.Message.Contribution.Signatures = [][]byte{sig.Marshal()}

							sigRoot, err = signing.ComputeSigningRoot(msg.Message, cd)
							assert.NoError(t, err)
							contrSig, err := keys[idx].Sign(sigRoot[:])
							require.NoError(t, err)
							msg.Signature = contrSig.Marshal()
							break
						}
					}
				}

				pd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainSyncCommitteeSelectionProof, hState.GenesisValidatorsRoot())
				require.NoError(t, err)
				subCommitteeSize := params.BeaconConfig().SyncCommitteeSize / params.BeaconConfig().SyncCommitteeSubnetCount
				s.cfg.chain = &mockChain.ChainService{
					SyncCommitteeIndices:        []primitives.CommitteeIndex{primitives.CommitteeIndex(msg.Message.Contribution.SubcommitteeIndex * subCommitteeSize)},
					PublicKey:                   bytesutil.ToBytes2592(keys[msg.Message.AggregatorIndex].PublicKey().Marshal()),
					SyncSelectionProofDomain:    pd,
					SyncContributionProofDomain: cd,
					SyncCommitteeDomain:         d,
					SyncCommitteePubkeys:        pubkeys,
				}
				s.initCaches()
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationAccept,
		},
		{
			name: "Valid Signed Sync Contribution And Proof with Multiple Signatures",
			svcopts: []Option{
				WithP2P(mockp2p.NewTestP2P(t)),
				WithInitialSync(&mockSync.Sync{IsSyncing: false}),
				WithChainService(chainService),
				WithOperationNotifier(chainService.OperationNotifier()),
			},
			setupSvc: func(s *Service, msg *qrysmpb.SignedContributionAndProof) (*Service, *startup.Clock) {
				s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
				msg.Message.Contribution.BlockRoot = headRoot[:]
				s.cfg.beaconDB = database
				hState, err := database.State(context.Background(), headRoot)
				assert.NoError(t, err)
				sc, err := hState.CurrentSyncCommittee()
				assert.NoError(t, err)
				cd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainContributionAndProof, hState.GenesisValidatorsRoot())
				assert.NoError(t, err)
				d, err := signing.Domain(hState.Fork(), slots.ToEpoch(hState.Slot()), params.BeaconConfig().DomainSyncCommittee, hState.GenesisValidatorsRoot())
				assert.NoError(t, err)
				var pubkeys [][]byte
				for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
					coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
					pubkeys = coms
					assert.NoError(t, err)
					for _, p := range coms {
						idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
						assert.Equal(t, true, ok)
						rt, err := syncSelectionProofSigningRoot(hState, slots.PrevSlot(hState.Slot()), primitives.CommitteeIndex(i))
						assert.NoError(t, err)
						sig, err := keys[idx].Sign(rt[:])
						require.NoError(t, err)
						isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
						require.NoError(t, err)
						if isAggregator {
							msg.Message.AggregatorIndex = idx
							msg.Message.SelectionProof = sig.Marshal()
							msg.Message.Contribution.Slot = slots.PrevSlot(hState.Slot())
							msg.Message.Contribution.SubcommitteeIndex = i
							msg.Message.Contribution.BlockRoot = headRoot[:]
							msg.Message.Contribution.AggregationBits = bitfield.NewBitvector128()
							rawBytes := p2ptypes.SSZBytes(headRoot[:])
							sigRoot, err := signing.ComputeSigningRoot(&rawBytes, d)
							assert.NoError(t, err)
							var sigs [][]byte
							for i, p2 := range coms {
								idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p2))
								assert.Equal(t, true, ok)
								lsig2, err := keys[idx].Sign(sigRoot[:])
								require.NoError(t, err)
								sig := lsig2.Marshal()
								sigs = append(sigs, sig)
								msg.Message.Contribution.AggregationBits.SetBitAt(uint64(i), true)
							}
							msg.Message.Contribution.Signatures = sigs
							sigRoot, err = signing.ComputeSigningRoot(msg.Message, cd)
							assert.NoError(t, err)
							contrSig, err := keys[idx].Sign(sigRoot[:])
							require.NoError(t, err)
							msg.Signature = contrSig.Marshal()
							break
						}
					}
				}

				pd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainSyncCommitteeSelectionProof, hState.GenesisValidatorsRoot())
				require.NoError(t, err)
				subCommitteeSize := params.BeaconConfig().SyncCommitteeSize / params.BeaconConfig().SyncCommitteeSubnetCount
				s.cfg.chain = &mockChain.ChainService{
					SyncCommitteeIndices:        []primitives.CommitteeIndex{primitives.CommitteeIndex(msg.Message.Contribution.SubcommitteeIndex * subCommitteeSize)},
					PublicKey:                   bytesutil.ToBytes2592(keys[msg.Message.AggregatorIndex].PublicKey().Marshal()),
					SyncSelectionProofDomain:    pd,
					SyncContributionProofDomain: cd,
					SyncCommitteeDomain:         d,
					SyncCommitteePubkeys:        pubkeys,
				}
				gt := time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot))

				s.initCaches()
				return s, startup.NewClock(gt, [32]byte{'A'})
			},
			args: args{
				pid:   "random",
				topic: defaultTopic,
				msg: &qrysmpb.SignedContributionAndProof{
					Message: &qrysmpb.ContributionAndProof{
						AggregatorIndex: 1,
						Contribution: &qrysmpb.SyncCommitteeContribution{
							Slot:              1,
							SubcommitteeIndex: 1,
							BlockRoot:         params.BeaconConfig().ZeroHash[:],
							AggregationBits:   bitfield.NewBitvector128(),
							Signatures:        [][]byte{emptySig[:]},
						},
						SelectionProof: emptySig[:],
					},
					Signature: emptySig[:],
				}},
			want: pubsub.ValidationAccept,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			cw := startup.NewClockSynchronizer()
			svc := NewService(ctx, append([]Option{WithClockWaiter(cw)}, tt.svcopts...)...)
			var clock *startup.Clock
			svc, clock = tt.setupSvc(svc, tt.args.msg)
			require.NoError(t, cw.SetClock(clock))
			go svc.Start()
			marshalledObj, err := tt.args.msg.MarshalSSZ()
			assert.NoError(t, err)
			marshalledObj = snappy.Encode(nil, marshalledObj)
			msg := &pubsub.Message{
				Message: &pubsubpb.Message{
					Data:  marshalledObj,
					Topic: &tt.args.topic,
				},
				ReceivedFrom:  "",
				ValidatorData: nil,
			}
			// a lot happens in the chain service after SetClock is called,
			// give it a moment before calling internal methods that would typically
			// only execute after waitFor
			for range 10 {
				if !svc.chainIsStarted() {
					time.Sleep(100 * time.Millisecond)
				}
			}
			require.Equal(t, true, svc.chainIsStarted())
			if got, err := svc.validateSyncContributionAndProof(ctx, tt.args.pid, msg); got != tt.want {
				_ = err
				t.Errorf("validateSyncContributionAndProof() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateSyncContributionAndProof(t *testing.T) {
	ctx := context.Background()
	database := testingdb.SetupDB(t)
	headRoot, keys := fillUpBlocksAndState(ctx, t, database)
	defaultTopic := p2p.SyncContributionAndProofSubnetTopicFormat
	defaultTopic = fmt.Sprintf(defaultTopic, []byte{0xAB, 0x00, 0xCC, 0x9E})
	defaultTopic = defaultTopic + "/" + encoder.ProtocolSuffixSSZSnappy
	var emptySig [96]byte
	pid := peer.ID("random")
	msg := &qrysmpb.SignedContributionAndProof{
		Message: &qrysmpb.ContributionAndProof{
			AggregatorIndex: 1,
			Contribution: &qrysmpb.SyncCommitteeContribution{
				Slot:              0,
				SubcommitteeIndex: 1,
				BlockRoot:         params.BeaconConfig().ZeroHash[:],
				AggregationBits:   bitfield.NewBitvector128(),
				Signatures:        [][]byte{emptySig[:]},
			},
			SelectionProof: emptySig[:],
		},
		Signature: emptySig[:],
	}
	chainService := &mockChain.ChainService{
		Genesis:        time.Now(),
		ValidatorsRoot: [32]byte{'A'},
	}
	s := NewService(context.Background(),
		WithP2P(mockp2p.NewTestP2P(t)),
		WithInitialSync(&mockSync.Sync{IsSyncing: false}),
		WithChainService(chainService),
		WithOperationNotifier(chainService.OperationNotifier()),
	)
	s.cfg.clock = startup.NewClock(chainService.Genesis, chainService.ValidatorsRoot)
	go s.verifierRoutine()
	s.cfg.stateGen = stategen.New(database, doublylinkedtree.New())
	msg.Message.Contribution.BlockRoot = headRoot[:]
	s.cfg.beaconDB = database
	hState, err := database.State(context.Background(), headRoot)
	assert.NoError(t, err)
	sc, err := hState.CurrentSyncCommittee()
	assert.NoError(t, err)
	cd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainContributionAndProof, hState.GenesisValidatorsRoot())
	assert.NoError(t, err)
	d, err := signing.Domain(hState.Fork(), slots.ToEpoch(hState.Slot()), params.BeaconConfig().DomainSyncCommittee, hState.GenesisValidatorsRoot())
	assert.NoError(t, err)
	var pubkeys [][]byte
	for i := uint64(0); i < params.BeaconConfig().SyncCommitteeSubnetCount; i++ {
		coms, err := altair.SyncSubCommitteePubkeys(sc, primitives.CommitteeIndex(i))
		pubkeys = coms
		assert.NoError(t, err)
		for _, p := range coms {
			idx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(p))
			assert.Equal(t, true, ok)
			rt, err := syncSelectionProofSigningRoot(hState, slots.PrevSlot(hState.Slot()), primitives.CommitteeIndex(i))
			assert.NoError(t, err)
			sig, err := keys[idx].Sign(rt[:])
			require.NoError(t, err)
			isAggregator, err := altair.IsSyncCommitteeAggregator(make([]byte, 32), slots.PrevSlot(hState.Slot()), i, idx)
			require.NoError(t, err)
			if isAggregator {
				msg.Message.AggregatorIndex = idx
				msg.Message.SelectionProof = sig.Marshal()
				msg.Message.Contribution.Slot = slots.PrevSlot(hState.Slot())
				msg.Message.Contribution.SubcommitteeIndex = i
				msg.Message.Contribution.BlockRoot = headRoot[:]
				msg.Message.Contribution.AggregationBits = bitfield.NewBitvector128()
				// Only Sign for 1 validator.
				rawBytes := p2ptypes.SSZBytes(headRoot[:])
				sigRoot, err := signing.ComputeSigningRoot(&rawBytes, d)
				assert.NoError(t, err)
				valIdx, ok := hState.ValidatorIndexByPubkey(bytesutil.ToBytes2592(coms[0]))
				assert.Equal(t, true, ok)
				lsig3, err := keys[valIdx].Sign(sigRoot[:])
				require.NoError(t, err)
				sig = lsig3
				msg.Message.Contribution.AggregationBits.SetBitAt(uint64(0), true)
				msg.Message.Contribution.Signatures = [][]byte{sig.Marshal()}

				sigRoot, err = signing.ComputeSigningRoot(msg.Message, cd)
				assert.NoError(t, err)
				contrSig, err := keys[idx].Sign(sigRoot[:])
				require.NoError(t, err)
				msg.Signature = contrSig.Marshal()
				break
			}
		}
	}

	pd, err := signing.Domain(hState.Fork(), slots.ToEpoch(slots.PrevSlot(hState.Slot())), params.BeaconConfig().DomainSyncCommitteeSelectionProof, hState.GenesisValidatorsRoot())
	require.NoError(t, err)
	subCommitteeSize := params.BeaconConfig().SyncCommitteeSize / params.BeaconConfig().SyncCommitteeSubnetCount
	s.cfg.chain = &mockChain.ChainService{
		ValidatorsRoot:              [32]byte{'A'},
		Genesis:                     time.Now().Add(-time.Second * time.Duration(params.BeaconConfig().SecondsPerSlot) * time.Duration(msg.Message.Contribution.Slot)),
		SyncCommitteeIndices:        []primitives.CommitteeIndex{primitives.CommitteeIndex(msg.Message.Contribution.SubcommitteeIndex * subCommitteeSize)},
		PublicKey:                   bytesutil.ToBytes2592(keys[msg.Message.AggregatorIndex].PublicKey().Marshal()),
		SyncSelectionProofDomain:    pd,
		SyncContributionProofDomain: cd,
		SyncCommitteeDomain:         d,
		SyncCommitteePubkeys:        pubkeys,
	}
	s.cfg.clock = startup.NewClock(s.cfg.chain.GenesisTime(), s.cfg.chain.GenesisValidatorsRoot())
	s.initCaches()

	marshalledObj, err := msg.MarshalSSZ()
	assert.NoError(t, err)
	marshalledObj = snappy.Encode(nil, marshalledObj)
	pubsubMsg := &pubsub.Message{
		Message: &pubsubpb.Message{
			Data:  marshalledObj,
			Topic: &defaultTopic,
		},
		ReceivedFrom:  "",
		ValidatorData: nil,
	}

	// Subscribe to operation notifications.
	opChannel := make(chan *feed.Event, 1)
	opSub := s.cfg.operationNotifier.OperationFeed().Subscribe(opChannel)
	defer opSub.Unsubscribe()

	_, err = s.validateSyncContributionAndProof(ctx, pid, pubsubMsg)
	require.NoError(t, err)

	// Ensure the state notification was broadcast.
	notificationFound := false
	for !notificationFound {
		select {
		case event := <-opChannel:
			if event.Type == opfeed.SyncCommitteeContributionReceived {
				notificationFound = true
				_, ok := event.Data.(*opfeed.SyncCommitteeContributionReceivedData)
				assert.Equal(t, true, ok, "Entity is not of type *opfeed.SyncCommitteeContributionReceivedData")
			}
		case <-opSub.Err():
			t.Error("Subscription to state notifier failed")
			return
		}
	}
}

func fillUpBlocksAndState(ctx context.Context, t *testing.T, beaconDB db.Database) ([32]byte, []ml_dsa_87.MLDSA87Key) {
	gs, keys := util.DeterministicGenesisStateZond(t, 64)
	sCom, err := altair.NextSyncCommittee(ctx, gs)
	assert.NoError(t, err)
	assert.NoError(t, gs.SetCurrentSyncCommittee(sCom))
	assert.NoError(t, beaconDB.SaveGenesisData(context.Background(), gs))

	testState := gs.Copy()
	var hRoot [32]byte
	for i := primitives.Slot(1); i <= params.BeaconConfig().SlotsPerEpoch; i++ {
		blk, err := util.GenerateFullBlockZond(testState, keys, util.DefaultBlockGenConfig(), i)
		require.NoError(t, err)
		r, err := blk.Block.HashTreeRoot()
		require.NoError(t, err)
		wsb, err := blocks.NewSignedBeaconBlock(blk)
		require.NoError(t, err)
		_, testState, err = transition.ExecuteStateTransitionNoVerifyAnySig(ctx, testState, wsb)
		assert.NoError(t, err)
		assert.NoError(t, beaconDB.SaveBlock(ctx, wsb))
		assert.NoError(t, beaconDB.SaveStateSummary(ctx, &qrysmpb.StateSummary{Slot: i, Root: r[:]}))
		assert.NoError(t, beaconDB.SaveState(ctx, testState, r))
		require.NoError(t, beaconDB.SaveHeadBlockRoot(ctx, r))
		hRoot = r
	}
	return hRoot, keys
}

func syncSelectionProofSigningRoot(st state.BeaconState, slot primitives.Slot, comIdx primitives.CommitteeIndex) ([32]byte, error) {
	dom, err := signing.Domain(st.Fork(), slots.ToEpoch(slot), params.BeaconConfig().DomainSyncCommitteeSelectionProof, st.GenesisValidatorsRoot())
	if err != nil {
		return [32]byte{}, err
	}
	selectionData := &qrysmpb.SyncAggregatorSelectionData{Slot: slot, SubcommitteeIndex: uint64(comIdx)}
	return signing.ComputeSigningRoot(selectionData, dom)
}

func TestService_setSyncContributionIndexSlotSeen(t *testing.T) {
	s := NewService(context.Background(), WithP2P(mockp2p.NewTestP2P(t)))
	s.initCaches()

	// Empty cache
	b0 := bitfield.NewBitvector128()
	b0.SetBitAt(0, true)
	has, err := s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b0,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)

	// Cache with entries but same key
	require.NoError(t, s.setSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b0,
	}))
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b0,
	})
	require.NoError(t, err)
	require.Equal(t, true, has)
	b1 := bitfield.NewBitvector128()
	b1.SetBitAt(1, true)
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b1,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)
	b2 := bitfield.NewBitvector128()
	b2.SetBitAt(1, true)
	b2.SetBitAt(2, true)
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b2,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)
	b2.SetBitAt(0, true)
	// b2 ({0, 1, 2}) is a strict superset of cached b0 ({0}), so it must not be
	// ignored as already seen.
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b2,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)

	// Caching b2 supersedes b0, keeping the cache entry compact while marking
	// subsets b0, b1, and equal b2 as seen.
	require.NoError(t, s.setSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b2,
	}))
	require.Equal(t, 1, s.syncContributionBitsOverlapCache.Len())
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		AggregationBits: b0,
	})
	require.NoError(t, err)
	require.Equal(t, true, has)

	// Verify hasSeenSyncContributionBits does not mutate spare capacity on BlockRoot.
	backing := make([]byte, 32, 96)
	backing[0] = 0xAA
	sentinel := backing[:64]
	sentinel[32] = 0xFF
	_, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 0,
		BlockRoot:         backing[:32],
		AggregationBits:   b0,
	})
	require.NoError(t, err)
	require.Equal(t, byte(0xFF), sentinel[32])

	// Cache with entries but different key
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b0,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)
	require.NoError(t, s.setSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b2,
	}))
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b0,
	})
	require.NoError(t, err)
	require.Equal(t, true, has)
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b1,
	})
	require.NoError(t, err)
	require.Equal(t, true, has)
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b2,
	})
	require.NoError(t, err)
	require.Equal(t, true, has)

	// Check invariant with the keys
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              2,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b0,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 2,
		BlockRoot:         []byte{'B'},
		AggregationBits:   b0,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)
	has, err = s.hasSeenSyncContributionBits(&qrysmpb.SyncCommitteeContribution{
		Slot:              1,
		SubcommitteeIndex: 3,
		BlockRoot:         []byte{'A'},
		AggregationBits:   b0,
	})
	require.NoError(t, err)
	require.Equal(t, false, has)
}
