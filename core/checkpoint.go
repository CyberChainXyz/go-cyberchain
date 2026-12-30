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
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

var (
	// ErrCheckpointMismatch is returned if a chain with more work can't be used, because it
	// does not contain a block that was signed as checkpoint.
	ErrCheckpointMismatch = errors.New("chain does not contain the checkpoint")

	// ErrCheckpointConflict is returned if a checkpoint contradicts an earlier one.
	ErrCheckpointConflict = errors.New("checkpoint contradicts an earlier one")

	// ErrCheckpointTooDeep is returned if switching to the chain of the checkpoint would drop
	// more blocks than allowed, or if it is unknown where the chains part.
	ErrCheckpointTooDeep = errors.New("chain parts too far below the checkpoint")
)

// Checkpoint is a block that has to be part of the canonical chain.
type Checkpoint = rawdb.Checkpoint

// checkpointsKept is the number of checkpoints that are enforced and stored. A single one would
// do as long as the signers are honest. The earlier ones protect against a wrong new one.
const checkpointsKept = 10

// MaxCheckpointDrop is the number of blocks that a node drops without asking to follow a checkpoint.
const MaxCheckpointDrop = 1000

// maxCheckpointReplay is the number of blocks that are executed again to restore an old state for a
// checkpoint. The chain can't be extended meanwhile. It is a variable for the tests.
var maxCheckpointReplay = uint64(100_000)

// SetCheckpoints makes the fork choice use the given checkpoints, with the lowest number first.
func (bc *BlockChain) SetCheckpoints(checkpoints []Checkpoint) {
	list := append([]Checkpoint(nil), checkpoints...)
	bc.checkpoints.Store(&list)
}

// Checkpoints returns the enforced checkpoints, with the lowest number first.
func (bc *BlockChain) Checkpoints() []Checkpoint {
	if list := bc.checkpoints.Load(); list != nil {
		return *list
	}
	return nil
}

// AddCheckpoint enforces a new checkpoint from now on. It does not change the head, even if the
// current chain does not contain the checkpoint. Use FollowCheckpoint for that.
func (bc *BlockChain) AddCheckpoint(cp Checkpoint) error {
	list := bc.Checkpoints()
	if len(list) > 0 {
		last := list[len(list)-1]
		if cp.Number < last.Number || cp == last {
			return nil
		}
		if cp.Number == last.Number {
			return ErrCheckpointConflict
		}
		// Only works if the block is known, otherwise no chain will satisfy both of them
		if header := bc.GetHeader(cp.Hash, cp.Number); header != nil && !bc.followsCheckpoints(header) {
			return ErrCheckpointConflict
		}
	}
	list = append(append([]Checkpoint(nil), list...), cp)
	if len(list) > checkpointsKept {
		list = list[len(list)-checkpointsKept:]
	}
	rawdb.WriteCheckpoints(bc.db, list)
	bc.SetCheckpoints(list)
	return nil
}

// followsCheckpoints returns whether the chain that ends with the given header may become the
// canonical one. It walks down to the canonical chain, or to the lowest checkpoint.
func (bc *BlockChain) followsCheckpoints(head *types.Header) bool {
	list := bc.Checkpoints()
	if len(list) == 0 {
		return true
	}
	var (
		header = head
		hash   = head.Hash()
		number = head.Number.Uint64()
		next   = len(list) - 1 // the highest checkpoint that was not compared yet
	)
	// A chain that ends below a checkpoint is fine during the sync, but it must not replace one
	// that has reached the checkpoint already.
	canonical := bc.GetCanonicalHash(number) == hash
	for ; next >= 0 && list[next].Number > number; next-- {
		if !canonical && bc.GetCanonicalHash(list[next].Number) == list[next].Hash {
			return false
		}
	}
	for next >= 0 {
		if bc.GetCanonicalHash(number) == hash {
			// Everything below is canonical too
			for ; next >= 0; next-- {
				if bc.GetCanonicalHash(list[next].Number) != list[next].Hash {
					return false
				}
			}
			return true
		}
		if list[next].Number == number {
			if list[next].Hash != hash {
				return false
			}
			next--
		}
		if header = bc.GetHeader(header.ParentHash, number-1); header == nil {
			log.Error("Missing header while comparing with checkpoints", "number", number-1)
			return false
		}
		hash, number = header.Hash(), number-1
	}
	return true
}

