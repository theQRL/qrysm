package initialsync

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/paulbellamy/ratecounter"
	logTest "github.com/sirupsen/logrus/hooks/test"
	"github.com/theQRL/qrysm/async/abool"
	mock "github.com/theQRL/qrysm/beacon-chain/blockchain/testing"
	dbtest "github.com/theQRL/qrysm/beacon-chain/db/testing"
	p2pt "github.com/theQRL/qrysm/beacon-chain/p2p/testing"
	"github.com/theQRL/qrysm/beacon-chain/startup"
	"github.com/theQRL/qrysm/cmd/beacon-chain/flags"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/primitives"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
	"github.com/theQRL/qrysm/testing/assert"
	"github.com/theQRL/qrysm/testing/require"
	"github.com/theQRL/qrysm/testing/util"
	"github.com/theQRL/qrysm/time/slots"
)

func TestService_Constants(t *testing.T) {
	if params.BeaconConfig().MaxPeersToSync*flags.Get().BlockBatchLimit > 1000 {
		t.Fatal("rpc rejects requests over 1000 range slots")
	}
}

func TestService_InitStartStop(t *testing.T) {
	hook := logTest.NewGlobal()
	resetFlags := flags.Get()
	flags.Init(&flags.GlobalFlags{
		MinimumSyncPeers: 1,
	})
	defer func() {
		flags.Init(resetFlags)
	}()
	tests := []struct {
		name         string
		assert       func()
		setGenesis   func() *startup.Clock
		chainService func() *mock.ChainService
	}{
		{
			name: "head is not ready",
			assert: func() {
				assert.LogsContain(t, hook, "Waiting for state to be initialized")
			},
		},
		{
			name: "future genesis",
			chainService: func() *mock.ChainService {
				// Set to future time (genesis time hasn't arrived yet).
				st, err := util.NewBeaconStateZond()
				require.NoError(t, err)

				return &mock.ChainService{
					State: st,
					FinalizedCheckPoint: &qrysmpb.Checkpoint{
						Epoch: 0,
					},
					Genesis:        time.Unix(4113849600, 0),
					ValidatorsRoot: [32]byte{},
				}
			},
			setGenesis: func() *startup.Clock {
				var vr [32]byte
				return startup.NewClock(time.Unix(4113849600, 0), vr)
			},
			assert: func() {
				assert.LogsContain(t, hook, "Genesis time has not arrived - not syncing")
				assert.LogsContain(t, hook, "Waiting for state to be initialized")
			},
		},
		{
			name: "zeroth epoch",
			chainService: func() *mock.ChainService {
				// Set to nearby slot.
				st, err := util.NewBeaconStateZond()
				require.NoError(t, err)
				return &mock.ChainService{
					State: st,
					FinalizedCheckPoint: &qrysmpb.Checkpoint{
						Epoch: 0,
					},
					Genesis:        time.Now().Add(-5 * time.Minute),
					ValidatorsRoot: [32]byte{},
				}
			},
			setGenesis: func() *startup.Clock {
				var vr [32]byte
				return startup.NewClock(time.Now().Add(-5*time.Minute), vr)
			},
			assert: func() {
				assert.LogsContain(t, hook, "Chain started within the last epoch - not syncing")
				assert.LogsDoNotContain(t, hook, "Genesis time has not arrived - not syncing")
				assert.LogsContain(t, hook, "Waiting for state to be initialized")
			},
		},
		{
			name: "already synced",
			chainService: func() *mock.ChainService {
				// Set to some future slot, and then make sure that current head matches it.
				st, err := util.NewBeaconStateZond()
				require.NoError(t, err)
				futureSlot := primitives.Slot(27354)
				require.NoError(t, st.SetSlot(futureSlot))
				return &mock.ChainService{
					State: st,
					FinalizedCheckPoint: &qrysmpb.Checkpoint{
						Epoch: slots.ToEpoch(futureSlot),
					},
					Genesis:        makeGenesisTime(futureSlot),
					ValidatorsRoot: [32]byte{},
				}
			},
			setGenesis: func() *startup.Clock {
				futureSlot := primitives.Slot(27354)
				var vr [32]byte
				return startup.NewClock(makeGenesisTime(futureSlot), vr)
			},
			assert: func() {
				assert.LogsContain(t, hook, "Starting initial chain sync...")
				assert.LogsContain(t, hook, "Already synced to the current chain head")
				assert.LogsDoNotContain(t, hook, "Chain started within the last epoch - not syncing")
				assert.LogsDoNotContain(t, hook, "Genesis time has not arrived - not syncing")
				assert.LogsContain(t, hook, "Waiting for state to be initialized")
			},
		},
	}

	p := p2pt.NewTestP2P(t)
	connectPeers(t, p, []*peerData{}, p.Peers())
	for i, tt := range tests {
		if i == 0 {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			defer hook.Reset()
			ctx := t.Context()
			mc := &mock.ChainService{Genesis: time.Now(), ValidatorsRoot: [32]byte{}}
			// Allow overriding with customized chain service.
			if tt.chainService != nil {
				mc = tt.chainService()
			}
			// Initialize feed
			gs := startup.NewClockSynchronizer()
			s := NewService(ctx, &Config{
				P2P:                 p,
				Chain:               mc,
				ClockWaiter:         gs,
				StateNotifier:       &mock.MockStateNotifier{},
				InitialSyncComplete: make(chan struct{}),
			})
			time.Sleep(500 * time.Millisecond)
			assert.NotNil(t, s)
			if tt.setGenesis != nil {
				require.NoError(t, gs.SetClock(tt.setGenesis()))
			}

			wg := &sync.WaitGroup{}
			wg.Go(func() {
				s.Start()
			})

			if util.WaitTimeout(wg, time.Second*4) {
				t.Fatalf("Test should have exited by now, timed out")
			}
			tt.assert()
		})
	}
}

