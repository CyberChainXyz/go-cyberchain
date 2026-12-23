// Copyright 2025 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package ethconfig

import (
	"testing"

	"github.com/ethereum/go-ethereum/params"
)

// TestRPCTxFeeCap checks that the default fee cap leaves room for a transaction
// using a full block at the default fee cap of the RPC API, which is twice the
// base fee, while the base fee is at the Hecate minimum.
func TestRPCTxFeeCap(t *testing.T) {
	fee := float64(Defaults.Miner.GasCeil) * 2 * params.HecateMinBaseFee / params.Ether
	if Defaults.RPCTxFeeCap <= fee {
		t.Errorf("default RPC fee cap too low: have %v, want more than %v", Defaults.RPCTxFeeCap, fee)
	}
}
