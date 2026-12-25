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
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

type checkpointTest struct {
	*testing.T
	gspec  *Genesis
	db     ethdb.Database
	chain  *BlockChain
	common []*types.Block // the blocks both chains share
	honest []*types.Block
	attack []*types.Block // has fewer blocks per second but more work
}

func at(b *types.Block) Checkpoint { return Checkpoint{Number: b.NumberU64(), Hash: b.Hash()} }

func newCheckpointTest(t *testing.T, shared, honest, attack int) *checkpointTest {
	gspec := &Genesis{Config: params.TestChainConfig, BaseFee: big.NewInt(params.InitialBaseFee)}
	engine := ethash.NewFaker()
	genDb, base, _ := GenerateChainWithGenesis(gspec, engine, shared, nil)
	parent := gspec.ToBlock()
	if shared > 0 {
		parent = base[shared-1]
	}
	make := func(n int, extra byte, offset int64) []*types.Block {
		blocks, _ := GenerateChain(gspec.Config, parent, engine, genDb, n, func(i int, b *BlockGen) {
			b.SetCoinbase(common.Address{extra})
			b.OffsetTime(offset)
		})
		return blocks
	}
	db := rawdb.NewMemoryDatabase()
	chain, err := NewBlockChain(db, nil, gspec, nil, engine, vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Stop)
	ct := &checkpointTest{t, gspec, db, chain, base, make(honest, 1, 0), make(attack, 2, -9)}
	if shared > 0 {
		ct.insert(base, nil)
	}
	return ct
}

func (t *checkpointTest) insert(blocks []*types.Block, want error) {
	t.Helper()
	if _, err := t.chain.InsertChain(blocks); !errors.Is(err, want) {
		t.Fatalf("insert: got error %v, want %v", err, want)
	}
}

func (t *checkpointTest) add(b *types.Block, want error) {
	t.Helper()
	if err := t.chain.AddCheckpoint(at(b)); !errors.Is(err, want) {
		t.Fatalf("checkpoint: got error %v, want %v", err, want)
	}
}

func (t *checkpointTest) head(want *types.Block) {
	t.Helper()
	full, header := t.chain.CurrentBlock(), t.chain.CurrentHeader()
	if full.Hash() != want.Hash() || header.Hash() != want.Hash() {
		t.Fatalf("head is %d %x (header %d), want %d %x", full.Number, full.Hash(), header.Number, want.Number(), want.Hash())
	}
	for b := want; b.NumberU64() > 0; b = t.chain.GetBlock(b.ParentHash(), b.NumberU64()-1) {
		if t.chain.GetCanonicalHash(b.NumberU64()) != b.Hash() {
			t.Fatalf("block %d is not canonical", b.NumberU64())
		}
	}
	if hash := t.chain.GetCanonicalHash(want.NumberU64() + 1); hash != (common.Hash{}) {
		t.Fatal("canonical block above the head")
	}
	if _, err := t.chain.StateAt(full.Root); err != nil {
		t.Fatal(err)
	}
}

func last(b []*types.Block) *types.Block { return b[len(b)-1] }

// Without a checkpoint the chain with more work wins. This shows that the test chains are right.
func TestCheckpointNone(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 40)
	c.insert(c.honest, nil)
	c.insert(c.attack, nil)
	c.head(last(c.attack))
}

// A longer chain that parts below the checkpoint is refused, however it arrives.
func TestCheckpointRefusesReorg(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 60)
	c.insert(c.honest, nil)
	c.add(c.honest[9], nil)
	c.insert(c.attack, ErrCheckpointMismatch)
	c.head(last(c.honest))
	for _, b := range c.attack {
		c.chain.InsertChain([]*types.Block{b})
	}
	c.head(last(c.honest))

	headers := []*types.Header{}
	for _, b := range c.attack {
		headers = append(headers, b.Header())
	}
	if _, err := c.chain.InsertHeaderChain(headers, 1); !errors.Is(err, ErrCheckpointMismatch) {
		t.Fatal("headers were accepted", err)
	}
	c.head(last(c.honest))
}

// The same with a chain so long that the state of the common block is gone.
func TestCheckpointRefusesDeepReorg(t *testing.T) {
	c := newCheckpointTest(t, 10, 2*TriesInMemory, 3*TriesInMemory)
	c.insert(c.honest, nil)
	c.add(c.honest[20], nil)
	c.insert(c.attack, ErrCheckpointMismatch)
	c.head(last(c.honest))
}

// Reorgs above the checkpoint are normal.
func TestCheckpointAllowsReorgAbove(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 40)
	c.insert(c.honest, nil)
	c.add(last(c.common), nil)
	c.insert(c.attack, nil)
	c.head(last(c.attack))
}

