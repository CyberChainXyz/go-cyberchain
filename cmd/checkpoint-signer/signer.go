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

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/checkpoints"
	"github.com/ethereum/go-ethereum/log"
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

// publisher makes the records available, and removes older ones.
type publisher interface {
	Publish(ctx context.Context, records []string) error
}

// others tells which blocks have enough signatures.
type others interface {
	Poll(ctx context.Context) error
	Signed() []core.Checkpoint
}

// state is what must never be lost: with it, a signer never contradicts itself.
type state struct {
	Genesis common.Hash
	Signer  common.Address
	Signed  []core.Checkpoint // the last ones, with the lowest number first
}

type signer struct {
	node      node
	others    others // nil if the other signers are not configured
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

// step signs the next checkpoint if there is one, and publishes the records if needed.
func (s *signer) step(ctx context.Context) error {
	cp, err := s.next(ctx)
	if err != nil {
		return err
	}
	if cp != nil {
		// First the state, then the signature. After a crash in between, the same block is signed.
		old := s.state.Signed
		s.state.Signed = append(append([]core.Checkpoint(nil), old...), *cp)
		if n := len(s.state.Signed); n > recordsKept {
			s.state.Signed = s.state.Signed[n-recordsKept:]
		}
		if err := s.save(); err != nil {
			s.state.Signed = old
			return err
		}
		s.published = false
		log.Info("Signed checkpoint", "number", cp.Number, "hash", cp.Hash)
	}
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
	if err := s.publisher.Publish(ctx, records); err != nil {
		return fmt.Errorf("can't publish the records: %w", err)
	}
	s.published = true
	return nil
}

// next returns the block to sign, or nil if it is too early.
func (s *signer) next(ctx context.Context) (*core.Checkpoint, error) {
	head, err := s.node.Head(ctx)
	if err != nil {
		return nil, err
	}
	if head < s.depth {
		return nil, nil
	}
	number := (head - s.depth) / s.interval * s.interval
	var last core.Checkpoint
	if n := len(s.state.Signed); n > 0 {
		last = s.state.Signed[n-1]
	}
	if number <= last.Number { // also if number is 0
		return nil, nil
	}
	hash, err := s.node.Hash(ctx, number)
	if err != nil {
		return nil, err
	}
	if hash == (common.Hash{}) {
		return nil, fmt.Errorf("the node has no block %d", number)
	}
	if last.Number > 0 {
		have, err := s.node.Hash(ctx, last.Number)
		if err != nil {
			return nil, err
		}
		if have != last.Hash {
			if err := s.maySwitch(ctx, last); err != nil {
				return nil, err
			}
		}
	}
	// The chain may have changed between the questions
	if again, err := s.node.Hash(ctx, number); err != nil || again != hash {
		return nil, fmt.Errorf("block %d has just changed (%v)", number, err)
	}
	return &core.Checkpoint{Number: number, Hash: hash}, nil
}

// maySwitch is called if the chain of the node does not contain the last block that was signed.
// Signing on the new chain is only safe if it has a checkpoint already, because then the old chain
// can't get one any more. This rule is what keeps two chains from both getting checkpoints.
func (s *signer) maySwitch(ctx context.Context, last core.Checkpoint) error {
	stuck := fmt.Errorf("the node is not on the chain that was signed (block %d %v). Not signing until the other signers have agreed on the new chain", last.Number, last.Hash)
	if s.others == nil {
		return stuck
	}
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
