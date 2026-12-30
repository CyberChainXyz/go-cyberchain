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
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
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
		clzAddr    = common.HexToAddress("0xa6")
		p256Addr   = common.HexToAddress("0xa7")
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
			// CLZ(255)
			clzAddr: {Balance: new(big.Int), Code: code(byte(vm.PUSH1), 255, 0x1e)},
			// Calls 0x100 with the input of the transaction, and returns the size of the
			// output plus the first word of it
			p256Addr: {Balance: new(big.Int), Code: code(
				byte(vm.CALLDATASIZE), byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.CALLDATACOPY),
				byte(vm.PUSH1), 32, byte(vm.PUSH2), 1, 0, byte(vm.CALLDATASIZE), byte(vm.PUSH1), 0,
				byte(vm.PUSH2), 1, 0, byte(vm.GAS), byte(vm.STATICCALL), byte(vm.POP),
				byte(vm.PUSH2), 1, 0, byte(vm.MLOAD), byte(vm.RETURNDATASIZE), byte(vm.ADD))},
		},
	}
	var (
		engine  = ethash.NewFaker()
		signer  = types.LatestSigner(gspec.Config)
		targets = []common.Address{push0Addr, tstoreAddr, tloadAddr, mcopyAddr, clzAddr, coinAddr, diffAddr, p256Addr}
		nonce   uint64
		p256    = p256TestInput(t)
	)
	_, blocks, receipts := GenerateChainWithGenesis(gspec, engine, 4, func(i int, b *BlockGen) {
		b.SetCoinbase(coinbase)
		for _, to := range targets {
			to := to
			tx := types.MustSignNewTx(key, signer, &types.LegacyTx{
				Nonce: nonce, To: &to, Gas: 200_000, GasPrice: big.NewInt(200 * params.GWei), Data: p256,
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
		for tx, want := range []uint64{1, 7, 1, 9, 248} {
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
		wantP256 := uint64(0)
		if active {
			wantP256 = 32 + 1
		}
		if have := slotOf(p256Addr); have != wantP256 {
			t.Errorf("block %d: P256VERIFY returned %d, want %d", number, have, wantP256)
		}
		if have, want := slotOf(diffAddr), block.Difficulty().Uint64(); have != want {
			t.Errorf("block %d: DIFFICULTY returned %d, want %d", number, have, want)
		}
	}
}

// p256TestInput returns the input of the P256VERIFY precompile for a new signature.
func p256TestInput(t *testing.T) []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hash := crypto.Keccak256([]byte("hecate"))
	r, s, err := ecdsa.Sign(rand.Reader, key, hash)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*big.Int{r, s, key.X, key.Y} {
		hash = append(hash, common.BigToHash(v).Bytes()...)
	}
	return hash
}

// Tests that the size of blocks is limited from the Hecate block on (EIP-7934).
func TestHecateBlockSize(t *testing.T) {
	const fork = 2
	var (
		key, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender = crypto.PubkeyToAddress(key.PublicKey)
		config = hecateTestConfig(fork)
		signer = types.LatestSigner(config)
		engine = ethash.NewFaker()
		gspec  = &Genesis{
			Config:   config,
			GasLimit: 2 * params.MinGasLimit,
			BaseFee:  big.NewInt(params.InitialBaseFee),
			Alloc:    GenesisAlloc{sender: {Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))}},
		}
	)
	// generate returns blocks of which the given one has the given size
	generate := func(number int, size uint64) types.Blocks {
		const txs = 8
		data := size/txs - 200
		last := data
		for {
			_, blocks, _ := GenerateChainWithGenesis(gspec, engine, number, func(i int, b *BlockGen) {
				for n := uint64(0); i == number-1 && n < txs; n++ {
					data := data
					if n == txs-1 {
						data = last
					}
					b.AddTx(types.MustSignNewTx(key, signer, &types.LegacyTx{
						Nonce: n, To: &sender, Gas: 12_000_000, GasPrice: big.NewInt(200 * params.GWei), Data: make([]byte, data),
					}))
				}
			})
			have := blocks[number-1].Size()
			if have == size {
				return blocks
			}
			last += size - have
		}
	}
	for _, tt := range []struct {
		number int
		size   uint64
		want   error
	}{
		{fork - 1, params.MaxBlockSize + 1, nil},
		{fork, params.MaxBlockSize, nil},
		{fork, params.MaxBlockSize + 1, ErrBlockOversized},
	} {
		chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, gspec, nil, engine, vm.Config{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := chain.InsertChain(generate(tt.number, tt.size)); !errors.Is(err, tt.want) {
			t.Errorf("block %d of %d bytes: have error %v, want %v", tt.number, tt.size, err, tt.want)
		}
		chain.Stop()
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
		b.AddTx(create(2, 1024))
	})
	base := params.TxGasContractCreation
	if have, want := receipts[0][0].GasUsed, base+(params.MaxInitCodeSize+1)*params.TxDataZeroGas; have != want {
		t.Errorf("before fork: gas used %d, want %d", have, want)
	}
	if have, want := receipts[1][0].GasUsed, params.TxGas+params.MaxInitCodeSize*params.TxCostFloorPerToken; have != want {
		t.Errorf("after fork: gas used %d, want %d", have, want) // the minimum of EIP-7623 is higher
	}
	if have, want := receipts[1][1].GasUsed, base+1024*params.TxDataZeroGas+1024/32*params.InitCodeWordGas; have != want {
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

// Tests that contracts are deleted by SELFDESTRUCT before Hecate, and that only
// contracts created in the same transaction are deleted afterwards (EIP-6780).
func TestHecateSelfdestruct(t *testing.T) {
	const fork = 3
	var (
		key, _      = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender      = crypto.PubkeyToAddress(key.PublicKey)
		beneficiary = common.HexToAddress("0xbe")
		oldAddr     = common.HexToAddress("0xd1") // destroyed before the fork
		newAddr     = common.HexToAddress("0xd2") // destroyed after the fork
		selfAddr    = common.HexToAddress("0xd3") // destroyed after the fork, in favor of itself
		slot        = common.HexToHash("0x01")
		alive       = GenesisAccount{
			Balance: big.NewInt(100),
			Code:    []byte{byte(vm.PUSH1), 0xbe, byte(vm.SELFDESTRUCT)},
			Storage: map[common.Hash]common.Hash{slot: slot},
		}
		self = GenesisAccount{Balance: big.NewInt(7), Code: []byte{byte(vm.ADDRESS), byte(vm.SELFDESTRUCT)}}
	)
	gspec := &Genesis{
		Config:   hecateTestConfig(fork),
		GasLimit: params.MinGasLimit,
		BaseFee:  big.NewInt(params.InitialBaseFee),
		Alloc: GenesisAlloc{
			sender:  {Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))},
			oldAddr: alive, newAddr: alive, selfAddr: self,
		},
	}
	var (
		engine = ethash.NewFaker()
		signer = types.LatestSigner(gspec.Config)
		nonce  uint64
		send   = func(b *BlockGen, to *common.Address, value int64, data []byte) common.Address {
			b.AddTx(types.MustSignNewTx(key, signer, &types.LegacyTx{
				Nonce: nonce, To: to, Value: big.NewInt(value), Gas: 200_000, GasPrice: big.NewInt(200 * params.GWei), Data: data,
			}))
			nonce++
			return crypto.CreateAddress(sender, nonce-1)
		}
		sameTx, twoTxs common.Address
	)
	_, blocks, receipts := GenerateChainWithGenesis(gspec, engine, 4, func(i int, b *BlockGen) {
		switch i + 1 {
		case fork - 1:
			send(b, &oldAddr, 0, nil)
		case fork:
			send(b, &newAddr, 0, nil)
			send(b, &selfAddr, 0, nil)
			// Destroyed by its own init code
			sameTx = send(b, nil, 5, alive.Code)
			// Destroyed by the next transaction of the same block. The init code
			// copies the last 3 bytes, which are the code above, and returns them.
			twoTxs = send(b, nil, 6, append([]byte{
				byte(vm.PUSH1), 3, byte(vm.DUP1), byte(vm.PUSH1), 11, byte(vm.PUSH1), 0,
				byte(vm.CODECOPY), byte(vm.PUSH1), 0, byte(vm.RETURN),
			}, alive.Code...))
			send(b, &twoTxs, 0, nil)
		}
	})
	for i := range receipts {
		for j, receipt := range receipts[i] {
			if receipt.Status != types.ReceiptStatusSuccessful {
				t.Fatalf("block %d: transaction %d failed", i+1, j)
			}
		}
	}
	// Run the chain with and without snapshots, which track deletions separately
	for _, snapshots := range []int{0, 256} {
		cache := *defaultCacheConfig
		cache.SnapshotLimit, cache.SnapshotWait = snapshots, true
		chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), &cache, gspec, nil, engine, vm.Config{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := chain.InsertChain(blocks); err != nil {
			t.Fatalf("block %d: %v", n+1, err)
		}
		statedb, err := chain.State()
		if err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			name    string
			addr    common.Address
			exists  bool
			storage common.Hash
			balance int64
		}{
			{"before fork", oldAddr, false, common.Hash{}, 0},
			{"after fork", newAddr, true, slot, 0},
			{"after fork, to itself", selfAddr, true, common.Hash{}, 7},
			{"same transaction", sameTx, false, common.Hash{}, 0},
			{"same block", twoTxs, true, common.Hash{}, 0},
			{"beneficiary", beneficiary, true, common.Hash{}, 100 + 100 + 5 + 6},
		} {
			if have := statedb.Exist(tt.addr); have != tt.exists {
				t.Errorf("%s: exists %v, want %v", tt.name, have, tt.exists)
			}
			if have := statedb.GetCodeSize(tt.addr) > 0; have != (tt.exists && tt.addr != beneficiary) {
				t.Errorf("%s: has code %v", tt.name, have)
			}
			if have := statedb.GetState(tt.addr, slot); have != tt.storage {
				t.Errorf("%s: storage %v, want %v", tt.name, have, tt.storage)
			}
			if have := statedb.GetBalance(tt.addr); have.Int64() != tt.balance {
				t.Errorf("%s: balance %v, want %v", tt.name, have, tt.balance)
			}
		}
		chain.Stop()
	}
}

