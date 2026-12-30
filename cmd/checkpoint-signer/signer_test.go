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
	"github.com/urfave/cli/v2"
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

func (p *fakePublisher) Publish(_ context.Context, records []string, _ func(string) bool) error {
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
		s.others, s.config = tm.collector(t), tm.config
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

// split makes seven signers sign different chains, all at the same height.
func split(t *testing.T, sizes ...int) (*team, []chain) {
	tm := newTeam(t, 7, 5)
	base, i := chain(nil).grow(15, 0), 0
	var chains []chain
	for b, size := range sizes {
		chains = append(chains, base.grow(16, byte(b+1))) // up to block 30, so that 20 is signed
		for ; size > 0; size-- {
			tm.nodes[i].chain = chains[b]
			if err := tm.signers[i].step(ctx); err != nil {
				t.Fatal(err)
			}
			i++
		}
	}
	return tm, chains
}

func (tm *team) signed(t *testing.T) []core.Checkpoint {
	c := tm.collector(t)
	c.Poll(ctx)
	return c.Signed()
}

func block(c chain, n uint64) core.Checkpoint { return core.Checkpoint{Number: n, Hash: c[n]} }

// The signers are split, no block gets enough signatures, and they decide by hand.
func TestChangeByHand(t *testing.T) {
	for _, sizes := range [][]int{{4, 3}, {3, 4}, {3, 2, 2}, {2, 2, 3}} {
		tm, chains := split(t, sizes...)
		if got := tm.signed(t); len(got) != 0 {
			t.Fatal(sizes, "checkpoint of a split", got)
		}
		// All nodes arrive at the first chain, but the signers of the others stay where they are
		winner := chains[0].grow(20, 1) // 50
		for i, s := range tm.signers {
			tm.nodes[i].chain = winner
			if err := s.step(ctx); (err == nil) != (i < sizes[0]) {
				t.Fatal(sizes, i, "wrong answer after the split", err)
			}
		}
		if got := tm.signed(t); len(got) != 0 {
			t.Fatal(sizes, "checkpoint without a decision", got)
		}
		// They agree on block 40
		for i, s := range tm.signers[sizes[0]:] {
			if err := s.change(ctx, block(winner, 40)); err != nil {
				t.Fatal(sizes, i, err)
			}
			if err := s.change(ctx, block(winner, 40)); err != nil {
				t.Fatal("not possible to repeat it", err)
			}
			if s.change(ctx, block(winner, 30)) == nil {
				t.Fatal("changed the decision")
			}
			// It survives a restart
			again := *s
			again.state = state{}
			if err := again.load(s.state.Genesis, false); err != nil {
				t.Fatal(err)
			}
			*s = again
			// If the node goes back to the old chain now, nothing is signed there
			node := s.node.(*fakeNode)
			node.chain = chains[1].grow(40, 2)
			if len(sizes) == 2 && s.step(ctx) == nil {
				t.Fatal("signed the old chain after the decision")
			}
			node.chain = winner
			if err := s.step(ctx); err != nil {
				t.Fatal(sizes, err)
			}
		}
		got := tm.signed(t)
		if len(got) != 1 || got[0] != block(winner, 40) {
			t.Fatal(sizes, "no checkpoint after the decision", got)
		}
		// And everything goes on without help
		winner = winner.grow(20, 1)
		for i, s := range tm.signers {
			tm.nodes[i].chain = winner
			if err := s.step(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := tm.signed(t); got[len(got)-1] != block(winner, 60) {
			t.Fatal(sizes, "stopped again", got)
		}
	}
}

func TestChangeRefused(t *testing.T) {
	refused := func(tm *team, i int, to core.Checkpoint, want string) {
		t.Helper()
		before := len(tm.signers[i].state.Changes)
		if err := tm.signers[i].change(ctx, to); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
		if len(tm.signers[i].state.Changes) != before {
			t.Fatal("changed anyway")
		}
	}
	tm, chains := split(t, 4, 3)
	a, b := chains[0].grow(20, 1), chains[1].grow(20, 2)
	refused(tm, 0, block(chains[0], 20), "no change is needed")
	tm.nodes[0].chain = b
	refused(tm, 0, block(a, 30), "another block")
	refused(tm, 0, block(b, 10), "not below 20")
	refused(tm, 0, block(b, 45), "too new")
	tm.nodes[0].err = errors.New("syncing")
	refused(tm, 0, block(b, 30), "syncing")
	tm.nodes[0].err = nil
	fresh := newTeam(t, 7, 5)
	refused(fresh, 0, block(b, 30), "nothing was signed")

	// Two are offline. They could still complete the old chain
	tm, chains = split(t, 3, 2)
	b = chains[1].grow(20, 2)
	tm.nodes[0].chain = b
	refused(tm, 0, block(b, 30), "only 2 other signers")

	// The old chain is complete already
	tm, chains = split(t, 5, 2)
	b = chains[1].grow(20, 2)
	tm.nodes[0].chain = b
	refused(tm, 0, block(b, 30), "has a checkpoint already")

	// Nothing can be read
	tm, chains = split(t, 4, 3)
	b = chains[1].grow(20, 2)
	tm.nodes[0].chain = b
	for d := range tm.dns {
		delete(tm.dns, d)
	}
	refused(tm, 0, block(b, 30), "needed")
}

// A signature that could not be published is published later, even if the node is on another chain.
func TestPublishLater(t *testing.T) {
	tm := newTeam(t, 4, 3)
	base := chain(nil).grow(15, 0)
	s, pub := tm.signers[0], tm.signers[0].publisher.(*fakePublisher)
	pub.err = errors.New("no network")
	tm.nodes[0].chain = base.grow(16, 1)
	if s.step(ctx) == nil {
		t.Fatal("no error")
	}
	tm.nodes[0].chain = base.grow(40, 2)
	if err := s.step(ctx); err == nil || !strings.Contains(err.Error(), "not on the chain") || !strings.Contains(err.Error(), "no network") {
		t.Fatal("wrong error", err)
	}
	pub.err = nil
	if err := s.step(ctx); err == nil || !strings.Contains(err.Error(), "not on the chain") {
		t.Fatal("wrong error", err)
	}
	if len(s.state.Signed) != 1 || len(tm.dns[pub.domain]) != 1 {
		t.Fatal("not published", s.state.Signed, tm.dns[pub.domain])
	}
}

// An own signature from before the last change says nothing about where the others are.
func TestChangeTwice(t *testing.T) {
	tm := newTeam(t, 7, 5)
	base := chain(nil).grow(15, 0)
	a, b, c := base.grow(16, 1), base.grow(16, 2), base.grow(60, 3)
	step := func(i int, on chain) {
		t.Helper()
		tm.nodes[i].chain = on
		if err := tm.signers[i].step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	step(0, a)
	for i := 1; i <= 3; i++ {
		step(i, b)
	}
	b = b.grow(20, 2)
	tm.nodes[0].chain = b
	if err := tm.signers[0].change(ctx, block(b, 30)); err != nil {
		t.Fatal(err)
	}
	step(0, b)
	tm.nodes[0].chain = c
	refused := func(why string) {
		t.Helper()
		if err := tm.signers[0].change(ctx, block(c, 50)); err == nil || !strings.Contains(err.Error(), "only 0 other signers") {
			t.Fatal(why, err)
		}
	}
	refused("the others are still on the chain that would be left")

	// They go on there, which the node on the new chain can't see
	for i := 1; i <= 3; i++ {
		step(i, b.grow(10, 2))
	}
	refused("the others may be on the chain that would be left")

	// After they have signed the new chain it is possible
	for i := 4; i <= 6; i++ {
		step(i, c)
	}
	if err := tm.signers[0].change(ctx, block(c, 50)); err != nil {
		t.Fatal(err)
	}
	step(0, c)
}

// The operator has chosen a chain, but then the others agree on another one.
func TestChangeOvertaken(t *testing.T) {
	for _, agreed := range []bool{true, false} {
		tm, chains := split(t, 3, 2, 2)
		b, c := chains[1].grow(20, 2), chains[2].grow(20, 3)
		s := tm.signers[0]
		tm.nodes[0].chain = b
		if err := s.change(ctx, block(b, 40)); err != nil {
			t.Fatal(err)
		}
		if err := s.change(ctx, block(b, 30)); err == nil || !strings.Contains(err.Error(), "already chosen") {
			t.Fatal("changed the decision", err)
		}
		tm.nodes[0].chain = c
		if s.step(ctx) == nil {
			t.Fatal("signed a chain without a decision or a checkpoint")
		}
		if agreed {
			for i := 1; i < 7; i++ {
				tm.nodes[i].chain = c
				if i < 5 {
					if err := tm.signers[i].change(ctx, block(c, 40)); err != nil {
						t.Fatal(i, err)
					}
				}
				if err := tm.signers[i].step(ctx); err != nil {
					t.Fatal(i, err)
				}
			}
		} else if err := s.change(ctx, block(c, 40)); err != nil {
			t.Fatal("no other choice possible", err)
		}
		if err := s.step(ctx); err != nil {
			t.Fatal("locked out", err)
		}
		if n := len(s.state.Signed); n != 2 || s.state.Signed[1] != block(c, 40) || s.state.Start != 40 {
			t.Fatal("wrong state", s.state)
		}
	}
}

func TestParseBlock(t *testing.T) {
	want := core.Checkpoint{Number: 120, Hash: common.Hash{1, 31: 2}}
	if got, err := parseBlock(fmt.Sprintf("%d:%v", want.Number, want.Hash.Hex())); err != nil || got != want {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "120", "120:", "120:0x12", ":" + want.Hash.Hex(), "-1:" + want.Hash.Hex(), want.Hash.Hex()} {
		if _, err := parseBlock(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// Whatever the nodes see, two checkpoints never contradict each other, even if some signers sign
// everything. The chains of the nodes change at random, much more often than in reality.
func TestNeverTwoChains(t *testing.T) { neverTwoChains(t, false) }

// The same with operators who change to the chain of their node whenever it is possible, even
// without an agreement. This only works with signers that follow the rules.
func TestNeverTwoChainsByHand(t *testing.T) { neverTwoChains(t, true) }

func neverTwoChains(t *testing.T, byHand bool) {
	rounds, total, changes := int64(5), 0, 0
	if n, err := strconv.ParseInt(os.Getenv("ROUNDS"), 10, 64); err == nil {
		rounds = n
	}
	for seed := int64(0); seed < rounds; seed++ {
		r := rand.New(rand.NewSource(seed))
		tm := newTeam(t, 7, 5)
		chains := []chain{chain(nil).grow(1, 0)}
		observer := tm.collector(t)
		traitors := r.Intn(3)
		if byHand {
			traitors = 0
		}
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
				if r.Intn(4) == 0 || byHand && r.Intn(3) > 0 {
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
					if s.step(ctx) != nil && byHand && r.Intn(3) == 0 {
						n := uint64(len(tm.nodes[i].chain)-1) - s.depth
						if n < 1<<40 && s.change(ctx, block(tm.nodes[i].chain, n)) == nil {
							changes++
						}
					}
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
	if byHand && changes < 5 {
		t.Fatal("hardly any changes, the test means nothing", changes)
	}
	t.Log("changes:", changes, "checkpoints:", total)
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
	nobody := func(string) bool { return false }
	check := func(want ...string) {
		t.Helper()
		if err := p.Publish(ctx, want, nobody); err != nil {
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

	// Two signers with the same name keep their hands off the records of each other. Those of a key
	// that is not used any more disappear.
	tm := newTeam(t, 2, 2)
	oldKey, _ := crypto.GenerateKey()
	genesis := tm.nodes[0].chain[0]
	stale, err := checkpoints.SignRecord(genesis, core.Checkpoint{Number: 10, Hash: common.Hash{1}}, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	check(stale)
	for blocks := 20; blocks <= 80; blocks += 10 {
		for i, s := range tm.signers {
			tm.nodes[i].chain = chain(nil).grow(blocks+1, 0)
			s.publisher = p
			if err := s.step(ctx); err != nil {
				t.Fatal(err)
			}
		}
		count := make(map[common.Address]int)
		for _, r := range records {
			if cp, address, err := checkpoints.ParseRecord(genesis, r.Content); err == nil && tm.nodes[0].chain.has(cp) {
				count[address]++
			}
		}
		want := blocks/10 - 1
		if want > recordsKept {
			want = recordsKept
		}
		for _, a := range tm.config.Signers {
			if count[a] != want {
				t.Fatalf("%d blocks: signer %v has %d records, want %d", blocks, a, count[a], want)
			}
		}
		if len(records) != 2*want+1 {
			t.Fatal("wrong records", records)
		}
	}
}

// Lists may have spaces, like those of the node.
func TestLists(t *testing.T) {
	var (
		a, b = common.Address{1}, common.Address{2}
		s    = new(signer)
	)
	parse := func(domains string) error {
		app := &cli.App{
			Flags:  []cli.Flag{signersFlag, domainsFlag, thresholdFlag, dnsFlag},
			Action: func(c *cli.Context) error { return s.setOthers(c, common.Hash{1}, a) },
		}
		return app.Run([]string{"", "--signers", a.Hex() + ", " + b.Hex(), "--threshold", "2", "--domains", domains, "--dns", "192.0.2.1:53, 192.0.2.2:53"})
	}
	if err := parse("a.example, b.example,"); err != nil {
		t.Fatal(err)
	}
	if d := s.config.Domains; len(d) != 2 || d[0] != "a.example" || d[1] != "b.example" {
		t.Fatalf("wrong domains %q", d)
	}
	if parse(" ") == nil {
		t.Fatal("accepted without a domain")
	}
}

// A single signer compares its node with others, because everybody has to follow its signatures.
func TestCompareNodes(t *testing.T) {
	tm := newTeam(t, 1, 1)
	s, own := tm.signers[0], tm.nodes[0]
	first, second := &fakeNode{chain: own.chain}, &fakeNode{chain: own.chain}
	s.checks = []checkNode{{first, "first"}, {second, "second"}}
	all := []*fakeNode{own, first, second}
	step := func(ok bool, signed ...uint64) {
		t.Helper()
		if err := s.step(ctx); (err == nil) != ok {
			t.Fatal("unexpected result", err)
		}
		if len(s.state.Signed) != len(signed) || len(tm.dns["s0.example"]) != len(signed) {
			t.Fatalf("signed %v, want %v", s.state.Signed, signed)
		}
		for i, n := range signed {
			if s.state.Signed[i] != block(first.chain, n) {
				t.Fatalf("signed %v, want %v", s.state.Signed, signed)
			}
		}
	}
	for _, n := range all {
		n.chain = n.chain.grow(25, 0)
	}
	step(true, 10)

	// The own node is cut off and goes on alone
	common := own.chain
	own.chain = common.grow(20, 1)
	step(false, 10) // the others do not have the block yet
	first.chain, second.chain = common.grow(20, 0), common.grow(20, 0)
	step(false, 10)
	own.chain = first.chain // it is back
	step(true, 10, 30)

	// Every single node counts
	for _, n := range all {
		n.chain = n.chain.grow(10, 0)
	}
	right := second.chain
	second.chain = common.grow(30, 1)
	step(false, 10, 30)
	second.chain, second.err = right, errors.New("offline")
	step(false, 10, 30)
	second.err = nil
	step(true, 10, 30, 40)
}

// Nothing is signed any more from the end block on.
func TestEndBlock(t *testing.T) {
	tm := newTeam(t, 1, 1)
	s, node := tm.signers[0], tm.nodes[0]
	s.config.EndBlock = 30
	node.chain = node.chain.grow(39, 0) // up to block 39
	if err := s.step(ctx); err != nil || len(s.state.Signed) != 1 || s.state.Signed[0].Number != 20 {
		t.Fatal("the last checkpoint is missing", err, s.state.Signed)
	}
	node.chain = node.chain.grow(20, 0)
	if err := s.step(ctx); err == nil || len(s.state.Signed) != 1 {
		t.Fatal("signed after the end", s.state.Signed)
	}
}
