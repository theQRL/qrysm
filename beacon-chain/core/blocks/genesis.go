// Package blocks contains block processing libraries according to
// the QRL beacon chain spec.
package blocks

import (
	"context"

	"github.com/pkg/errors"
	"github.com/theQRL/qrysm/beacon-chain/state"
	fieldparams "github.com/theQRL/qrysm/config/fieldparams"
	"github.com/theQRL/qrysm/config/params"
	"github.com/theQRL/qrysm/consensus-types/blocks"
	"github.com/theQRL/qrysm/consensus-types/interfaces"
	"github.com/theQRL/qrysm/encoding/bytesutil"
	enginev1 "github.com/theQRL/qrysm/proto/engine/v1"
	qrysmpb "github.com/theQRL/qrysm/proto/qrysm/v1alpha1"
)

// NewGenesisBlock returns the canonical, genesis block for the beacon chain protocol.
func NewGenesisBlock(stateRoot []byte) *qrysmpb.SignedBeaconBlockZond {
	zeroHash := params.BeaconConfig().ZeroHash[:]
	block := &qrysmpb.SignedBeaconBlockZond{
		Block: &qrysmpb.BeaconBlockZond{
			ParentRoot: zeroHash,
			StateRoot:  bytesutil.PadTo(stateRoot, 32),
			Body: &qrysmpb.BeaconBlockBodyZond{
				RandaoReveal: make([]byte, fieldparams.RandaoRevealLength),
				ExecutionData: &qrysmpb.ExecutionData{
					DepositRoot: make([]byte, 32),
					BlockHash:   make([]byte, fieldparams.ExecutionBlockHashLength),
				},
				Graffiti: make([]byte, 32),
				SyncAggregate: &qrysmpb.SyncAggregate{
					SyncCommitteeBits: make([]byte, fieldparams.SyncCommitteeLength/8),
				},
				ExecutionPayload: &enginev1.ExecutionPayloadZond{
					ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
					FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
					StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
					ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
					LogsBloom:     make([]byte, 256),
					PrevRandao:    make([]byte, fieldparams.RandaoMixLength),
					BaseFeePerGas: make([]byte, 32),
					BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
				},
			},
		},
		Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
	}
	return block
}

var ErrUnrecognizedState = errors.New("unknown underlying type for state.BeaconState value")

func NewGenesisBlockForState(ctx context.Context, st state.BeaconState) (interfaces.ReadOnlySignedBeaconBlock, error) {
	root, err := st.HashTreeRoot(ctx)
	if err != nil {
		return nil, err
	}
	ps := st.ToProto()
	switch ps.(type) {
	case *qrysmpb.BeaconStateZond:
		return blocks.NewSignedBeaconBlock(&qrysmpb.SignedBeaconBlockZond{
			Block: &qrysmpb.BeaconBlockZond{
				ParentRoot: params.BeaconConfig().ZeroHash[:],
				StateRoot:  root[:],
				Body: &qrysmpb.BeaconBlockBodyZond{
					RandaoReveal: make([]byte, fieldparams.RandaoRevealLength),
					ExecutionData: &qrysmpb.ExecutionData{
						DepositRoot: make([]byte, 32),
						BlockHash:   make([]byte, fieldparams.ExecutionBlockHashLength),
					},
					Graffiti: make([]byte, 32),
					SyncAggregate: &qrysmpb.SyncAggregate{
						SyncCommitteeBits:       make([]byte, fieldparams.SyncCommitteeLength/8),
						SyncCommitteeSignatures: [][]byte{},
					},
					ExecutionPayload: &enginev1.ExecutionPayloadZond{
						ParentHash:    make([]byte, fieldparams.ExecutionBlockHashLength),
						FeeRecipient:  make([]byte, fieldparams.FeeRecipientLength),
						StateRoot:     make([]byte, fieldparams.ExecutionRootLength),
						ReceiptsRoot:  make([]byte, fieldparams.ExecutionRootLength),
						LogsBloom:     make([]byte, 256),
						PrevRandao:    make([]byte, fieldparams.RandaoMixLength),
						BaseFeePerGas: make([]byte, 32),
						BlockHash:     make([]byte, fieldparams.ExecutionBlockHashLength),
						Transactions:  make([][]byte, 0),
						Withdrawals:   make([]*enginev1.Withdrawal, 0),
					},
				},
			},
			Signature: params.BeaconConfig().EmptyMLDSA87Signature[:],
		})
	default:
		return nil, ErrUnrecognizedState
	}
}
