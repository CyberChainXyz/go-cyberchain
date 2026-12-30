// Copyright 2026 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/checkpoints"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

// recordsKept is the number of signatures that stay in DNS. Signers do not reach the same height
// at the same moment, so the last one alone would not be enough.
const recordsKept = 3

// node is the own node of the signer.
type node interface {
	// Head returns the height, or an error if the node is not in sync.
	Head(ctx context.Context) (uint64, error)
	// Hash returns the hash of a canonical block, or an empty one if there is none.
	Hash(ctx context.Context, number uint64) (common.Hash, error)
}

// checkNode is another node, which is asked before every signature. If the own node is cut off from the
// network, it goes on with an own chain and does not notice it. With a single signer, all others would
// have to follow this chain.
type checkNode struct {
	node
	name string
}

// publisher makes the records available, and removes older ones. If several signers share a domain,
// foreign tells which records belong to the others and have to stay.
type publisher interface {
	Publish(ctx context.Context, records []string, foreign func(record string) bool) error
}

// others tells which blocks have enough signatures.
type others interface {
	Poll(ctx context.Context) error
	Signed() []core.Checkpoint
	Votes(signer common.Address) map[uint64]common.Hash
}

// state is what must never be lost: with it, a signer never contradicts itself.
type state struct {
	Genesis common.Hash
	Signer  common.Address
	Signed  []core.Checkpoint // the last ones, with the lowest number first
	Start   uint64            // the first one on the chain of the last one, all from there on are on the same chain
	Changes []change          `json:",omitempty"` // to other chains, by hand
}

// change is the decision of the operator to go on signing on another chain.
type change struct {
	Time time.Time
	From core.Checkpoint // the last block that was signed on the old chain
	To   core.Checkpoint // a block of the new chain
}

type signer struct {
	node      node
	checks    []checkNode // other nodes that must have the same block
	others    others
	config    params.CheckpointSigners
	publisher publisher
	key       *ecdsa.PrivateKey
	file      string
	interval  uint64
	depth     uint64

	state     state
	published bool
}

// load reads the state. Without a file it only continues if the operator says that this key has
// never signed anything.
func (s *signer) load(genesis common.Hash, first bool) error {
	address := crypto.PubkeyToAddress(s.key.PublicKey)
	data, err := os.ReadFile(s.file)
	if errors.Is(err, os.ErrNotExist) {
		if !first {
			return fmt.Errorf("%s is missing. If this key has never signed a checkpoint, start with --first. Otherwise restore the file, or wait until the blocks you may have signed are old", s.file)
		}
		s.state = state{Genesis: genesis, Signer: address}
		return s.save()
	}
	if err != nil {
		return err
	}
	if first {
		return fmt.Errorf("%s exists already, start without --first", s.file)
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return fmt.Errorf("%s: %v", s.file, err)
	}
	if s.state.Genesis != genesis || s.state.Signer != address {
		return fmt.Errorf("%s belongs to another network or key", s.file)
	}
	return nil
}

// save writes the state so that it survives a power failure.
func (s *signer) save() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.file), ".checkpoint-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.file); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(s.file)); err == nil {
		dir.Sync() // not possible on every system
		dir.Close()
	}
	return nil
}

// step signs the next checkpoint if there is one, and publishes the records if needed. They are also
// published if nothing can be signed, because the others need to know what was signed before.
func (s *signer) step(ctx context.Context) error {
	err := s.sign(ctx)
	if e := s.publish(ctx); err == nil {
		err = e
	} else if e != nil {
		err = fmt.Errorf("%w; %v", err, e)
	}
	return err
}

func (s *signer) sign(ctx context.Context) error {
	cp, changed, err := s.next(ctx)
	if err != nil {
		return err
	}
	if cp != nil {
		// First the state, then the signature. After a crash in between, the same block is signed.
		old, oldStart := s.state.Signed, s.state.Start
		s.state.Signed = append(append([]core.Checkpoint(nil), old...), *cp)
		if n := len(s.state.Signed); n > recordsKept {
			s.state.Signed = s.state.Signed[n-recordsKept:]
		}
		if changed || len(old) == 0 {
			s.state.Start = cp.Number
		}
		if err := s.save(); err != nil {
			s.state.Signed, s.state.Start = old, oldStart
			return err
		}
		s.published = false
		log.Info("Signed checkpoint", "number", cp.Number, "hash", cp.Hash)
	}
	return nil
}

func (s *signer) publish(ctx context.Context) error {
	if s.published || len(s.state.Signed) == 0 {
		return nil
	}
	var records []string
	for _, cp := range s.state.Signed {
		record, err := checkpoints.SignRecord(s.state.Genesis, cp, s.key)
		if err != nil {
			return err
		}
		records = append(records, record)
	}
	if err := s.publisher.Publish(ctx, records, s.foreign); err != nil {
		return fmt.Errorf("can't publish the records: %w", err)
	}
	s.published = true
	return nil
}

