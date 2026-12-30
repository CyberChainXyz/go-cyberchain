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
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

const (
	lookupTimeout    = 10 * time.Second
	maxRecords       = 64 // records read from one domain
	votesPerSigner   = 8  // blocks remembered for one signer
	systemNameserver = "" // the DNS server from the settings of the computer
)

// defaultNameservers are asked in addition to the DNS server of the computer, one after the other.
// So a single server that is down, slow to update or blocked does not matter.
var defaultNameservers = []string{"1.1.1.1:53", "8.8.8.8:53", "223.5.5.5:53", "9.9.9.9:53"}

// Resolver looks up TXT records.
type Resolver interface {
	LookupTXT(ctx context.Context, domain string) ([]string, error)
}

// ValidateSigners checks that a set of signers can't be split: two different blocks at the same
// height only both get enough signatures if more than a third of the signers sign both.
func ValidateSigners(s *params.CheckpointSigners) error {
	if len(s.Signers) == 0 {
		return errors.New("no checkpoint signers")
	}
	if len(s.Domains) == 0 {
		return errors.New("no domains with checkpoint records")
	}
	seen := make(map[common.Address]bool)
	for _, a := range s.Signers {
		if a == (common.Address{}) || seen[a] {
			return fmt.Errorf("checkpoint signer %v is empty or repeated", a)
		}
		seen[a] = true
	}
	if s.Threshold > len(s.Signers) || 3*s.Threshold <= 2*len(s.Signers) {
		return fmt.Errorf("%d of %d signatures: the threshold must be more than two thirds", s.Threshold, len(s.Signers))
	}
	return nil
}

// SignerStatus is what is known about one signer.
type SignerStatus struct {
	Address common.Address `json:"address"`
	Number  uint64         `json:"number"`         // the highest block with a signature
	Seen    *time.Time     `json:"seen,omitempty"` // when the signature for it was first seen
	TwoFold bool           `json:"signedTwoBlocks,omitempty"`
}

// Collector reads the records from DNS and counts the signatures.
type Collector struct {
	genesis   common.Hash
	signers   params.CheckpointSigners
	resolvers []Resolver
	polls     int

	mu     sync.Mutex
	votes  map[common.Address]map[uint64]common.Hash
	status map[common.Address]*SignerStatus
}

// NewCollector creates a collector. Without resolvers it uses the DNS server of the computer and
// some public ones.
func NewCollector(genesis common.Hash, signers params.CheckpointSigners, resolvers ...Resolver) (*Collector, error) {
	if err := ValidateSigners(&signers); err != nil {
		return nil, err
	}
	if len(resolvers) == 0 {
		resolvers, _ = Nameservers(append([]string{systemNameserver}, defaultNameservers...))
	}
	c := &Collector{
		genesis: genesis, signers: signers, resolvers: resolvers,
		votes:  make(map[common.Address]map[uint64]common.Hash),
		status: make(map[common.Address]*SignerStatus),
	}
	for _, a := range signers.Signers {
		c.votes[a] = make(map[uint64]common.Hash)
		c.status[a] = &SignerStatus{Address: a}
	}
	return c, nil
}

// Nameservers returns resolvers that ask the DNS servers at the given addresses (ip:port).
func Nameservers(addresses []string) ([]Resolver, error) {
	var list []Resolver
	for _, address := range addresses {
		if address == systemNameserver {
			list = append(list, new(net.Resolver))
			continue
		}
		if host, _, err := net.SplitHostPort(address); err != nil || net.ParseIP(host) == nil {
			return nil, fmt.Errorf("DNS server %q is not of the form ip:port", address)
		}
		address := address
		list = append(list, &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, network, address)
			},
		})
	}
	return list, nil
}

// Poll reads the records of all domains once, from the first resolver and one of the others. It
// returns an error if not a single domain could be read.
func (c *Collector) Poll(ctx context.Context) error {
	resolvers := c.resolvers[:1]
	if n := len(c.resolvers) - 1; n > 0 {
		resolvers = append([]Resolver{c.resolvers[0]}, c.resolvers[1+c.polls%n])
	}
	c.polls++

	var (
		wg      sync.WaitGroup
		results = make(chan error, len(resolvers)*len(c.signers.Domains))
	)
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	for _, r := range resolvers {
		for _, domain := range c.signers.Domains {
			wg.Add(1)
			go func(r Resolver, domain string) {
				defer wg.Done()
				texts, err := r.LookupTXT(ctx, domain)
				if err != nil {
					log.Debug("Can't read checkpoint records", "domain", domain, "err", err)
				} else {
					c.add(domain, texts)
				}
				results <- err
			}(r, domain)
		}
	}
	wg.Wait()
	close(results)
	var failed error
	for err := range results {
		if err == nil {
			return nil
		}
		failed = err
	}
	return failed
}

func (c *Collector) add(domain string, texts []string) {
	if len(texts) > maxRecords {
		texts = texts[:maxRecords]
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, text := range texts {
		cp, signer, err := ParseRecord(c.genesis, text)
		if err != nil {
			if err != errNotARecord {
				log.Debug("Ignoring checkpoint record", "domain", domain, "err", err)
			}
			continue
		}
		if end := c.signers.EndBlock; end > 0 && cp.Number >= end {
			log.Debug("Ignoring checkpoint after the last block for them", "domain", domain, "number", cp.Number, "end", end)
			continue
		}
		votes, status := c.votes[signer], c.status[signer]
		if votes == nil {
			log.Debug("Ignoring checkpoint of an unknown signer", "domain", domain, "signer", signer)
			continue
		}
		if old, ok := votes[cp.Number]; ok {
			// The first signature counts. An honest signer never makes a second one.
			if old != cp.Hash && !status.TwoFold {
				status.TwoFold = true
				log.Error("A checkpoint signer has signed two blocks at the same height", "signer", signer, "number", cp.Number, "first", old, "second", cp.Hash)
			}
			continue
		}
		votes[cp.Number] = cp.Hash
		if cp.Number > status.Number {
			now := time.Now()
			status.Number, status.Seen = cp.Number, &now
		}
		if len(votes) > votesPerSigner {
			lowest := cp.Number
			for number := range votes {
				if number < lowest {
					lowest = number
				}
			}
			delete(votes, lowest)
		}
	}
}

// Signed returns the blocks with enough signatures, with the lowest number first.
func (c *Collector) Signed() []core.Checkpoint {
	c.mu.Lock()
	defer c.mu.Unlock()

	count := make(map[core.Checkpoint]int)
	for _, votes := range c.votes {
		for number, hash := range votes {
			count[core.Checkpoint{Number: number, Hash: hash}]++
		}
	}
	var list []core.Checkpoint
	for cp, n := range count {
		if n >= c.signers.Threshold {
			list = append(list, cp)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Number < list[j].Number })
	return list
}

// Votes returns the blocks that a signer has signed, as far as they are known.
func (c *Collector) Votes(signer common.Address) map[uint64]common.Hash {
	c.mu.Lock()
	defer c.mu.Unlock()

	votes := make(map[uint64]common.Hash)
	for number, hash := range c.votes[signer] {
		votes[number] = hash
	}
	return votes
}

// Status returns what is known about the signers.
func (c *Collector) Status() []SignerStatus {
	c.mu.Lock()
	defer c.mu.Unlock()

	var list []SignerStatus
	for _, a := range c.signers.Signers {
		list = append(list, *c.status[a])
	}
	return list
}
