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

package checkpoints_test

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/checkpoints"
	"github.com/ethereum/go-ethereum/eth/downloader"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// dns has the records of all signers under one name. It can be blocked for some nodes.
type dns struct {
	mu      sync.Mutex
	records []string
}

type access struct {
	*dns
	blocked bool
}

func (a *access) LookupTXT(context.Context, string) ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.blocked {
		return nil, errors.New("blocked")
	}
	return append([]string(nil), a.records...), nil
}

func (a *access) block(b bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.blocked = b
}

type network struct {
	*testing.T
	genesis *core.Genesis
	keys    []*ecdsa.PrivateKey
	signers params.CheckpointSigners
	dns     *dns
	common  []*types.Block
	honest  []*types.Block
	attack  []*types.Block // parts from the honest chain after the common blocks and has more work
}

type testNode struct {
	*network
	*eth.Ethereum
	stack *node.Node
	dns   *access
}

func newNetwork(t *testing.T, shared, honest, attack int) *network {
	n := &network{T: t, dns: new(dns), signers: params.CheckpointSigners{Domains: []string{"checkpoint.example"}, Threshold: 3}}
	for i := 0; i < 4; i++ {
		key, _ := crypto.GenerateKey()
		n.keys = append(n.keys, key)
		n.signers.Signers = append(n.signers.Signers, crypto.PubkeyToAddress(key.PublicKey))
	}
	config := *params.TestChainConfig
	n.genesis = &core.Genesis{Config: &config, BaseFee: big.NewInt(params.InitialBaseFee), Timestamp: uint64(time.Now().Unix()) - 10*uint64(shared+honest+attack)}
	engine := ethash.NewFaker()
	db, blocks, _ := core.GenerateChainWithGenesis(n.genesis, engine, shared, nil)
	n.common = blocks
	branch := func(length int, id byte, offset int64) []*types.Block {
		out, _ := core.GenerateChain(n.genesis.Config, blocks[shared-1], engine, db, length, func(i int, b *core.BlockGen) {
			b.SetCoinbase(common.Address{id})
			b.OffsetTime(offset)
		})
		return out
	}
	n.honest, n.attack = branch(honest, 1, 0), branch(attack, 2, -9)
	return n
}

func (n *network) start(mode checkpoints.Mode, sync downloader.SyncMode, blocked bool, blocks ...[]*types.Block) *testNode {
	n.Helper()
	stack, err := node.New(&node.Config{P2P: p2p.Config{ListenAddr: "127.0.0.1:0", NoDiscovery: true, MaxPeers: 25}})
	if err != nil {
		n.Fatal(err)
	}
	a := &access{n.dns, blocked}
	config := ethconfig.Defaults
	config.Genesis, config.NetworkId, config.SyncMode = n.genesis, 1337, sync
	config.Ethash = ethash.Config{PowMode: ethash.ModeFake}
	config.TxPool.Journal, config.TrieCleanCacheJournal = "", ""
	config.TrieCleanCache, config.TrieDirtyCache, config.SnapshotCache = 16, 16, 16
	config.Checkpoints = checkpoints.Config{Mode: mode, Signers: &n.signers, Resolvers: []checkpoints.Resolver{a}, Interval: 200 * time.Millisecond}
	service, err := eth.New(stack, &config)
	if err != nil {
		n.Fatal(err)
	}
	n.Cleanup(func() { stack.Close() })
	tn := &testNode{n, service, stack, a}
	for _, b := range blocks {
		if _, err := service.BlockChain().InsertChain(b); err != nil {
			n.Fatal(err)
		}
	}
	if err := stack.Start(); err != nil {
		n.Fatal(err)
	}
	return tn
}

func (n *testNode) connect(to *testNode) { n.stack.Server().AddPeer(to.stack.Server().Self()) }

func (n *testNode) connected(to *testNode) bool {
	for _, p := range n.stack.Server().Peers() {
		if p.ID() == to.stack.Server().Self().ID() {
			return true
		}
	}
	return false
}

// mine adds a block and sends it to the peers.
func (n *testNode) mine(b *types.Block) {
	n.Helper()
	if _, err := n.BlockChain().InsertChain(types.Blocks{b}); err != nil {
		n.Fatal(err)
	}
	n.EventMux().Post(core.NewMinedBlockEvent{Block: b})
}