func TestService_waitForStateInitialization(t *testing.T) {
	hook := logTest.NewGlobal()
	newService := func(ctx context.Context, mc *mock.ChainService) (*Service, *startup.ClockSynchronizer) {
		cs := startup.NewClockSynchronizer()
		ctx, cancel := context.WithCancel(ctx)
		s := &Service{
			cfg:          &Config{Chain: mc, StateNotifier: mc.StateNotifier(), ClockWaiter: cs, InitialSyncComplete: make(chan struct{})},
			ctx:          ctx,
			cancel:       cancel,
			synced:       abool.New(),
			chainStarted: abool.New(),
			counter:      ratecounter.NewRateCounter(counterSeconds * time.Second),
			genesisChan:  make(chan time.Time),
		}
		return s, cs
	}

	t.Run("no state and context close", func(t *testing.T) {
		defer hook.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		s, _ := newService(ctx, &mock.ChainService{Genesis: time.Now(), ValidatorsRoot: [32]byte{}})
		wg := &sync.WaitGroup{}
		wg.Go(func() {
			s.Start()
		})
		go func() {
			time.AfterFunc(500*time.Millisecond, func() {
				cancel()
			})
		}()

		if util.WaitTimeout(wg, time.Second*2) {
			t.Fatalf("Test should have exited by now, timed out")
		}
		assert.LogsContain(t, hook, "Waiting for state to be initialized")
		assert.LogsContain(t, hook, "Initial-sync failed to receive startup event")
		assert.LogsDoNotContain(t, hook, "Subscription to state notifier failed")
	})

	t.Run("no state and state init event received", func(t *testing.T) {
		defer hook.Reset()
		ctx := t.Context()

		st, err := util.NewBeaconStateZond()
		require.NoError(t, err)
		gt := time.Unix(int64(st.GenesisTime()), 0)
		s, gs := newService(ctx, &mock.ChainService{State: st, Genesis: gt, ValidatorsRoot: [32]byte{}})

		expectedGenesisTime := gt
		wg := &sync.WaitGroup{}
		wg.Go(func() {
			s.Start()
		})
		rg := func() time.Time { return gt.Add(time.Second * 12) }
		go func() {
			time.AfterFunc(200*time.Millisecond, func() {
				var vr [32]byte
				require.NoError(t, gs.SetClock(startup.NewClock(expectedGenesisTime, vr, startup.WithNower(rg))))
			})
		}()

		if util.WaitTimeout(wg, time.Second*2) {
			t.Fatalf("Test should have exited by now, timed out")
		}
		assert.LogsContain(t, hook, "Waiting for state to be initialized")
		assert.LogsContain(t, hook, "Received state initialized event")
		assert.LogsDoNotContain(t, hook, "Context closed, exiting goroutine")
	})

	t.Run("no state and state init event received and service start", func(t *testing.T) {
		defer hook.Reset()
		ctx := t.Context()
		s, gs := newService(ctx, &mock.ChainService{Genesis: time.Now(), ValidatorsRoot: [32]byte{}})
		// Initialize mock feed
		_ = s.cfg.StateNotifier.StateFeed()

		expectedGenesisTime := time.Now().Add(60 * time.Second)
		wg := &sync.WaitGroup{}
		wg.Go(func() {
			time.AfterFunc(500*time.Millisecond, func() {
				var vr [32]byte
				require.NoError(t, gs.SetClock(startup.NewClock(expectedGenesisTime, vr)))
			})
			s.Start()
		})

		if util.WaitTimeout(wg, time.Second*5) {
			t.Fatalf("Test should have exited by now, timed out")
		}
		assert.LogsContain(t, hook, "Waiting for state to be initialized")
		assert.LogsContain(t, hook, "Received state initialized event")
		assert.LogsDoNotContain(t, hook, "Context closed, exiting goroutine")
	})
}