// Tests that the gas limit of transactions is capped from the Hecate block on
// (EIP-7825), but not for calls.
func TestHecateTxGasLimit(t *testing.T) {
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
	generate := func(gas ...uint64) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = r.(error)
			}
		}()
		_, blocks, _ := GenerateChainWithGenesis(gspec, engine, len(gas), func(i int, b *BlockGen) {
			b.AddTx(types.MustSignNewTx(key, signer, &types.LegacyTx{
				Nonce: uint64(i), Gas: gas[i], To: &common.Address{0xaa}, GasPrice: big.NewInt(200 * params.GWei),
			}))
		})
		chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, gspec, nil, engine, vm.Config{}, nil, nil)
		if err != nil {
			return err
		}
		defer chain.Stop()
		_, err = chain.InsertChain(blocks)
		return err
	}
	if err := generate(params.MaxTxGas+1, params.MaxTxGas); err != nil {
		t.Errorf("valid gas limits rejected: %v", err)
	}
	if err := generate(params.MaxTxGas, params.MaxTxGas+1); !errors.Is(err, ErrTxGasLimitTooHigh) {
		t.Errorf("have error %v, want %v", err, ErrTxGasLimitTooHigh)
	}
	// Calls may use more gas
	statedb, _ := state.New(types.EmptyRootHash, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
	header := &types.Header{Number: big.NewInt(fork), Difficulty: big.NewInt(1), GasLimit: params.MinGasLimit, BaseFee: new(big.Int)}
	evm := vm.NewEVM(NewEVMBlockContext(header, nil, &common.Address{}), vm.TxContext{GasPrice: new(big.Int)}, statedb, config, vm.Config{NoBaseFee: true})
	for _, call := range []bool{true, false} {
		msg := &Message{
			To: &common.Address{0xaa}, Value: new(big.Int), GasLimit: params.MaxTxGas + 1, SkipAccountChecks: call,
			GasPrice: new(big.Int), GasFeeCap: new(big.Int), GasTipCap: new(big.Int),
		}
		if _, err := ApplyMessage(evm, msg, new(GasPool).AddGas(params.MinGasLimit)); (err == nil) != call {
			t.Errorf("call %v: have error %v", call, err)
		}
	}
}

