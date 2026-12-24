// Copyright 2026 The go-ethereum Authors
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

package misc

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// StoreParentHash writes the parent hash of the given block to the storage of the
// block hash history contract (EIP-2935). It has to be called before the first
// transaction of every block and does nothing before the Hecate fork.
//
// The contract can't be deployed by a regular transaction ahead of time, so its
// code is written to the state along with the first hash.
func StoreParentHash(config *params.ChainConfig, header *types.Header, statedb *state.StateDB) {
	if !config.IsHecate(header.Number) || header.Number.Sign() == 0 {
		return
	}
	if statedb.GetCodeSize(params.HistoryStorageAddress) == 0 {
		statedb.SetCode(params.HistoryStorageAddress, params.HistoryStorageCode)
		statedb.SetNonce(params.HistoryStorageAddress, 1)
	}
	slot := (header.Number.Uint64() - 1) % params.HistoryServeWindow
	statedb.SetState(params.HistoryStorageAddress, common.BigToHash(new(big.Int).SetUint64(slot)), header.ParentHash)
	statedb.Finalise(true)
}