// prefersCheckpoint returns whether the chain that ends with extern has to replace the canonical one
// although it may have less work, because only extern contains the last checkpoint. Otherwise a chain
// with much work that ends just below the checkpoint would keep the node from ever reaching it.
func (bc *BlockChain) prefersCheckpoint(current, extern *types.Header) bool {
	list := bc.Checkpoints()
	if len(list) == 0 {
		return false
	}
	cp, number := list[len(list)-1], extern.Number.Uint64()
	if number < cp.Number || bc.GetCanonicalHash(cp.Number) == cp.Hash {
		return false
	}
	found, hash := false, extern.Hash()
	for header := extern; bc.GetCanonicalHash(number) != hash; hash, number = header.Hash(), number-1 {
		if number == cp.Number {
			if hash != cp.Hash {
				return false
			}
			found = true
		}
		if number+MaxCheckpointDrop <= current.Number.Uint64() {
			return false // too deep, the operator has to decide
		}
		if header = bc.GetHeader(header.ParentHash, number-1); header == nil {
			return false
		}
	}
	return found
}

// CheckpointState tells how the canonical chain relates to a checkpoint.
type CheckpointState int

const (
	CheckpointAhead   CheckpointState = iota // the chain has not reached the block yet
	CheckpointOnChain                        // the chain contains the block
	CheckpointMissed                         // the chain has another block at this height, or parts from the known chain of the checkpoint below it
)

// CheckpointState compares the canonical header chain with a checkpoint.
func (bc *BlockChain) CheckpointState(cp Checkpoint) CheckpointState {
	head := bc.CurrentHeader().Number.Uint64() // first, because the chain may grow meanwhile
	switch bc.GetCanonicalHash(cp.Number) {
	case cp.Hash:
		return CheckpointOnChain
	case common.Hash{}:
		if number, ok := bc.lastCommon(cp); ok && number < head {
			return CheckpointMissed
		}
		return CheckpointAhead
	default:
		return CheckpointMissed
	}
}

// lastCommon returns the number of the last canonical block on the chain of the checkpoint. It fails
// if the block of the checkpoint is not known.
func (bc *BlockChain) lastCommon(cp Checkpoint) (uint64, bool) {
	header := bc.GetHeader(cp.Hash, cp.Number)
	for header != nil && bc.GetCanonicalHash(header.Number.Uint64()) != header.Hash() {
		header = bc.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	}
	if header == nil {
		return 0, false
	}
	return header.Number.Uint64(), true
}