// Tests the minimum price of transaction data around the Hecate block (EIP-7623).
func TestHecateFloorDataGas(t *testing.T) {
	const fork = 2
	var (
		key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		sender  = crypto.PubkeyToAddress(key.PublicKey)
		burner  = common.HexToAddress("0xb1") // Uses gas for 100 storage writes
		cleaner = common.HexToAddress("0xb2") // Clears a storage slot, which gives a refund
		config  = hecateTestConfig(fork)
		signer  = types.LatestSigner(config)
		engine  = ethash.NewFaker()
	)
	var burn []byte
	for i := byte(1); i <= 100; i++ {
		burn = append(burn, byte(vm.PUSH1), 1, byte(vm.PUSH1), i, byte(vm.SSTORE))
	}
	gspec := &Genesis{
		Config:   config,
		GasLimit: params.MinGasLimit,
		BaseFee:  big.NewInt(params.InitialBaseFee),
		Alloc: GenesisAlloc{
			sender: {Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))},
			burner: {Balance: new(big.Int), Code: burn},
			cleaner: {
				Balance: new(big.Int),
				Code:    []byte{byte(vm.PUSH1), 0, byte(vm.PUSH1), byte(vm.NUMBER), byte(vm.SSTORE), byte(vm.PUSH1), 0, byte(vm.NUMBER), byte(vm.SSTORE)},
				Storage: map[common.Hash]common.Hash{{31: 1}: {31: 1}, {31: 2}: {31: 1}},
			},
		},
	}
	// 1000 zero and 500 non-zero bytes
	data := append(make([]byte, 1000), bytes.Repeat([]byte{1}, 500)...)
	const (
		intrinsic = 21000 + 1000*4 + 500*16
		minimum   = 21000 + (1000+500*4)*10
	)
	generate := func(blocks int, gas uint64) (receipts []types.Receipts, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = r.(error)
			}
		}()
		var nonce uint64
		_, bs, receipts := GenerateChainWithGenesis(gspec, engine, blocks, func(i int, b *BlockGen) {
			gas := gas
			if i == 0 {
				gas = intrinsic // Enough before the fork
			}
			for _, tx := range []types.LegacyTx{
				{To: &common.Address{0xaa}, Gas: gas},
				{To: &burner, Gas: 5_000_000},
				{To: &cleaner, Gas: 5_000_000},
			} {
				tx.Nonce, tx.GasPrice, tx.Data = nonce, big.NewInt(200*params.GWei), data
				b.AddTx(types.MustSignNewTx(key, signer, &tx))
				nonce++
			}
		})
		chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, gspec, nil, engine, vm.Config{}, nil, nil)
		if err != nil {
			return nil, err
		}
		defer chain.Stop()
		_, err = chain.InsertChain(bs)

		// The sender pays exactly for the gas used
		statedb, _ := chain.State()
		paid := new(big.Int)
		for _, block := range receipts {
			for _, r := range block {
				paid.Add(paid, new(big.Int).Mul(new(big.Int).SetUint64(r.GasUsed), big.NewInt(200*params.GWei)))
			}
		}
		if have, want := statedb.GetBalance(sender), new(big.Int).Sub(gspec.Alloc[sender].Balance, paid); have.Cmp(want) != 0 {
			t.Errorf("sender balance %v, want %v", have, want)
		}
		return receipts, err
	}
	receipts, err := generate(2, minimum)
	if err != nil {
		t.Fatal(err)
	}
	before, after := receipts[0], receipts[1]
	if have := before[0].GasUsed; have != intrinsic {
		t.Errorf("transfer before fork: gas used %d, want %d", have, intrinsic)
	}
	if have := after[0].GasUsed; have != minimum {
		t.Errorf("transfer after fork: gas used %d, want %d", have, minimum)
	}
	// Transactions which use more gas for execution don't pay extra
	if have := after[1].GasUsed; have <= minimum || have >= 3_000_000 {
		t.Errorf("burner: gas used %d", have)
	}
	// Refunds don't lower the price below the minimum
	if have := before[2].GasUsed; have >= minimum {
		t.Errorf("refund before fork: gas used %d, want less than %d", have, minimum)
	}
	if have := after[2].GasUsed; have != minimum {
		t.Errorf("refund after fork: gas used %d, want %d", have, minimum)
	}
	// The gas limit has to cover the minimum
	if _, err := generate(2, minimum-1); !errors.Is(err, ErrFloorDataGas) {
		t.Errorf("have error %v, want %v", err, ErrFloorDataGas)
	}
}

