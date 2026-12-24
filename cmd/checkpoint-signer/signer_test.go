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
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/checkpoints"
	"github.com/ethereum/go-ethereum/params"
)

var ctx = context.Background()

// chain is a list of block hashes. The hash of a block is different on every branch.
type chain []common.Hash

func (c chain) grow(n int, branch byte) chain {
	out := append(chain(nil), c...)
	for i := 0; i < n; i++ {
		parent := common.Hash{}
		if len(out) > 0 {
			parent = out[len(out)-1]
		}
		out = append(out, crypto.Keccak256Hash(parent[:], []byte{branch}))
	}
	return out
}

func (c chain) has(cp core.Checkpoint) bool {
	return cp.Number < uint64(len(c)) && c[cp.Number] == cp.Hash
}

type fakeNode struct {
	chain chain
	err   error
}

func (n *fakeNode) Head(context.Context) (uint64, error) { return uint64(len(n.chain) - 1), n.err }
func (n *fakeNode) Hash(_ context.Context, number uint64) (common.Hash, error) {
	if number < uint64(len(n.chain)) {
		return n.chain[number], nil
	}
	return common.Hash{}, nil
}

// fakeDNS holds the records of all signers.
type fakeDNS map[string][]string

func (d fakeDNS) LookupTXT(_ context.Context, domain string) ([]string, error) {
	return d[domain], nil
}

type fakePublisher struct {
	dns    fakeDNS
	domain string
	err    error
	calls  int
}

func (p *fakePublisher) Publish(_ context.Context, records []string) error {
	p.calls++
	if p.err == nil {
		p.dns[p.domain] = records
	}
	return p.err
}

type team struct {
	dns     fakeDNS
	config  params.CheckpointSigners
	signers []*signer
	nodes   []*fakeNode
}

func newTeam(t *testing.T, n, threshold int) *team {
	tm := &team{dns: make(fakeDNS), config: params.CheckpointSigners{Threshold: threshold}}
	base := chain(nil).grow(1, 0)
	for i := 0; i < n; i++ {
		key, _ := crypto.GenerateKey()
		domain := fmt.Sprintf("s%d.example", i)
		tm.config.Signers = append(tm.config.Signers, crypto.PubkeyToAddress(key.PublicKey))
		tm.config.Domains = append(tm.config.Domains, domain)
		tm.nodes = append(tm.nodes, &fakeNode{chain: base})
		tm.signers = append(tm.signers, &signer{node: tm.nodes[i], key: key, interval: 10, depth: 10,
			file: filepath.Join(t.TempDir(), "state.json"), publisher: &fakePublisher{dns: tm.dns, domain: domain}})
	}
	for _, s := range tm.signers {
		s.others = tm.collector(t)
		if err := s.load(base[0], true); err != nil {
			t.Fatal(err)
		}
	}
	return tm
}