// FollowCheckpoint leaves the current chain if it does not contain the last checkpoint. If the
// blocks of the right chain are known, it becomes the canonical one. Otherwise the chain goes back
// to the last point that is known to be right, and the sync has to continue from there.
//
// Not more than maxDrop blocks are dropped, and none at all if there is an error. The caller has to stop the downloader before.
func (bc *BlockChain) FollowCheckpoint(maxDrop uint64) error {
	list := bc.Checkpoints()
	if len(list) == 0 {
		return nil
	}
	cp := list[len(list)-1]
	if bc.CheckpointState(cp) != CheckpointMissed {
		return nil
	}
	head := bc.CurrentHeader().Number.Uint64()
	target, found := bc.lastCommon(cp)
	for i := len(list) - 2; i >= 0 && !found; i-- {
		if bc.CheckpointState(list[i]) == CheckpointOnChain {
			target, found = list[i].Number, true
		}
	}
	if !found {
		return fmt.Errorf("%w: unknown last common block, head %d, checkpoint %d", ErrCheckpointTooDeep, head, cp.Number)
	}
	if head-target > maxDrop {
		return fmt.Errorf("%w: head %d, last common block %d, checkpoint %d", ErrCheckpointTooDeep, head, target, cp.Number)
	}
	log.Warn("Leaving a chain without the checkpoint", "drop", head-target, "head", head, "common", target, "checkpoint", cp.Number, "hash", cp.Hash)

	if block := bc.bestKnownDescendant(cp); block != nil {
		err := bc.canReplay(block)
		if err == nil {
			_, err = bc.SetCanonical(block)
		}
		if err == nil {
			return nil
		}
		if bc.insertStopped() {
			return errInsertionInterrupted
		}
		log.Warn("Could not switch to the chain of the checkpoint, going back", "err", err)
	}
	// SetHead goes further down if the state of the target is gone, no matter how far
	if err := bc.recoverState(target); err != nil {
		return fmt.Errorf("can't restore the state of the last common block %d: %w", target, err)
	}
	return bc.SetHead(target)
}

// recoverState makes sure that the state of a canonical block is on the disk. If it is missing, the
// blocks since the last one with a state are executed again.
func (bc *BlockChain) recoverState(number uint64) error {
	if !bc.chainmu.TryLock() {
		return errChainStopped
	}
	defer bc.chainmu.Unlock()

	block := bc.GetBlockByNumber(number)
	if block == nil {
		return errors.New("missing block")
	}
	if bc.HasState(block.Root()) {
		return nil
	}
	if err := bc.canReplay(block); err != nil {
		return err
	}
	log.Info("Restoring an old state, this can take some time", "number", number, "hash", block.Hash())
	if _, err := bc.recoverAncestors(block); err != nil {
		return err
	}
	// Without this, a block that is written before the chain goes back could remove the state again
	return bc.triedb.Commit(block.Root(), false)
}

// canReplay returns an error if the state of a block is gone and too many blocks would have to be
// executed to restore it. After a snap sync there is no state between the genesis and the pivot.
func (bc *BlockChain) canReplay(block *types.Block) error {
	pivot := rawdb.ReadLastPivotNumber(bc.db)
	header := block.Header()
	for n := uint64(0); !bc.HasState(header.Root); n++ {
		number := header.Number.Uint64()
		if pivot != nil && number <= *pivot {
			return fmt.Errorf("there are no states below block %d, where the snap sync has ended", *pivot)
		}
		if n >= maxCheckpointReplay {
			return fmt.Errorf("the last %d blocks before %d have no state either", n, block.NumberU64())
		}
		if bc.insertStopped() {
			return errInsertionInterrupted
		}
		if header = bc.GetHeader(header.ParentHash, number-1); header == nil {
			return fmt.Errorf("missing header %d", number-1)
		}
	}
	return nil
}

// bestKnownDescendant returns the block with the most work on top of the checkpoint, or the
// checkpoint itself. It returns nil if the checkpoint block is not in the database.
func (bc *BlockChain) bestKnownDescendant(cp Checkpoint) *types.Block {
	best := bc.GetBlock(cp.Hash, cp.Number)
	if best == nil {
		return nil
	}
	parents := map[common.Hash]bool{cp.Hash: true}
	for number := cp.Number + 1; len(parents) > 0; number++ {
		children := make(map[common.Hash]bool)
		for _, hash := range rawdb.ReadAllHashes(bc.db, number) {
			header := bc.GetHeader(hash, number)
			if header == nil || !parents[header.ParentHash] || !bc.HasBlock(hash, number) {
				continue
			}
			children[hash] = true
			if td := bc.GetTd(hash, number); td != nil && td.Cmp(bc.GetTd(best.Hash(), best.NumberU64())) > 0 {
				best = bc.GetBlock(hash, number)
			}
		}
		parents = children
	}
	return best
}