// Tests that the hashes of previous blocks are available in the history contract
// from the Hecate block on (EIP-2935).
func TestHecateBlockHashHistory(t *testing.T) {
	const fork, head = 3, 8
	var (
		config = hecateTestConfig(fork)
		engine = ethash.NewFaker()
		gspec  = &Genesis{Config: config, GasLimit: params.MinGasLimit, BaseFee: big.NewInt(params.InitialBaseFee)}
		addr   = params.HistoryStorageAddress
	)
	_, blocks, _ := GenerateChainWithGenesis(gspec, engine, head, nil)
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, gspec, nil, engine, vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.Stop()
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatal(err)
	}
	statedb, _ := chain.StateAt(chain.GetHeaderByNumber(fork - 1).Root)
	if statedb.Exist(addr) {
		t.Error("contract exists before the fork")
	}
	statedb, _ = chain.State()
	if !bytes.Equal(statedb.GetCode(addr), params.HistoryStorageCode) || statedb.GetNonce(addr) != 1 {
		t.Error("contract missing after the fork")
	}
	// get calls the contract in the context of the given block
	get := func(statedb *state.StateDB, number int64, input []byte) ([]byte, error) {
		header := &types.Header{Number: big.NewInt(number), Difficulty: big.NewInt(1), BaseFee: new(big.Int)}
		evm := vm.NewEVM(NewEVMBlockContext(header, nil, &common.Address{}), vm.TxContext{GasPrice: new(big.Int)}, statedb, config, vm.Config{})
		ret, _, err := evm.StaticCall(vm.AccountRef(common.Address{0xaa}), addr, input, 100_000)
		return ret, err
	}
	word := func(n int64) []byte { return common.BigToHash(big.NewInt(n)).Bytes() }
	for n := int64(0); n < head; n++ {
		want := common.Hash{} // Hashes before the parent of the fork block are not available
		if n >= fork-1 {
			want = chain.GetHeaderByNumber(uint64(n)).Hash()
		}
		if have, err := get(statedb, head, word(n)); err != nil || !bytes.Equal(have, want[:]) {
			t.Errorf("hash of block %d: have %x (error %v), want %x", n, have, err, want)
		}
	}
	for _, input := range [][]byte{word(head), word(head + 1), nil, word(1)[1:]} {
		if have, err := get(statedb, head, input); !errors.Is(err, vm.ErrExecutionReverted) {
			t.Errorf("input %x: have %x, error %v", input, have, err)
		}
	}
	// Going around the buffer has the same result as calls by the system address,
	// which is what the EIP describes.
	var (
		direct, _ = state.New(types.EmptyRootHash, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
		called, _ = state.New(types.EmptyRootHash, state.NewDatabase(rawdb.NewMemoryDatabase()), nil)
		system    = common.HexToAddress("0xfffffffffffffffffffffffffffffffffffffffe")
		hash      = func(n int64) common.Hash { return crypto.Keccak256Hash(word(n)) }
	)
	called.SetCode(addr, params.HistoryStorageCode)
	called.SetNonce(addr, 1)
	const first, last = 8_100_000, 8_100_000 + params.HistoryServeWindow + 10
	for n := int64(first); n <= last; n++ {
		header := &types.Header{Number: big.NewInt(n), ParentHash: hash(n - 1), Difficulty: big.NewInt(1), BaseFee: new(big.Int)}
		misc.StoreParentHash(config, header, direct)

		evm := vm.NewEVM(NewEVMBlockContext(header, nil, &common.Address{}), vm.TxContext{GasPrice: new(big.Int)}, called, config, vm.Config{})
		called.AddAddressToAccessList(addr)
		if _, _, err := evm.Call(vm.AccountRef(system), addr, hash(n-1).Bytes(), 30_000_000, new(big.Int)); err != nil {
			t.Fatal(err)
		}
		called.IntermediateRoot(true) // like at the end of a block
	}
	if have, want := direct.IntermediateRoot(true), called.IntermediateRoot(true); have != want {
		t.Errorf("state root %x, want %x", have, want)
	}
	oldest := int64(last - params.HistoryServeWindow)
	for _, n := range []int64{oldest, last - 1} {
		if have, err := get(direct, last, word(n)); err != nil || common.BytesToHash(have) != hash(n) {
			t.Errorf("hash of block %d: have %x, error %v", n, have, err)
		}
	}
	if _, err := get(direct, last, word(oldest-1)); !errors.Is(err, vm.ErrExecutionReverted) {
		t.Errorf("hash outside of the window: error %v", err)
	}
}

