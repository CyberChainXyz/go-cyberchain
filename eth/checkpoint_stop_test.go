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

package eth

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/checkpoints"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
)

type textRecords []string

func (r textRecords) LookupTXT(context.Context, string) ([]string, error) { return r, nil }

// While a node follows a checkpoint it may have to execute many blocks. Stopping the node has to end
// this work first, instead of waiting for it.
func TestStopWhileFollowingCheckpoint(t *testing.T) {
	genesis := &core.Genesis{Config: params.TestChainConfig, BaseFee: big.NewInt(params.InitialBaseFee)}
	engine := ethash.NewFaker()
	db, first, _ := core.GenerateChainWithGenesis(genesis, engine, 10, nil)
	branch := func(id byte, n int) []*types.Block {
		blocks, _ := core.GenerateChain(genesis.Config, first[9], engine, db, n, func(i int, b *core.BlockGen) { b.SetCoinbase(common.Address{id}) })
		return blocks
	}
	own, signed, work := branch(1, 10), branch(2, 1)[0], branch(3, 1000)

	key, _ := crypto.GenerateKey()
	record, err := checkpoints.SignRecord(genesis.ToBlock().Hash(), core.Checkpoint{Number: signed.NumberU64(), Hash: signed.Hash()}, key)
	if err != nil {
		t.Fatal(err)
	}
	stack, err := node.New(&node.Config{P2P: p2p.Config{ListenAddr: "127.0.0.1:0", NoDiscovery: true, MaxPeers: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	config := ethconfig.Defaults
	config.Genesis, config.NetworkId, config.SyncMode = genesis, 1337, downloader.FullSync
	config.Ethash = ethash.Config{PowMode: ethash.ModeFake}
	config.TxPool.Journal, config.TrieCleanCacheJournal = "", ""
	config.TrieCleanCache, config.TrieDirtyCache, config.SnapshotCache = 16, 16, 16
	config.Checkpoints = checkpoints.Config{
		Signers:   &params.CheckpointSigners{Signers: []common.Address{crypto.PubkeyToAddress(key.PublicKey)}, Domains: []string{"example"}, Threshold: 1},
		Resolvers: []checkpoints.Resolver{textRecords{record}},
	}
	service, err := New(stack, &config)
	if err != nil {
		t.Fatal(err)
	}
	chain := service.BlockChain()
	if _, err := chain.InsertChain(append(first, own...)); err != nil {
		t.Fatal(err)
	}
	// The service is inside of StopSync until the chain refuses more blocks, or for some seconds
	started, stopped := make(chan struct{}), false
	service.checkpoints.StopSync = func() {
		close(started)
		for _, b := range work {
			if chain.InsertChain(types.Blocks{b}); !chain.HasBlock(b.Hash(), b.NumberU64()) {
				stopped = true
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := stack.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the checkpoint was not followed")
	}
	stack.Close()
	if !stopped {
		t.Fatal("the node has waited for the work instead of stopping it")
	}
}