func TestService_markSynced(t *testing.T) {
	mc := &mock.ChainService{Genesis: time.Now(), ValidatorsRoot: [32]byte{}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s := NewService(ctx, &Config{
		Chain:               mc,
		StateNotifier:       mc.StateNotifier(),
		InitialSyncComplete: make(chan struct{}),
	})
	require.NotNil(t, s)
	assert.Equal(t, false, s.chainStarted.IsSet())
	assert.Equal(t, false, s.synced.IsSet())
	assert.Equal(t, true, s.Syncing())
	assert.NoError(t, s.Status())
	s.chainStarted.Set()
	assert.ErrorContains(t, "syncing", s.Status())

	go func() {
		s.markSynced()
	}()

	select {
	case <-s.cfg.InitialSyncComplete:
	case <-ctx.Done():
		require.NoError(t, ctx.Err()) // this is an error because it means initial sync complete failed to close
	}

	assert.Equal(t, false, s.Syncing())
}

func TestService_Resync(t *testing.T) {
	p := p2pt.NewTestP2P(t)
	connectPeers(t, p, []*peerData{
		{blocks: makeSequence(1, 384), finalizedEpoch: 3, headSlot: 384},
	}, p.Peers())
	cache.initializeRootCache(makeSequence(1, 384), t)
	beaconDB := dbtest.SetupDB(t)
	util.SaveBlock(t, context.Background(), beaconDB, util.NewBeaconBlockZond())
	cache.RLock()
	genesisRoot := cache.rootCache[0]
	cache.RUnlock()

	hook := logTest.NewGlobal()
	tests := []struct {
		name         string
		assert       func(s *Service)
		chainService func() *mock.ChainService
		wantedErr    string
	}{
		{
			name:      "no head state",
			wantedErr: "could not retrieve head state",
		},
		{
			name: "resync ok",
			chainService: func() *mock.ChainService {
				st, err := util.NewBeaconStateZond()
				require.NoError(t, err)
				futureSlot := primitives.Slot(384)
				require.NoError(t, st.SetGenesisTime(uint64(makeGenesisTime(futureSlot).Unix())))
				return &mock.ChainService{
					State: st,
					Root:  genesisRoot[:],
					DB:    beaconDB,
					FinalizedCheckPoint: &qrysmpb.Checkpoint{
						Epoch: slots.ToEpoch(futureSlot),
					},
					Genesis:        time.Now(),
					ValidatorsRoot: [32]byte{},
				}
			},
			assert: func(s *Service) {
				assert.LogsContain(t, hook, "Resync attempt complete")
				assert.Equal(t, primitives.Slot(384), s.cfg.Chain.HeadSlot())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer hook.Reset()
			ctx := t.Context()
			mc := &mock.ChainService{}
			// Allow overriding with customized chain service.
			if tt.chainService != nil {
				mc = tt.chainService()
			}
			s := NewService(ctx, &Config{
				DB:            beaconDB,
				P2P:           p,
				Chain:         mc,
				StateNotifier: mc.StateNotifier(),
			})
			assert.NotNil(t, s)
			assert.Equal(t, primitives.Slot(0), s.cfg.Chain.HeadSlot())
			err := s.Resync()
			if tt.wantedErr != "" {
				assert.ErrorContains(t, tt.wantedErr, err)
			} else {
				assert.NoError(t, err)
			}
			if tt.assert != nil {
				tt.assert(s)
			}
		})
	}
}

func TestService_Initialized(t *testing.T) {
	s := NewService(context.Background(), &Config{
		StateNotifier: &mock.MockStateNotifier{},
	})
	s.chainStarted.Set()
	assert.Equal(t, true, s.Initialized())
	s.chainStarted.UnSet()
	assert.Equal(t, false, s.Initialized())
}

func TestService_Synced(t *testing.T) {
	s := NewService(context.Background(), &Config{})
	s.synced.UnSet()
	assert.Equal(t, false, s.Synced())
	s.synced.Set()
	assert.Equal(t, true, s.Synced())
}

// coldRestartScenario models a beacon node that was stopped cleanly and restarted from its saved
// head while the wall clock moved on, together with connected peers that were restarted the same
// way. Every peer serves the same canonical chain (from the shared root cache) up to its advertised
// head. See https://github.com/theQRL/qrysm/issues/116.
type coldRestartScenario struct {
	localHead      primitives.Slot
	peerHeads      []primitives.Slot
	finalizedEpoch primitives.Epoch
	currentSlot    primitives.Slot
}

// useEightSlotEpochs mirrors the eight-slots-per-epoch devnet from qrysm#116, keeping slot numbers
// small. The behavior under test only depends on head slots relative to epoch start slots.
func useEightSlotEpochs(t *testing.T) {
	params.SetupTestConfigCleanup(t)
	cfg := params.BeaconConfig().Copy()
	cfg.SlotsPerEpoch = 8
	cfg.SqrRootSlotsPerEpoch = 2
	params.OverrideBeaconConfig(cfg)
}

func useMinimumSyncPeers(t *testing.T, n int) {
	reset := flags.Get()
	updated := *reset
	updated.MinimumSyncPeers = n
	flags.Init(&updated)
	t.Cleanup(func() { flags.Init(reset) })
}

func (sc coldRestartScenario) setup(t *testing.T) (*mock.ChainService, *p2pt.TestP2P) {
	highest := sc.localHead
	for _, h := range sc.peerHeads {
		highest = max(highest, h)
	}
	cache.initializeRootCache(makeSequence(1, highest), t)
	beaconDB := dbtest.SetupDB(t)
	util.SaveBlock(t, t.Context(), beaconDB, util.NewBeaconBlockZond())

	p := p2pt.NewTestP2P(t)
	for _, h := range sc.peerHeads {
		connectPeer(t, p, &peerData{
			blocks:         makeSequence(1, h),
			finalizedEpoch: sc.finalizedEpoch,
			headSlot:       h,
		}, p.Peers())
	}

	st, err := util.NewBeaconStateZond()
	require.NoError(t, err)
	require.NoError(t, st.SetSlot(sc.localHead))
	// The restored node already has its saved head and every ancestor.
	known := make(map[[32]byte]bool, sc.localHead+1)
	cache.RLock()
	headRoot := cache.rootCache[sc.localHead]
	for s := primitives.Slot(0); s <= sc.localHead; s++ {
		known[cache.rootCache[s]] = true
	}
	cache.RUnlock()

	return &mock.ChainService{
		State:               st,
		Root:                headRoot[:],
		DB:                  beaconDB,
		FinalizedCheckPoint: &qrysmpb.Checkpoint{Epoch: sc.finalizedEpoch},
		Genesis:             makeGenesisTime(sc.currentSlot),
		InitSyncBlockRoots:  known,
	}, p
}

// fetcherGateRejections counts the "Waiting for enough suitable peers" entries that report zero
// suitable peers. In the scenarios below the service-level gate passes on its first check (asserted
// separately), so these entries come from the non-finalized blocks fetcher gate.
func fetcherGateRejections(hook *logTest.Hook) int {
	n := 0
	for _, e := range hook.AllEntries() {
		if e.Message == "Waiting for enough suitable peers before syncing" && e.Data["suitable"] == 0 {
			n++
		}
	}
	return n
}

// coldRestartRun is what a coldRestartScenario run observed.
type coldRestartRun struct {
	synced             bool
	noProgressRetrying bool
	fetcherRejections  int
	head               primitives.Slot
}

// run starts the real initial-sync Service for the scenario and observes it until initial sync
// completes, the blocks queue reaches its "no required peers" retry path, or the window ends. It
// then stops the service and waits for Start to return.
func (sc coldRestartScenario) run(t *testing.T, window time.Duration) coldRestartRun {
	hook := logTest.NewGlobal()
	t.Cleanup(hook.Reset)
	mc, p := sc.setup(t)

	// Startup gate inputs, evaluated exactly as Service.waitForMinimumPeers does.
	_, servicePeers := p.Peers().BestNonFinalized(1, mc.FinalizedCheckpt().Epoch)
	require.Equal(t, len(sc.peerHeads), len(servicePeers), "service gate should accept every peer")

	gs := startup.NewClockSynchronizer()
	done := make(chan struct{})
	s := NewService(t.Context(), &Config{
		DB:                  mc.DB,
		P2P:                 p,
		Chain:               mc,
		ClockWaiter:         gs,
		StateNotifier:       &mock.MockStateNotifier{},
		InitialSyncComplete: done,
	})
	require.NoError(t, gs.SetClock(startup.NewClock(mc.Genesis, [32]byte{})))
	wg := &sync.WaitGroup{}
	wg.Go(s.Start)

	var r coldRestartRun
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			r.synced = true
		default:
		}
		r.noProgressRetrying = countLogEntries(hook, "Waiting for finalized peers") > 0
		if r.synced || r.noProgressRetrying {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.head = mc.HeadSlot()
	r.fetcherRejections = fetcherGateRejections(hook)
	t.Logf("synced=%v head=%d fetcherGateRejections=%d noProgressRetrying=%v",
		r.synced, r.head, r.fetcherRejections, r.noProgressRetrying)

	require.NoError(t, s.Stop())
	// The no-progress retry path sleeps noRequiredPeersErrRefreshInterval without observing ctx.
	if util.WaitTimeout(wg, noRequiredPeersErrRefreshInterval+10*time.Second) {
		t.Fatal("initial-sync service did not exit after Stop")
	}
	return r
}

func countLogEntries(hook *logTest.Hook, msg string) int {
	n := 0
	for _, e := range hook.AllEntries() {
		if e.Message == msg {
			n++
		}
	}
	return n
}

// coldRestartBoundary returns the epoch-boundary head slot, finalized epoch and wall-clock slot
// shared by the cold-restart tests: heads on slot 240 (first slot of epoch 30 with eight-slot
// epochs), finalized epoch 28, and a wall clock 20 slots later, as in the qrysm#116 devnet.
func coldRestartBoundary() (boundaryHead primitives.Slot, finalized primitives.Epoch, current primitives.Slot) {
	boundaryHead = params.BeaconConfig().SlotsPerEpoch.Mul(30)
	return boundaryHead, 28, boundaryHead + 20
}

// TestService_Start_ColdRestartPeersAhead is the control for qrysm#116: after a cold restart onto an
// epoch-boundary head, peers that are ahead are selected and initial sync completes. Any fix for
// #116 must keep this behavior.
func TestService_Start_ColdRestartPeersAhead(t *testing.T) {
	useEightSlotEpochs(t)
	useMinimumSyncPeers(t, 1)
	boundaryHead, finalized, current := coldRestartBoundary()

	r := coldRestartScenario{
		localHead: boundaryHead, peerHeads: []primitives.Slot{current, current},
		finalizedEpoch: finalized, currentSlot: current,
	}.run(t, 2*handshakePollingInterval+2*time.Second)

	assert.Equal(t, true, r.synced, "initial sync should complete with peers ahead")
	assert.Equal(t, current, r.head, "unexpected head slot")
	assert.Equal(t, 0, r.fetcherRejections, "fetcher gate should accept peers that are ahead")
}

// TestService_Start_ColdRestartEqualHeadAtEpochBoundary is the regression test for
// https://github.com/theQRL/qrysm/issues/116. It is skipped because it fails on the current code.
//
// Scenario: after a coordinated cold restart, the local node and every peer share a saved head on
// the first slot of an epoch, and the wall clock has moved on. No peer has anything to serve.
//
// Current behavior: the service gate (finalized-epoch reference) accepts the peers, but the
// non-finalized fetcher gate (head-epoch reference, strict "peer head > reference epoch start")
// rejects all of them every handshakePollingInterval, with no exit other than Stop. Initial sync
// never completes, so gossip and validator duties never start.
//
// Expected behavior (design neutral): the service must not wait at the fetcher gate indefinitely.
// It passes if, within the window, initial sync completes or the blocks queue reaches its bounded
// "no required peers" retry path. The retry path is what already happens when the same equal head
// is one or more slots past an epoch start, and after noRequiredPeersErrMaxRetries it ends in
// markSynced (see Service.Start). How fast and under which conditions the node should leave
// initial sync (and what that means for an optimistic head) is left to the fix. The test does not
// require a particular choice.
//
// Remove the t.Skip together with the fix. Fork choice, state transition, execution and the
// validator client are not exercised: the chain service is a mock.
func TestService_Start_ColdRestartEqualHeadAtEpochBoundary(t *testing.T) {
	t.Skip("Known failure, see https://github.com/theQRL/qrysm/issues/116: initial sync waits at the fetcher gate indefinitely")
	useEightSlotEpochs(t)
	useMinimumSyncPeers(t, 1)
	boundaryHead, finalized, current := coldRestartBoundary()

	r := coldRestartScenario{
		localHead: boundaryHead, peerHeads: []primitives.Slot{boundaryHead, boundaryHead},
		finalizedEpoch: finalized, currentSlot: current,
	}.run(t, 2*handshakePollingInterval+2*time.Second)

	// No peer has a block past the shared head, so nothing may be imported whatever the fix does.
	assert.Equal(t, boundaryHead, r.head, "head must not move: no peer has a newer block")
	assert.Equal(t, true, r.synced || r.noProgressRetrying,
		"initial sync is still waiting at the non-finalized fetcher gate (%d rejections, no exit)", r.fetcherRejections)
}