// Tests the balances of the miners and of the uncle miners across the Rise and Hecate forks and the
// halvings. The amounts are written out, so that this does not repeat the calculation of the engine.
func TestHecateRewardBalances(t *testing.T) {
	const (
		rise   = 3
		hecate = 8
	)
	// The real interval of 12,614,400 blocks is too long to generate, see TestBlockReward for it
	defer func(old *big.Int) { ethash.HecateBlockRewardHalvedBlocks = old }(ethash.HecateBlockRewardHalvedBlocks)
	ethash.HecateBlockRewardHalvedBlocks = big.NewInt(5) // the 5 blocks of Rise count as 2 of them

	type uncle struct {
		number int64
		reward int64 // in 1/1000 of a coin
	}
	blocks := []struct {
		reward int64 // of the miner of the block, in 1/1000 of a coin
		uncles []uncle
	}{
		1:  {reward: 832_000},
		2:  {reward: 832_000},
		3:  {reward: 40_000 + 1_250, uncles: []uncle{{2, 35_000}}}, // Rise, with an uncle from before
		4:  {reward: 40_000},
		5:  {reward: 40_000},
		6:  {reward: 40_000},
		7:  {reward: 40_000 + 1_250, uncles: []uncle{{6, 35_000}}}, // the last one before Hecate
		8:  {reward: 80_000 + 2_500, uncles: []uncle{{7, 70_000}}}, // Hecate, with an uncle from before
		9:  {reward: 80_000},
		10: {reward: 80_000 + 5_000, uncles: []uncle{{9, 70_000}, {8, 60_000}}},
		11: {reward: 40_000 + 1_250, uncles: []uncle{{10, 35_000}}}, // first halving, with an uncle from before
		12: {reward: 40_000 + 1_250, uncles: []uncle{{11, 35_000}}},
		13: {reward: 40_000},
		14: {reward: 40_000},
		15: {reward: 40_000},
		16: {reward: 20_000 + 625, uncles: []uncle{{10, 5_000}}}, // second halving, with the oldest possible uncle
		17: {reward: 20_000},
		18: {reward: 20_000},
	}
	config := hecateTestConfig(hecate)
	config.RiseBlock = big.NewInt(rise)
	var (
		engine = ethash.NewFaker()
		gspec  = &Genesis{Config: config, BaseFee: big.NewInt(params.InitialBaseFee)}
		want   = make(map[common.Address]*big.Int)
		coins  = func(milli int64) *big.Int { return new(big.Int).Mul(big.NewInt(milli), big.NewInt(1e15)) }
	)
	_, chain, _ := GenerateChainWithGenesis(gspec, engine, len(blocks)-1, func(i int, b *BlockGen) {
		// Everybody has an own address
		number := b.Number().Int64()
		miner := common.BigToAddress(big.NewInt(0x10000 + number))
		b.SetCoinbase(miner)
		want[miner] = coins(blocks[number].reward)

		for j, u := range blocks[number].uncles {
			addr := common.BigToAddress(big.NewInt(0x20000 + number*0x10 + int64(j)))
			want[addr] = coins(u.reward)
			b.AddUncle(&types.Header{
				ParentHash: b.PrevBlock(int(u.number) - 2).Hash(), // index 0 is block 1
				Number:     big.NewInt(u.number),
				Coinbase:   addr,
			})
		}
	})
	bc, err := NewBlockChain(rawdb.NewMemoryDatabase(), nil, gspec, nil, engine, vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Stop()
	if n, err := bc.InsertChain(chain); err != nil {
		t.Fatalf("block %d: %v", chain[n].NumberU64(), err)
	}
	state, err := bc.State()
	if err != nil {
		t.Fatal(err)
	}
	for addr, balance := range want {
		if have := state.GetBalance(addr); have.Cmp(balance) != 0 {
			t.Errorf("balance of %v is %v, want %v", addr, have, balance)
		}
	}
	if len(want) != 18+8 {
		t.Errorf("%d accounts were checked, want 26", len(want))
	}
	// Nobody else got anything. The only other account is the contract with the block hashes.
	want[params.HistoryStorageAddress] = new(big.Int)
	if have := state.GetBalance(params.HistoryStorageAddress); have.Sign() != 0 {
		t.Errorf("the contract with the block hashes has got %v", have)
	}
	accounts, err := bc.StateCache().OpenTrie(bc.CurrentBlock().Root)
	if err != nil {
		t.Fatal(err)
	}
	count, it := 0, trie.NewIterator(accounts.NodeIterator(nil))
	for it.Next() {
		count++
	}
	if it.Err != nil || count != len(want) {
		t.Errorf("the state has %d accounts, want %d (%v)", count, len(want), it.Err)
	}
}