// A chain with more work but too short to reach the checkpoint must not win either.
func TestCheckpointRefusesShortHeavyChain(t *testing.T) {
	c := newCheckpointTest(t, 0, 200, 199)
	c.insert(c.honest, nil)
	c.add(last(c.honest), nil)
	sum := new(big.Int)
	for _, b := range c.attack {
		sum.Add(sum, b.Difficulty())
	}
	sum.Add(sum, c.gspec.ToBlock().Difficulty())
	if own := c.chain.GetTd(last(c.honest).Hash(), last(c.honest).NumberU64()); sum.Cmp(own) <= 0 {
		t.Skip("the test chain has not enough work")
	}
	c.insert(c.attack, ErrCheckpointMismatch)
	c.head(last(c.honest))
}

// A new node that knows the checkpoint before the blocks takes only the right chain.
func TestCheckpointDuringSync(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 60)
	c.add(c.honest[19], nil)
	c.insert(c.attack[:9], nil) // not at the checkpoint yet, nobody can know
	c.insert(c.attack[9:], ErrCheckpointMismatch)
	if n := c.chain.CurrentBlock().Number.Uint64(); n >= c.honest[19].NumberU64() {
		t.Fatal("passed the checkpoint with the wrong chain", n)
	}
	c.insert(c.honest, nil)
	c.head(last(c.honest))
}

// The node is on the wrong chain when the checkpoint arrives and knows the blocks of the right one.
func TestFollowCheckpointKnown(t *testing.T) {
	for _, n := range []int{40, 2 * TriesInMemory} {
		c := newCheckpointTest(t, 10, n, n+20)
		c.insert(c.honest, nil)
		c.insert(c.attack, nil)
		c.head(last(c.attack))
		c.add(c.honest[9], nil)
		if s := c.chain.CheckpointState(at(c.honest[9])); s != CheckpointMissed {
			t.Fatal("wrong state", s)
		}
		if err := c.chain.FollowCheckpoint(10); !errors.Is(err, ErrCheckpointTooDeep) {
			t.Fatal("limit ignored", err)
		}
		c.head(last(c.attack))
		if err := c.chain.FollowCheckpoint(1000); err != nil {
			t.Fatal(err)
		}
		c.head(last(c.honest))
		c.chain.InsertChain(c.attack) // may stop early without an error, because the blocks are known
		c.head(last(c.honest))
	}
}

// The node does not know the right chain. It goes back to the last good checkpoint and syncs.
func TestFollowCheckpointUnknown(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 40)
	c.insert(c.attack, nil)
	c.add(c.honest[9], nil)
	if err := c.chain.FollowCheckpoint(1000); !errors.Is(err, ErrCheckpointTooDeep) {
		t.Fatal("went back without knowing how far", err)
	}
	c.head(last(c.attack))

	c.chain.SetCheckpoints(nil)
	c.add(last(c.common), nil)
	c.add(c.honest[9], nil)
	if err := c.chain.FollowCheckpoint(1000); err != nil {
		t.Fatal(err)
	}
	c.head(last(c.common))
	c.insert(c.attack[:9], nil)
	c.insert(c.attack[9:], ErrCheckpointMismatch)
	c.insert(c.honest, nil)
	c.head(last(c.honest))
}

func TestCheckpointConflicts(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 40)
	c.insert(c.honest, nil)
	c.insert(c.attack[:20], nil)
	c.add(c.honest[4], nil)
	c.add(c.honest[4], nil)
	c.add(c.attack[4], ErrCheckpointConflict)
	c.add(c.attack[9], ErrCheckpointConflict)
	c.add(last(c.common), nil) // older, no effect
	if list := c.chain.Checkpoints(); len(list) != 1 || list[0] != at(c.honest[4]) {
		t.Fatal("wrong list", list)
	}
	// An unknown block that turns out to be on another chain: nothing after it is accepted
	c.add(c.attack[29], nil)
	c.insert(c.attack[20:], ErrCheckpointMismatch)
	c.head(last(c.honest))
}

func TestCheckpointsStored(t *testing.T) {
	c := newCheckpointTest(t, 10, 30, 1)
	c.insert(c.honest, nil)
	for _, b := range c.honest[:checkpointsKept+5] {
		c.add(b, nil)
	}
	list := rawdb.ReadCheckpoints(c.db)
	if len(list) != checkpointsKept || list[checkpointsKept-1] != at(c.honest[checkpointsKept+4]) || list[0] != at(c.honest[5]) {
		t.Fatal("wrong list", list)
	}
}

