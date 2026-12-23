// Copyright 2024 The go-ethereum Authors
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

package core

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

func hecateTestConfig(fork int64) *params.ChainConfig {
	config := *params.TestChainConfig
	config.CyberBlock = big.NewInt(0)
	config.RiseBlock = big.NewInt(0)
	config.HecateBlock = big.NewInt(fork)
	return &config
}

// Tests that the EVM changes of Hecate activate at the fork block, and not before.
func TestHecateEVMActivation(t *testing.T) {
	const fork = 3 // blocks 1 and 2 are before the fork
	var (
		key, _   = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender   = crypto.PubkeyToAddress(key.PublicKey)
		coinbase = common.HexToAddress("0xc0")
		funds    = new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))

		push0Addr  = common.HexToAddress("0xa0")
		tstoreAddr = common.HexToAddress("0xa1")
		tloadAddr  = common.HexToAddress("0xa2")
		mcopyAddr  = common.HexToAddress("0xa3")
		coinAddr   = common.HexToAddress("0xa4")
		diffAddr   = common.HexToAddress("0xa5")
	)
	// ret stores the top of the stack in the slot given by the block number
	ret := []byte{byte(vm.NUMBER), byte(vm.SSTORE), byte(vm.STOP)}
	code := func(ops ...byte) []byte { return append(ops, ret...) }

	gspec := &Genesis{
		Config:   hecateTestConfig(fork),
		GasLimit: params.MinGasLimit,
		BaseFee:  big.NewInt(params.InitialBaseFee),
		Alloc: GenesisAlloc{
			sender: {Balance: funds},
			// 1 + 0
			push0Addr: {Balance: new(big.Int), Code: code(byte(vm.PUSH1), 1, 0x5f, byte(vm.ADD))},
			// TSTORE(1, 7), TLOAD(1)
			tstoreAddr: {Balance: new(big.Int), Code: code(byte(vm.PUSH1), 7, byte(vm.PUSH1), 1, 0x5d, byte(vm.PUSH1), 1, 0x5c)},
			// TLOAD(1) == 0
			tloadAddr: {Balance: new(big.Int), Code: code(byte(vm.PUSH1), 1, 0x5c, byte(vm.ISZERO))},
			// MSTORE(32, 9), MCOPY(0, 32, 32), MLOAD(0)
			mcopyAddr: {Balance: new(big.Int), Code: code(
				byte(vm.PUSH1), 9, byte(vm.PUSH1), 32, byte(vm.MSTORE),
				byte(vm.PUSH1), 32, byte(vm.PUSH1), 32, byte(vm.PUSH1), 0, 0x5e,
				byte(vm.PUSH1), 0, byte(vm.MLOAD))},
			// Gas used by BALANCE(COINBASE), including 4 for COINBASE and GAS
			coinAddr: {Balance: new(big.Int), Code: code(
				byte(vm.GAS), byte(vm.COINBASE), byte(vm.BALANCE), byte(vm.POP), byte(vm.GAS),
				byte(vm.SWAP1), byte(vm.SUB))},
			diffAddr: {Balance: new(big.Int), Code: code(byte(vm.DIFFICULTY))},
		},
	}
	var (
		engine  = ethash.NewFaker()
		signer  = types.LatestSigner(gspec.Config)
		targets = []common.Address{push0Addr, tstoreAddr, tloadAddr, mcopyAddr, coinAddr, diffAddr}
		nonce   uint64
	)
	_, blocks, receipts := GenerateChainWithGenesis(gspec, engine, 4, func(i int, b *BlockGen) {
		b.SetCoinbase(coinbase)
		for _, to := range targets {
			to := to
			tx := types.MustSignNewTx(key, signer, &types.LegacyTx{
				Nonce: nonce, To: &to, Gas: 200_000, GasPrice: big.NewInt(200 * params.GWei),
			})
			b.AddTx(tx)
			nonce++
		}
	})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, gspec, nil, engine, vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	if n, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("block %d: %v", n+1, err)
	}
	statedb, err := chain.State()
	if err != nil {
		t.Fatal(err)
	}
	const (
		coldCost = 2600 + 2 + 2 + 2 // BALANCE, COINBASE, POP, GAS
		warmCost = 100 + 2 + 2 + 2
	)
	for i, block := range blocks {
		var (
			number   = block.NumberU64()
			slot     = common.BigToHash(block.Number())
			active   = number >= fork
			slotOf   = func(addr common.Address) uint64 { return statedb.GetState(addr, slot).Big().Uint64() }
			statusOf = func(tx int) bool { return receipts[i][tx].Status == types.ReceiptStatusSuccessful }
		)
		for tx, want := range []uint64{1, 7, 1, 9} {
			if statusOf(tx) != active {
				t.Errorf("block %d: opcode test %d succeeded: %v, want %v", number, tx, !active, active)
			}
			if !active {
				want = 0
			}
			if have := slotOf(targets[tx]); have != want {
				t.Errorf("block %d: opcode test %d returned %d, want %d", number, tx, have, want)
			}
		}
		wantGas := uint64(coldCost)
		if active {
			wantGas = warmCost
		}
		if have := slotOf(coinAddr); have != wantGas {
			t.Errorf("block %d: coinbase access cost %d, want %d", number, have, wantGas)
		}
		if have, want := slotOf(diffAddr), block.Difficulty().Uint64(); have != want {
			t.Errorf("block %d: DIFFICULTY returned %d, want %d", number, have, want)
		}
	}
}