// foreign returns whether a record was made by one of the other signers.
func (s *signer) foreign(record string) bool {
	_, address, err := checkpoints.ParseRecord(s.state.Genesis, record)
	if err != nil || address == s.state.Signer {
		return false
	}
	for _, a := range s.config.Signers {
		if a == address {
			return true
		}
	}
	return false // for example an own key that was replaced
}

// next returns the block to sign, or nil if it is too early, and whether this block is on another chain
// than the last one that was signed.
func (s *signer) next(ctx context.Context) (cp *core.Checkpoint, changed bool, err error) {
	head, err := s.node.Head(ctx)
	if err != nil {
		return nil, false, err
	}
	if head < s.depth {
		return nil, false, nil
	}
	number := (head - s.depth) / s.interval * s.interval
	var last core.Checkpoint
	if n := len(s.state.Signed); n > 0 {
		last = s.state.Signed[n-1]
	}
	if number <= last.Number { // also if number is 0
		return nil, false, nil
	}
	if end := s.config.EndBlock; end > 0 && number >= end {
		return nil, false, fmt.Errorf("checkpoints are only used below block %d. This program is not needed any more", end)
	}
	hash, err := s.node.Hash(ctx, number)
	if err != nil {
		return nil, false, err
	}
	if hash == (common.Hash{}) {
		return nil, false, fmt.Errorf("the node has no block %d", number)
	}
	if last.Number > 0 {
		have, err := s.node.Hash(ctx, last.Number)
		if err != nil {
			return nil, false, err
		}
		changed = have != last.Hash
		if to := s.changedTo(last); to != nil {
			if have, err := s.node.Hash(ctx, to.Number); err != nil {
				return nil, false, err
			} else if have != to.Hash {
				// The others may have agreed on a third chain meanwhile
				if err := s.maySwitch(ctx, last); err != nil {
					return nil, false, fmt.Errorf("the node is not on the chain that was chosen by hand (block %d %v): %w", to.Number, to.Hash, err)
				}
			}
		} else if changed {
			if err := s.maySwitch(ctx, last); err != nil {
				return nil, false, err
			}
		}
	}
	if err := s.compare(ctx, number, hash); err != nil {
		return nil, false, err
	}
	// The chain may have changed between the questions
	if again, err := s.node.Hash(ctx, number); err != nil || again != hash {
		return nil, false, fmt.Errorf("block %d has just changed (%v)", number, err)
	}
	return &core.Checkpoint{Number: number, Hash: hash}, changed, nil
}

// compare returns an error unless all other nodes are in sync and have the same block.
func (s *signer) compare(ctx context.Context, number uint64, hash common.Hash) error {
	for _, other := range s.checks {
		if _, err := other.Head(ctx); err != nil {
			return fmt.Errorf("can't compare block %d with %s: %w", number, other.name, err)
		}
		have, err := other.Hash(ctx, number)
		if err != nil {
			return fmt.Errorf("can't compare block %d with %s: %w", number, other.name, err)
		}
		if have == (common.Hash{}) {
			return fmt.Errorf("%s has no block %d yet", other.name, number)
		}
		if have != hash {
			return fmt.Errorf("the nodes are on different chains: block %d is %v on the own node, but %v on %s. Not signing", number, hash, have, other.name)
		}
	}
	return nil
}

// maySwitch is called if the chain of the node does not contain the last block that was signed.
// Signing on the new chain is only safe if it has a checkpoint already, because then the old chain
// can't get one any more. This rule is what keeps two chains from both getting checkpoints.
func (s *signer) maySwitch(ctx context.Context, last core.Checkpoint) error {
	stuck := fmt.Errorf("the node is not on the chain that was signed (block %d %v). Not signing until the other signers have agreed on the new chain", last.Number, last.Hash)
	if err := s.others.Poll(ctx); err != nil {
		return fmt.Errorf("%w (%v)", stuck, err)
	}
	for _, cp := range s.others.Signed() {
		if cp.Number < last.Number {
			continue
		}
		if have, err := s.node.Hash(ctx, cp.Number); err == nil && have == cp.Hash {
			log.Warn("Changing to the chain the other signers have agreed on", "old", last.Number, "oldhash", last.Hash, "number", cp.Number, "hash", cp.Hash)
			return nil
		}
	}
	return stuck
}

// changedTo returns the block that the operator has chosen after the last signature, if any.
func (s *signer) changedTo(last core.Checkpoint) *core.Checkpoint {
	if n := len(s.state.Changes); n > 0 && s.state.Changes[n-1].From == last {
		return &s.state.Changes[n-1].To
	}
	return nil
}

