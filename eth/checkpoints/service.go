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

package checkpoints

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

// Mode says what a node does with checkpoints.
type Mode string

const (
	Off     Mode = "off"     // do not ask for them, and forget the stored ones
	Warn    Mode = "warn"    // only write to the log if the chain does not contain them
	Enforce Mode = "enforce" // refuse chains that do not contain them (default)
)

const (
	pollInterval = 2 * time.Minute  // a new checkpoint comes about every 10 minutes
	staleAfter   = time.Hour        // warn if the chain grows, but there is no new checkpoint
	staleBlocks  = 240              // blocks that must be missing a checkpoint for this warning
	warnInterval = 10 * time.Minute // between equal messages
)

// Config are the settings of a node.
type Config struct {
	Mode    Mode                      `toml:",omitempty"`
	Signers *params.CheckpointSigners `toml:",omitempty"` // nil for the built-in ones of the network

	// DNS servers to ask, as ip:port. By default the one of the computer and some public ones.
	Nameservers []string `toml:",omitempty"`

	// For tests
	Resolvers []Resolver    `toml:"-"`
	Interval  time.Duration `toml:"-"`
}

// Service keeps the chain on the checkpoints.
type Service struct {
	mode      Mode
	bc        *core.BlockChain
	db        ethdb.KeyValueStore
	collector *Collector
	interval  time.Duration
	end       uint64 // checkpoints are only used below this block, 0 for no end

	// Set by the owner before Start
	StopSync func() // stops the downloader, before the chain goes back
	OnNew    func() // called after there is a new checkpoint

	mu       sync.Mutex
	last     core.Checkpoint // the highest one accepted, zero if none
	lastTime time.Time       // when it was accepted, or when the service started
	conflict *core.Checkpoint
	problem  string
	ended    bool // the chain has reached the end block
	toldNone bool // the operator knows that there are no checkpoints yet
	warned   map[string]time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

// New loads the stored checkpoints into the chain, so that they are enforced from the start. It
// returns nil if checkpoints are off, the network has no signers, or the time of the signers is over.
func New(config Config, bc *core.BlockChain, db ethdb.KeyValueStore) (service *Service, err error) {
	switch config.Mode {
	case Off, Warn, Enforce:
	case "":
		config.Mode = Enforce
	default:
		return nil, fmt.Errorf("unknown mode for checkpoints: %q", config.Mode)
	}
	genesis := bc.Genesis().Hash()
	signers := config.Signers
	if signers == nil {
		signers = params.KnownCheckpointSigners(genesis)
	}
	if config.Mode == Off || signers == nil {
		if len(rawdb.ReadCheckpoints(db)) > 0 {
			log.Warn("Checkpoints are off, removing the stored ones")
			rawdb.WriteCheckpoints(db, nil)
		}
		return nil, nil
	}
	if signers.EndBlock > 0 && bc.CurrentBlock().Number.Uint64() >= signers.EndBlock {
		log.Info("Checkpoints are not used any more", "end", signers.EndBlock)
		rawdb.WriteCheckpoints(db, nil)
		return nil, nil
	}
	resolvers := config.Resolvers
	if len(resolvers) == 0 && len(config.Nameservers) > 0 {
		if resolvers, err = Nameservers(config.Nameservers); err != nil {
			return nil, err
		}
	}
	collector, err := NewCollector(genesis, *signers, resolvers...)
	if err != nil {
		return nil, err
	}
	s := &Service{
		mode: config.Mode, bc: bc, db: db, collector: collector, interval: pollInterval, end: signers.EndBlock,
		lastTime: time.Now(), warned: make(map[string]time.Time),
	}
	if config.Interval != 0 {
		s.interval = config.Interval
	}
	if s.mode == Enforce {
		list := rawdb.ReadCheckpoints(db)
		bc.SetCheckpoints(list)
		if len(list) > 0 {
			s.last = list[len(list)-1]
		}
	}
	log.Info("Checkpoints are active", "mode", s.mode, "signers", len(signers.Signers), "threshold", signers.Threshold, "last", s.last.Number, "hash", s.last.Hash)
	return s, nil
}

// Start begins to ask for new checkpoints.
func (s *Service) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.done = cancel, make(chan struct{})
	go func() {
		defer close(s.done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				if s.checkEnd() {
					return
				}
				s.update(ctx)
				timer.Reset(s.interval)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Stop ends the service.
func (s *Service) Stop() {
	if s.cancel != nil {
		s.cancel()
		<-s.done
	}
}

// Last returns the block that peers must have. It is only set if checkpoints are enforced.
func (s *Service) Last() (core.Checkpoint, bool) {
	if s == nil || s.mode != Enforce {
		return core.Checkpoint{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.last != core.Checkpoint{}
}

// checkEnd forgets all checkpoints once the chain has reached the end block. From then on only the work
// counts, and a key of a signer is worth nothing any more. There is no finalized block either.
func (s *Service) checkEnd() bool {
	if s.end == 0 || s.bc.CurrentBlock().Number.Uint64() < s.end {
		return false
	}
	s.mu.Lock()
	s.ended, s.last, s.problem = true, core.Checkpoint{}, ""
	s.mu.Unlock()

	s.bc.SetCheckpoints(nil)
	rawdb.WriteCheckpoints(s.db, nil)
	log.Info("Checkpoints are not used any more", "end", s.end)
	return true
}

func (s *Service) update(ctx context.Context) {
	if err := s.collector.Poll(ctx); err != nil && ctx.Err() == nil {
		// The signers may not have started yet, then there are no records. See also checkAge.
		var dnsErr *net.DNSError
		s.mu.Lock()
		none := s.last.Number == 0
		s.mu.Unlock()
		if !none || !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
			s.warn("dns", "Can't read any checkpoint records", "err", err)
		}
	}
	if ctx.Err() != nil {
		return
	}
	isNew := false
	for _, cp := range s.collector.Signed() {
		isNew = s.accept(cp) || isNew
	}
	s.follow()
	s.checkAge()
	if isNew && s.OnNew != nil {
		s.OnNew()
	}
}

// accept takes a checkpoint with enough signatures. It returns whether it is a new one.
func (s *Service) accept(cp core.Checkpoint) bool {
	s.mu.Lock()
	last, conflict := s.last, s.conflict
	s.mu.Unlock()

	if conflict != nil {
		s.warnError("conflict", "Two signed checkpoints contradict each other. New ones are ignored until the node is restarted. Ask the signers what happened", "first", last.Number, "second", conflict.Number)
		return false
	}
	if cp.Number < last.Number || cp == last {
		return false
	}
	var err error
	if s.mode == Enforce {
		err = s.bc.AddCheckpoint(cp)
	} else if cp.Number == last.Number {
		err = core.ErrCheckpointConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.conflict = &cp
		log.Error("Refusing a signed checkpoint", "number", cp.Number, "hash", cp.Hash, "err", err)
		return false
	}
	s.last, s.lastTime = cp, time.Now()
	log.Info("New checkpoint", "number", cp.Number, "hash", cp.Hash)
	return true
}

// follow compares the chain with the last checkpoint, and changes to the right chain if needed.
func (s *Service) follow() {
	s.mu.Lock()
	cp := s.last
	s.mu.Unlock()
	if cp == (core.Checkpoint{}) {
		return
	}
	problem := ""
	switch s.bc.CheckpointState(cp) {
	case core.CheckpointMissed:
		if s.mode != Enforce {
			problem = "the chain does not contain the last checkpoint"
			s.warnError("chain", "This node is not on the chain that was signed", "number", cp.Number, "signed", cp.Hash, "own", s.bc.GetCanonicalHash(cp.Number))
			break
		}
		if s.StopSync != nil {
			s.StopSync()
		}
		if err := s.bc.FollowCheckpoint(core.MaxCheckpointDrop); err != nil {
			problem = err.Error()
			s.warnError("chain", "This node is on a wrong chain and needs your decision. Find the last common block and use debug.setHead, or sync again", "err", err)
		}
	case core.CheckpointOnChain:
		s.finalize(cp)
	}
	s.mu.Lock()
	s.problem = problem
	s.mu.Unlock()
}

// finalize makes the block available as "finalized" in the API.
func (s *Service) finalize(cp core.Checkpoint) {
	if s.mode != Enforce || s.bc.CurrentBlock().Number.Uint64() < cp.Number {
		return
	}
	if old := s.bc.CurrentFinalBlock(); old != nil && old.Hash() == cp.Hash {
		return
	}
	if header := s.bc.GetHeader(cp.Hash, cp.Number); header != nil {
		s.bc.SetFinalized(header)
	}
}

func (s *Service) checkAge() {
	s.mu.Lock()
	last, since := s.last, time.Since(s.lastTime)
	none := last.Number == 0
	first := none && !s.toldNone && since > staleAfter
	s.toldNone = s.toldNone || first
	s.mu.Unlock()
	if none {
		if first { // only once, because it is normal before the signers start
			log.Info("No checkpoint was seen yet. The signers may not have started, or DNS is blocked")
		}
		return
	}
	if head := s.bc.CurrentBlock().Number.Uint64(); since > staleAfter && head > last.Number+staleBlocks {
		s.warn("age", "No new checkpoint for a long time. DNS may be blocked, or signers are offline", "last", last.Number, "head", head, "since", common.PrettyDuration(since))
	}
}

func (s *Service) warn(key, msg string, ctx ...interface{}) {
	if s.shouldWarn(key) {
		log.Warn(msg, ctx...)
	}
}

func (s *Service) warnError(key, msg string, ctx ...interface{}) {
	if s.shouldWarn(key) {
		log.Error(msg, ctx...)
	}
}

func (s *Service) shouldWarn(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.warned[key]) < warnInterval {
		return false
	}
	s.warned[key] = time.Now()
	return true
}

// Status is the answer of admin_checkpoints.
type Status struct {
	Mode     Mode           `json:"mode"`
	Number   uint64         `json:"number"`
	Hash     common.Hash    `json:"hash"`
	OnChain  bool           `json:"onChain"`
	Problem  string         `json:"problem,omitempty"`
	Signers  []SignerStatus `json:"signers"`
	Required int            `json:"required"`
	EndBlock uint64         `json:"endBlock,omitempty"` // checkpoints are only used below this block
}

// Status describes the state for the operator.
func (s *Service) Status() (*Status, error) {
	if s == nil {
		return nil, errors.New("checkpoints are off, or the network has no signers (any more)")
	}
	s.mu.Lock()
	last, problem, conflict, ended := s.last, s.problem, s.conflict, s.ended
	s.mu.Unlock()
	if ended {
		return nil, fmt.Errorf("checkpoints were only used below block %d", s.end)
	}
	if conflict != nil {
		problem = fmt.Sprintf("contradicting checkpoint %d %v", conflict.Number, conflict.Hash)
	}
	return &Status{
		Mode: s.mode, Number: last.Number, Hash: last.Hash, Problem: problem,
		OnChain: last.Number > 0 && s.bc.CheckpointState(last) == core.CheckpointOnChain,
		Signers: s.collector.Status(), Required: s.collector.signers.Threshold, EndBlock: s.end,
	}, nil
}