// sign publishes a checkpoint.
func (n *network) sign(b *types.Block) {
	n.dns.mu.Lock()
	defer n.dns.mu.Unlock()
	for _, key := range n.keys[:n.signers.Threshold] {
		text, err := checkpoints.SignRecord(n.genesis.ToBlock().Hash(), core.Checkpoint{Number: b.NumberU64(), Hash: b.Hash()}, key)
		if err != nil {
			n.Fatal(err)
		}
		n.dns.records = append(n.dns.records, text)
	}
}

func (n *network) wait(what string, ok func() bool) {
	n.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	n.Fatal("waited in vain:", what)
}

func (n *testNode) at(b *types.Block) func() bool {
	return func() bool { return n.BlockChain().CurrentBlock().Hash() == b.Hash() }
}

func (n *testNode) final(b *types.Block) func() bool {
	return func() bool {
		h, err := n.APIBackend.HeaderByNumber(context.Background(), rpc.FinalizedBlockNumber)
		return err == nil && h.Hash() == b.Hash()
	}
}

// stays fails if the node leaves the honest chain within some seconds.
func (n *testNode) stays() {
	n.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		head := n.BlockChain().CurrentBlock()
		if i := head.Number.Uint64() - n.honest[0].NumberU64(); i >= uint64(len(n.honest)) || n.honest[i].Hash() != head.Hash() {
			n.Fatal("the node left the honest chain at", head.Number)
		}
	}
}

func end(b []*types.Block) *types.Block { return b[len(b)-1] }

// Somebody publishes a longer chain that was mined in secret.
func TestNetworkAttack(t *testing.T) {
	n := newNetwork(t, 100, 200, 260)
	a := n.start(checkpoints.Enforce, downloader.FullSync, false, n.common, n.honest[:190])
	b := n.start("", downloader.FullSync, false) // the default is to enforce
	if s, err := checkpoints.New(checkpoints.Config{}, a.BlockChain(), a.ChainDb()); s != nil || err != nil {
		t.Fatal("active without known signers", s, err)
	}
	old := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.honest[:190])
	if _, err := a.APIBackend.HeaderByNumber(context.Background(), rpc.FinalizedBlockNumber); err == nil {
		t.Fatal("finalized block without a checkpoint")
	}
	b.connect(a)
	n.wait("sync", b.at(n.honest[189]))
	n.sign(n.honest[49])
	n.wait("checkpoint on a", a.final(n.honest[49]))
	n.wait("checkpoint on b", b.final(n.honest[49]))

	evil := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.attack)
	for _, x := range []*testNode{a, b, old} {
		x.connect(evil) // not from both sides, they could refuse each other and wait before the next try
	}
	n.wait("a node without checkpoints follows the attack", old.at(end(n.attack)))
	b.stays()
	a.stays()

	// Life goes on
	for _, block := range n.honest[190:] {
		a.mine(block)
	}
	n.wait("new blocks", b.at(end(n.honest)))
	n.sign(n.honest[169])
	n.wait("next checkpoint", b.final(n.honest[169]))
	if status, err := eth.NewAdminAPI(b.Ethereum).Checkpoints(); err != nil || !status.OnChain || status.Number != n.honest[169].NumberU64() || status.Problem != "" {
		t.Fatal("wrong status", status, err)
	}
}

// New nodes meet the attacker first.
func TestNetworkNewNode(t *testing.T) {
	for _, mode := range []downloader.SyncMode{downloader.FullSync, downloader.SnapSync} {
		n := newNetwork(t, 100, 200, 260)
		n.sign(n.honest[49])
		a := n.start(checkpoints.Enforce, downloader.FullSync, false, n.common, n.honest)
		evil := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.attack)
		x := n.start(checkpoints.Enforce, mode, false)
		x.connect(evil)
		n.wait("checkpoint", func() bool { s, _ := eth.NewAdminAPI(x.Ethereum).Checkpoints(); return s.Number > 0 })
		time.Sleep(3 * time.Second)
		if head := x.BlockChain().CurrentHeader().Number.Uint64(); head >= n.honest[49].NumberU64() {
			t.Fatal("took the chain of the attacker", head)
		}
		x.connect(a)
		n.wait("sync with "+mode.String(), x.at(end(n.honest)))
		n.wait("finalized", x.final(n.honest[49]))
		x.stays()
	}
}