// change lets the signer go on with another chain, although this chain has no checkpoint yet. It is
// needed if the signers have signed different blocks and no block can get enough signatures.
//
// It is refused unless enough others have signed something else than the old chain, so that the
// old chain can't get a checkpoint any more. This is weaker than the rule in maySwitch, because it
// trusts these others. That is why a human has to decide, and the signers have to agree before.
func (s *signer) change(ctx context.Context, to core.Checkpoint) error {
	if len(s.state.Signed) == 0 {
		return errors.New("nothing was signed yet, there is no chain to change from")
	}
	last := s.state.Signed[len(s.state.Signed)-1]
	if old := s.changedTo(last); old != nil {
		if *old == to {
			return nil
		}
		// Nothing was signed on the chosen chain, so another choice needs the same checks as the
		// first one. It makes no sense while the node is on the chosen chain.
		if have, err := s.node.Hash(ctx, old.Number); err != nil {
			return err
		} else if have == old.Hash {
			return fmt.Errorf("block %d %v was already chosen, and the node is on its chain", old.Number, old.Hash)
		}
	}
	head, err := s.node.Head(ctx)
	if err != nil {
		return err
	}
	if have, err := s.node.Hash(ctx, last.Number); err != nil {
		return err
	} else if have == last.Hash {
		return fmt.Errorf("the node is still on the chain that was signed (block %d), no change is needed", last.Number)
	} else if have == (common.Hash{}) {
		return fmt.Errorf("the chain of the node does not reach block %d, the last one that was signed", last.Number)
	}
	if to.Number < last.Number {
		return fmt.Errorf("choose a block that is not below %d, the last one that was signed", last.Number)
	}
	if have, err := s.node.Hash(ctx, to.Number); err != nil {
		return err
	} else if have != to.Hash {
		return fmt.Errorf("the node has another block at %d: %v", to.Number, have)
	}
	if head < to.Number+s.depth {
		return fmt.Errorf("block %d is too new, it needs %d blocks on top of it", to.Number, s.depth)
	}

	if err := s.others.Poll(ctx); err != nil {
		return fmt.Errorf("can't read what the others have signed: %w", err)
	}
	for _, cp := range s.others.Signed() {
		if cp.Number > head {
			return fmt.Errorf("block %d has a checkpoint already, but the node has not reached it", cp.Number)
		}
		if have, err := s.node.Hash(ctx, cp.Number); err != nil {
			return err
		} else if have != cp.Hash {
			return fmt.Errorf("block %d %v has a checkpoint already, and it is not on the new chain", cp.Number, cp.Hash)
		}
	}
	elsewhere := 0
	for _, a := range s.config.Signers {
		if a == s.state.Signer {
			continue
		}
		where, err := s.position(ctx, a, last)
		if err != nil {
			return err
		}
		if where == onNewChain || where == onOtherChain {
			elsewhere++
		}
		log.Info("Signer", "address", a, "position", where)
	}
	// With the signatures of all remaining signers, the old chain must stay below the threshold
	if need := len(s.config.Signers) - s.config.Threshold + 1; elsewhere < need {
		return fmt.Errorf("only %d other signers are known to have left the old chain, %d are needed. Otherwise both chains could get a checkpoint", elsewhere, need)
	}
	old := s.state.Changes
	s.state.Changes = append(append([]change(nil), old...), change{time.Now().UTC(), last, to})
	if err := s.save(); err != nil {
		s.state.Changes = old
		return err
	}
	return nil
}

// Where another signer is, seen from the last own signature.
const (
	unknown      = "unknown"
	onOldChain   = "old chain"
	onNewChain   = "new chain"
	onOtherChain = "other chain"
)

func (s *signer) position(ctx context.Context, a common.Address, last core.Checkpoint) (string, error) {
	votes, where, best := s.others.Votes(a), unknown, uint64(0)
	own := make(map[uint64]common.Hash)
	for _, cp := range s.state.Signed {
		if cp.Number >= s.state.Start { // earlier ones say nothing about the chain of the last one
			own[cp.Number] = cp.Hash
		}
	}
	for number, hash := range votes {
		if number < best {
			continue // the newest signature that says something counts
		}
		have, err := s.node.Hash(ctx, number)
		if err != nil {
			return "", err
		}
		mine, signed := own[number]
		switch {
		case number >= last.Number && have == hash:
			where, best = onNewChain, number
		case number > last.Number:
			where, best = unknown, number // it may have changed to the old chain
		case signed && mine != hash:
			where, best = onOtherChain, number
		case signed && have != hash:
			where, best = onOldChain, number
		}
	}
	return where, nil
}
