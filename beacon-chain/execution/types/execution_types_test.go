package types

import (
	"math"
	"math/big"
	"reflect"
	"testing"

	"github.com/theQRL/go-qrl/common"
	"github.com/theQRL/qrysm/testing/assert"
)

func TestRoundtrip_HeaderInfo(t *testing.T) {
	tests := []struct {
		name    string
		hInfo   HeaderInfo
		wantErr bool
	}{
		{
			name: "normal header object",
			hInfo: HeaderInfo{
				Number: big.NewInt(1000),
				// All 64 bytes are set, so a codec that keeps only the first half fails the round trip.
				Hash: common.Hash512{
					239, 10, 13, 71, 156, 192, 23, 93, 73, 154, 255, 209, 163, 204, 129, 12, 179, 183, 65, 70, 205, 200, 57, 12, 17, 211, 209, 4, 104, 133, 73, 86,
					41, 207, 98, 3, 177, 250, 66, 19, 134, 88, 221, 7, 150, 39, 112, 245, 61, 184, 27, 96, 233, 14, 79, 162, 201, 52, 118, 9, 143, 226, 35, 190,
				},
				Time: 1000,
			},
			wantErr: false,
		},
		{
			name: "large header object",
			hInfo: HeaderInfo{
				Number: big.NewInt(10023982389238920),
				Hash: common.Hash512{
					192, 19, 18, 71, 156, 239, 23, 93, 73, 17, 255, 209, 163, 204, 129, 12, 179, 129, 65, 70, 209, 200, 57, 12, 17, 211, 209, 4, 104, 57, 73, 86,
					86, 73, 57, 104, 4, 209, 211, 17, 12, 57, 200, 209, 70, 65, 129, 179, 12, 129, 204, 163, 209, 255, 17, 73, 93, 23, 239, 156, 71, 18, 19, 192,
				},
				Time: math.MaxUint64,
			},
			wantErr: false,
		},
		{
			name: "missing number",
			hInfo: HeaderInfo{
				Hash: common.Hash512{192, 19, 18, 71, 156, 239, 23, 93, 73, 17, 255, 209, 163, 204, 129, 12, 179, 129, 65, 70, 209, 200, 57, 12, 17, 211, 209, 4, 104, 57, 73, 86},
				Time: math.MaxUint64,
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &HeaderInfo{
				Number: tt.hInfo.Number,
				Hash:   tt.hInfo.Hash,
				Time:   tt.hInfo.Time,
			}
			recv, err := h.MarshalJSON()
			assert.NoError(t, err)
			newH := &HeaderInfo{}
			err = newH.UnmarshalJSON(recv)
			if (err != nil) != tt.wantErr {
				t.Errorf("UnmarshalJSON() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(*newH, tt.hInfo) {
				t.Errorf("MarshalJSON() got = %v, want %v", newH, tt.hInfo)
			}
		})
	}
}