// The state of the last common block is gone. The node still drops only the blocks above it.
func TestFollowCheckpointWithoutState(t *testing.T) {
	c := newCheckpointTest(t, 2*TriesInMemory, 2*TriesInMemory, 2*TriesInMemory)
	c.insert(c.attack, nil)
	if c.chain.HasState(last(c.common).Root()) {
		t.Fatal("the state still exists, the test means nothing")
	}
	c.add(last(c.common), nil)
	c.add(c.honest[9], nil)
	if err := c.chain.FollowCheckpoint(1000); err != nil {
		t.Fatal(err)
	}
	c.head(last(c.common))
	c.insert(c.honest, nil)
	c.head(last(c.honest))
}

// A chain with more work ends just below the checkpoint, and the right chain is known already. The
// node must not stay there.
func TestCheckpointStuckBelow(t *testing.T) {
	for _, known := range []bool{true, false} {
		c := newCheckpointTest(t, 10, 200, 189)
		cp := c.honest[189]
		if known {
			c.insert(c.attack, nil)
			c.insert(c.honest[:195], nil)
			c.head(last(c.attack)) // it has more work, otherwise the test means nothing
			c.add(cp, nil)
		} else {
			c.add(cp, nil)
			c.insert(c.attack, nil)
			c.head(last(c.attack))
			if s := c.chain.CheckpointState(at(cp)); s != CheckpointAhead {
				t.Fatal("wrong state of an unknown block", s)
			}
			if err := c.chain.FollowCheckpoint(1000); err != nil {
				t.Fatal(err)
			}
			c.insert(c.honest[:189], nil)
			c.head(last(c.attack)) // still nothing that shows which one is right
			c.insert(c.honest[189:195], nil)
			c.head(c.honest[194])
		}
		if known {
			if s := c.chain.CheckpointState(at(cp)); s != CheckpointMissed {
				t.Fatal("wrong state", s)
			}
			if err := c.chain.FollowCheckpoint(10); !errors.Is(err, ErrCheckpointTooDeep) {
				t.Fatal("limit ignored", err)
			}
			if err := c.chain.FollowCheckpoint(1000); err != nil {
				t.Fatal(err)
			}
			c.head(c.honest[194])
		}
		c.chain.InsertChain(c.attack)
		c.head(c.honest[194])
		c.insert(c.honest[195:], nil)
		c.head(last(c.honest))
	}
}

// The same, but more blocks would be dropped than a node may do on its own.
func TestCheckpointStuckTooDeep(t *testing.T) {
	c := newCheckpointTest(t, 10, MaxCheckpointDrop+20, MaxCheckpointDrop+1)
	cp := c.honest[MaxCheckpointDrop+1]
	c.add(cp, nil)
	c.insert(c.attack, nil)
	c.insert(c.honest, nil)
	c.head(last(c.attack))
	if err := c.chain.FollowCheckpoint(MaxCheckpointDrop); !errors.Is(err, ErrCheckpointTooDeep) {
		t.Fatal("not reported", err)
	}
	c.head(last(c.attack))
}

// Restoring an old state must not mean to execute a large part of the chain.
func TestFollowCheckpointReplayLimit(t *testing.T) {
	defer func(old uint64) { maxCheckpointReplay = old }(maxCheckpointReplay)
	for _, known := range []bool{false, true} {
		c := newCheckpointTest(t, 2*TriesInMemory, 2*TriesInMemory, 2*TriesInMemory+20)
		c.insert(c.attack, nil)
		if known { // stored without a state, because it has less work
			c.insert(c.honest, nil)
			if c.chain.HasState(last(c.honest).Root()) {
				t.Fatal("the state exists, the test means nothing")
			}
		}
		c.add(last(c.common), nil)
		c.add(c.honest[9], nil)
		refused := func(why string) {
			t.Helper()
			if err := c.chain.FollowCheckpoint(1000); err == nil {
				t.Fatal("executed the old blocks", why)
			}
			c.head(last(c.attack))
		}
		maxCheckpointReplay = TriesInMemory
		refused("beyond the limit")
		maxCheckpointReplay = 100 * TriesInMemory

		rawdb.WriteLastPivotNumber(c.db, 2*TriesInMemory+5)
		refused("below the pivot of the snap sync")
		rawdb.WriteLastPivotNumber(c.db, 0)

		c.chain.StopInsert()
		refused("although the node is stopping")
		c.chain.procInterrupt.Store(false)

		if err := c.chain.FollowCheckpoint(1000); err != nil {
			t.Fatal(err)
		}
		c.insert(c.honest, nil)
		c.head(last(c.honest))
	}
}