func (tm *team) collector(t *testing.T) *checkpoints.Collector {
	c, err := checkpoints.NewCollector(chain(nil).grow(1, 0)[0], tm.config, tm.dns)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSigning(t *testing.T) {
	tm := newTeam(t, 4, 3)
	s, node := tm.signers[0], tm.nodes[0]
	pub := s.publisher.(*fakePublisher)
	step := func(blocks int, want ...uint64) {
		t.Helper()
		if d := blocks + 1 - len(node.chain); d > 0 {
			node.chain = node.chain.grow(d, 0)
		}
		if err := s.step(ctx); err != nil {
			t.Fatal(err)
		}
		if len(s.state.Signed) != len(want) || len(pub.dns[pub.domain]) != len(want) {
			t.Fatalf("signed %v, published %d, want %v", s.state.Signed, len(pub.dns[pub.domain]), want)
		}
		for i, n := range want {
			if cp := s.state.Signed[i]; cp.Number != n || cp.Hash != node.chain[n] {
				t.Fatalf("signed %v, want %v", s.state.Signed, want)
			}
		}
	}
	step(0)
	step(19)
	step(20, 10)
	step(29, 10)
	step(30, 10, 20)
	step(75, 10, 20, 60) // blocks that were missed are not signed later
	step(85, 20, 60, 70)
	if calls := pub.calls; calls != 4 {
		t.Fatal("published without a change", calls)
	}

	// Publishing is repeated until it works, with the same signature
	pub.err = errors.New("no network")
	node.chain = node.chain.grow(10, 0)
	if s.step(ctx) == nil || s.step(ctx) == nil {
		t.Fatal("no error")
	}
	pub.err = nil
	step(95, 60, 70, 80)

	// Nothing is signed while the node is not in sync
	node.err = errors.New("syncing")
	node.chain = node.chain.grow(20, 0)
	if s.step(ctx) == nil {
		t.Fatal("signed without sync")
	}
	node.err = nil

	// After a restart it goes on, and the first records come back
	again := &signer{node: node, others: s.others, key: s.key, interval: 10, depth: 10, file: s.file, publisher: pub}
	if again.load(s.state.Genesis, true) == nil {
		t.Fatal("--first with an existing state")
	}
	if err := again.load(s.state.Genesis, false); err != nil {
		t.Fatal(err)
	}
	s = again
	step(115, 70, 80, 100)
	os.Remove(s.file)
	if again.load(s.state.Genesis, false) == nil {
		t.Fatal("started without the state")
	}
}

// A signer whose node changes to another chain waits until the others have agreed on it.
func TestSwitch(t *testing.T) {
	tm := newTeam(t, 4, 3)
	common := chain(nil).grow(25, 0)
	left, right := common.grow(30, 1), common.grow(40, 2)
	tm.nodes[0].chain = left
	if err := tm.signers[0].step(ctx); err != nil {
		t.Fatal(err)
	}
	tm.nodes[0].chain = right
	for i := 0; i < 3; i++ {
		if tm.signers[0].step(ctx) == nil {
			t.Fatal("changed the chain alone")
		}
	}
	for i := 1; i < 4; i++ {
		tm.nodes[i].chain = right
		if err := tm.signers[i].step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tm.nodes[0].chain = right.grow(10, 2)
	if err := tm.signers[0].step(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(tm.signers[0].state.Signed); n != 2 {
		t.Fatal("did not sign on the new chain")
	}
}

// Whatever the nodes see, two checkpoints never contradict each other, even if some signers sign
// everything. The chains of the nodes change at random, much more often than in reality.
func TestNeverTwoChains(t *testing.T) {
	rounds, total := int64(5), 0
	if n, err := strconv.ParseInt(os.Getenv("ROUNDS"), 10, 64); err == nil {
		rounds = n
	}
	for seed := int64(0); seed < rounds; seed++ {
		r := rand.New(rand.NewSource(seed))
		tm := newTeam(t, 7, 5)
		chains := []chain{chain(nil).grow(1, 0)}
		observer := tm.collector(t)
		traitors := r.Intn(3)
		var signed []core.Checkpoint
		for round := 0; round < 60; round++ {
			if r.Intn(6) == 0 && len(chains) < 5 { // a new branch
				from := chains[r.Intn(len(chains))]
				chains = append(chains, from[:1+r.Intn(len(from))].grow(1, byte(len(chains))))
			}
			main := r.Intn(len(chains))
			for i := range chains {
				grow := r.Intn(6)
				if i == main {
					grow += 8
				}
				chains[i] = chains[i].grow(grow, byte(i))
			}
			for i, s := range tm.signers {
				tm.nodes[i].chain = chains[main]
				if r.Intn(4) == 0 {
					tm.nodes[i].chain = chains[r.Intn(len(chains))]
				}
				if i < traitors {
					// Sign any chain without the rules
					c := chains[r.Intn(len(chains))]
					if n := (len(c) - 1) / 10 * 10; n > 0 {
						rec, _ := checkpoints.SignRecord(c[0], core.Checkpoint{Number: uint64(n), Hash: c[n]}, s.key)
						tm.dns[tm.config.Domains[i]] = append([]string{rec}, tm.dns[tm.config.Domains[i]]...)
					}
				} else if r.Intn(5) > 0 {
					s.step(ctx)
				}
			}
			observer.Poll(ctx)
			signed = append(signed, observer.Signed()...)
		}
		for _, a := range signed {
			total++
			for _, b := range signed {
				ok := false
				for _, c := range chains {
					ok = ok || c.has(a) && c.has(b)
				}
				if !ok {
					t.Fatalf("seed %d, %d traitors: %v and %v are on different chains", seed, traitors, a, b)
				}
			}
		}
	}
	if total < 30 {
		t.Fatal("hardly any checkpoints, the test means nothing", total)
	}
}

func TestCloudflare(t *testing.T) {
	const name = "checkpoint.example.org"
	records := map[string]cloudflare.DNSRecord{
		"1": {ID: "1", Type: "TXT", Name: name, Content: "v=spf1 -all"},
		"2": {ID: "2", Type: "TXT", Name: name, Content: `"ccx-checkpoint1 1 a b"`},
	}
	next, writes := 3, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" || !strings.HasPrefix(r.URL.Path, "/zones/zone/dns_records") {
			t.Error("wrong request", r.URL)
		}
		id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/zones/zone/dns_records"), "/")
		var rec cloudflare.DNSRecord
		json.NewDecoder(r.Body).Decode(&rec)
		var result interface{} = rec
		switch r.Method {
		case http.MethodGet:
			if id != "" {
				result = records[id]
				break
			}
			var list []cloudflare.DNSRecord
			for _, e := range records {
				list = append(list, e)
			}
			result = list
		case http.MethodPost:
			writes++
			rec.ID = fmt.Sprint(next)
			next++
			records[rec.ID] = rec
		case http.MethodPut, http.MethodPatch:
			writes++
			rec.ID = id
			records[id] = rec
		case http.MethodDelete:
			writes++
			delete(records, id)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "result": result, "result_info": map[string]int{"page": 1, "total_pages": 1}})
	}))
	defer server.Close()
	p, err := newCloudflare("token", "zone", name)
	if err != nil {
		t.Fatal(err)
	}
	p.api.BaseURL = server.URL
	check := func(want ...string) {
		t.Helper()
		if err := p.Publish(ctx, want); err != nil {
			t.Fatal(err)
		}
		if len(records) != len(want)+1 || records["1"].Content != "v=spf1 -all" {
			t.Fatal("wrong records", records)
		}
		for _, w := range want {
			found := false
			for _, r := range records {
				found = found || r.Content == w && r.TTL == recordTTL && r.Name == name
			}
			if !found {
				t.Fatalf("%q is missing in %v", w, records)
			}
		}
	}
	check("ccx-checkpoint1 2 a b")
	check("ccx-checkpoint1 2 a b", "ccx-checkpoint1 3 a b")
	before := writes
	check("ccx-checkpoint1 2 a b", "ccx-checkpoint1 3 a b")
	if writes != before {
		t.Fatal("wrote although nothing changed")
	}
	check("ccx-checkpoint1 3 a b", "ccx-checkpoint1 4 a b")
	check("ccx-checkpoint1 5 a b")
}