// A node was cut off from DNS and has followed the attacker. It comes back when DNS works again.
func TestNetworkRecovery(t *testing.T) {
	for _, known := range []bool{false, true} {
		n := newNetwork(t, 100, 200, 260)
		n.sign(n.common[89])
		first := [][]*types.Block{n.common}
		if known { // it has the blocks of the honest chain too
			first = append(first, n.honest)
		}
		x := n.start(checkpoints.Enforce, downloader.FullSync, false, first...)
		n.wait("first checkpoint", x.final(n.common[89]))
		x.dns.block(true)
		n.sign(n.honest[49])

		evil := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.attack)
		x.connect(evil)
		n.wait("the attack works without DNS", x.at(end(n.attack)))

		a := n.start(checkpoints.Enforce, downloader.FullSync, false, n.common, n.honest)
		x.connect(a)
		x.dns.block(false)
		n.wait("back on the honest chain", x.at(end(n.honest)))
		n.wait("finalized", x.final(n.honest[49]))
		x.stays()
	}
}

// The attacker has more work than the honest chain, but ends just below the checkpoint. So nothing
// shows that the chain is wrong, and the honest one has to be chosen with less work.
func TestNetworkStuckBelow(t *testing.T) {
	for _, mode := range []downloader.SyncMode{downloader.FullSync, downloader.SnapSync} {
		n := newNetwork(t, 100, 200, 189)
		n.sign(n.honest[189])
		a := n.start(checkpoints.Enforce, downloader.FullSync, false, n.common, n.honest[:195])
		evil := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.attack)
		td := func(x *testNode) *big.Int {
			head := x.BlockChain().CurrentBlock()
			return x.BlockChain().GetTd(head.Hash(), head.Number.Uint64())
		}
		if td(evil).Cmp(td(a)) <= 0 {
			t.Fatal("the attacker has not enough work, the test means nothing")
		}
		x := n.start(checkpoints.Enforce, mode, false)
		n.wait("checkpoint", func() bool { s, _ := eth.NewAdminAPI(x.Ethereum).Checkpoints(); return s.Number > 0 })
		x.connect(evil)
		n.wait("the attack", x.at(end(n.attack)))
		x.connect(a)
		n.wait("the honest chain with "+mode.String(), x.at(n.honest[194]))
		n.wait("finalized", x.final(n.honest[189]))
		x.stays()
	}
}

// With "warn" nothing changes for the chain.
func TestNetworkWarn(t *testing.T) {
	n := newNetwork(t, 100, 200, 260)
	x := n.start(checkpoints.Warn, downloader.FullSync, false, n.common, n.honest)
	n.sign(n.honest[49])
	evil := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.attack)
	x.connect(evil)
	n.wait("the chain with more work", x.at(end(n.attack)))
	n.wait("the problem is reported", func() bool {
		s, err := eth.NewAdminAPI(x.Ethereum).Checkpoints()
		return err == nil && s.Problem != "" && !s.OnChain
	})
	if _, err := x.APIBackend.HeaderByNumber(context.Background(), rpc.FinalizedBlockNumber); err == nil {
		t.Fatal("finalized block without enforcement")
	}
}

// From the end block on, only the work counts again.
func TestNetworkEnd(t *testing.T) {
	n := newNetwork(t, 100, 200, 260)
	n.signers.EndBlock = n.honest[99].NumberU64()
	x := n.start(checkpoints.Enforce, downloader.FullSync, false, n.common, n.honest[:99])
	n.sign(n.honest[49])
	n.wait("checkpoint", x.final(n.honest[49]))
	x.mine(n.honest[99])
	n.wait("the end", func() bool {
		_, err := eth.NewAdminAPI(x.Ethereum).Checkpoints()
		return err != nil
	})
	if _, err := x.APIBackend.HeaderByNumber(context.Background(), rpc.FinalizedBlockNumber); err == nil {
		t.Fatal("finalized block after the end")
	}
	if list := x.BlockChain().Checkpoints(); len(list) != 0 {
		t.Fatal("checkpoints are still enforced", list)
	}
	evil := n.start(checkpoints.Off, downloader.FullSync, false, n.common, n.attack)
	x.connect(evil)
	n.wait("the chain with more work", x.at(end(n.attack)))

	// The same after a restart
	if s, err := checkpoints.New(checkpoints.Config{Signers: &n.signers}, x.BlockChain(), x.ChainDb()); s != nil || err != nil {
		t.Fatal("active after the end", s, err)
	}
}
