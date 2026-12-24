// Copyright 2022 The go-ethereum Authors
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

package vm

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

// TestJumpTableCopy tests that deep copy is necessery to prevent modify shared jump table
func TestJumpTableCopy(t *testing.T) {
	tbl := newMergeInstructionSet()
	require.Equal(t, uint64(0), tbl[SLOAD].constantGas)

	// a deep copy won't modify the shared jump table
	deepCopy := copyJumpTable(&tbl)
	deepCopy[SLOAD].constantGas = 100
	require.Equal(t, uint64(100), deepCopy[SLOAD].constantGas)
	require.Equal(t, uint64(0), tbl[SLOAD].constantGas)
}

// TestHecateBeforeMerge tests that the instructions fit to the precompiles if a chain has Hecate
// and one of the forks of Ethereum after London.
func TestHecateBeforeMerge(t *testing.T) {
	config := *params.TestChainConfig
	config.HecateBlock = big.NewInt(0)
	config.ShanghaiTime = new(uint64)

	for _, random := range []*common.Hash{nil, {}} {
		evm := NewEVM(BlockContext{BlockNumber: big.NewInt(1), Random: random}, TxContext{}, nil, &config, Config{})
		require.True(t, evm.chainRules.IsShanghai)
		require.Equal(t, random != nil, evm.chainRules.IsMerge)
		require.Same(t, &hecateInstructionSet, evm.interpreter.table)
		_, ok := evm.precompile(common.BytesToAddress([]byte{1, 0}))
		require.True(t, ok)

		table, err := LookupInstructionSet(evm.chainRules)
		require.NoError(t, err)
		require.NotZero(t, table[CLZ].constantGas) // 0 if undefined
	}
}