// Tests the init code rules of EIP-3860 around the Hecate block.
func TestHecateInitCode(t *testing.T) {
	const fork = 2
	var (
		key, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender = crypto.PubkeyToAddress(key.PublicKey)
		config = hecateTestConfig(fork)
		signer = types.LatestSigner(config)
		engine = ethash.NewFaker()
		gspec  = &Genesis{
			Config:   config,
			GasLimit: params.MinGasLimit,
			BaseFee:  big.NewInt(params.InitialBaseFee),
			Alloc:    GenesisAlloc{sender: {Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))}},
		}
	)
	create := func(nonce uint64, size int) *types.Transaction {
		return types.MustSignNewTx(key, signer, &types.LegacyTx{
			Nonce: nonce, Gas: 3_000_000, GasPrice: big.NewInt(200 * params.GWei), Data: make([]byte, size),
		})
	}
	_, _, receipts := GenerateChainWithGenesis(gspec, engine, 2, func(i int, b *BlockGen) {
		if i == 0 { // Not limited before the fork
			b.AddTx(create(0, params.MaxInitCodeSize+1))
			return
		}
		b.AddTx(create(1, params.MaxInitCodeSize))
	})
	base := params.TxGasContractCreation
	if have, want := receipts[0][0].GasUsed, base+(params.MaxInitCodeSize+1)*params.TxDataZeroGas; have != want {
		t.Errorf("before fork: gas used %d, want %d", have, want)
	}
	if have, want := receipts[1][0].GasUsed, base+params.MaxInitCodeSize*(params.TxDataZeroGas)+params.MaxInitCodeSize/32*params.InitCodeWordGas; have != want {
		t.Errorf("after fork: gas used %d, want %d", have, want)
	}
	// One byte above the limit is invalid from the fork block on
	defer func() {
		err, ok := recover().(error)
		if !ok || !errors.Is(err, ErrMaxInitCodeSizeExceeded) {
			t.Errorf("oversized init code: have %v, want %v", err, ErrMaxInitCodeSizeExceeded)
		}
	}()
	GenerateChainWithGenesis(gspec, engine, 2, func(i int, b *BlockGen) {
		if i == 1 {
			b.AddTx(create(0, params.MaxInitCodeSize+1))
		}
	})
}
