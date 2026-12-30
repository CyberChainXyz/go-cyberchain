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
	"crypto/ecdsa"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"golang.org/x/net/dns/dnsmessage"
)

var testGenesis = common.Hash{1, 2, 3}

// zone is a DNS zone in memory.
type zone struct {
	mu      sync.Mutex
	records map[string][]string
	down    bool
	asked   int
}

func (z *zone) set(domain string, texts ...string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.records == nil {
		z.records = make(map[string][]string)
	}
	z.records[domain] = texts
}

func (z *zone) LookupTXT(_ context.Context, domain string) ([]string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.asked++
	if texts, ok := z.records[domain]; ok && !z.down {
		return texts, nil
	}
	return nil, errors.New("no such host")
}

func testKeys(n int) (keys []*ecdsa.PrivateKey, signers params.CheckpointSigners) {
	for i := 0; i < n; i++ {
		key, _ := crypto.GenerateKey()
		keys = append(keys, key)
		signers.Signers = append(signers.Signers, crypto.PubkeyToAddress(key.PublicKey))
		signers.Domains = append(signers.Domains, string(rune('a'+i))+".example")
	}
	signers.Threshold = n*2/3 + 1
	return
}

func record(t *testing.T, key *ecdsa.PrivateKey, cp core.Checkpoint) string {
	t.Helper()
	text, err := SignRecord(testGenesis, cp, key)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestRecord(t *testing.T) {
	key, _ := crypto.GenerateKey()
	cp := core.Checkpoint{Number: 7580920, Hash: common.Hash{0xaa, 31: 0xbb}}
	text := record(t, key, cp)
	if len(text) > 255 {
		t.Fatal("does not fit in one TXT string", len(text))
	}
	got, signer, err := ParseRecord(testGenesis, text)
	if err != nil || got != cp || signer != crypto.PubkeyToAddress(key.PublicKey) {
		t.Fatal(got, signer, err)
	}
	if _, signer, _ := ParseRecord(common.Hash{9}, text); signer == crypto.PubkeyToAddress(key.PublicKey) {
		t.Fatal("valid for another network")
	}
	for _, bad := range []string{
		"", "v=spf1 -all", "ccx-checkpoint1", text + " x", strings.Replace(text, "7580920", "-1", 1), strings.Replace(text, "7580920", "0", 1),
		strings.Replace(text, "7580920", "99999999999999999999", 1), text[:len(text)-1], text[:len(text)-2] + "zz", text[:len(text)-2] + "09",
	} {
		if _, _, err := ParseRecord(testGenesis, bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestValidateSigners(t *testing.T) {
	_, s := testKeys(7)
	for threshold, ok := range map[int]bool{0: false, 4: false, 5: true, 7: true, 8: false} {
		s.Threshold = threshold
		if (ValidateSigners(&s) == nil) != ok {
			t.Fatal("wrong answer for threshold", threshold)
		}
	}
	s.Threshold, s.Signers[1] = 5, s.Signers[0]
	if ValidateSigners(&s) == nil {
		t.Fatal("accepted the same signer twice")
	}
}

func TestCollector(t *testing.T) {
	keys, signers := testKeys(7)
	z := new(zone)
	c, err := NewCollector(testGenesis, signers, z)
	if err != nil {
		t.Fatal(err)
	}
	poll := func(want ...core.Checkpoint) {
		t.Helper()
		if err := c.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := c.Signed()
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	}
	if c.Poll(context.Background()) == nil {
		t.Fatal("no error although no domain could be read")
	}
	one, two, wrong := core.Checkpoint{Number: 120, Hash: common.Hash{1}}, core.Checkpoint{Number: 240, Hash: common.Hash{2}}, core.Checkpoint{Number: 240, Hash: common.Hash{3}}
	stranger, _ := crypto.GenerateKey()

	// Four signers, one of them repeated on many domains, and a stranger are not enough
	for i := 0; i < 4; i++ {
		z.set(signers.Domains[i], "v=spf1 -all", record(t, keys[i], one))
	}
	z.set(signers.Domains[4], record(t, keys[0], one), record(t, stranger, one))
	z.set(signers.Domains[5], record(t, keys[0], one), "ccx-checkpoint1 broken")
	poll()
	// The fifth on the domain of somebody else is
	z.set(signers.Domains[5], record(t, keys[6], one))
	poll(one)
	// Votes are remembered if a domain is gone, and the next block needs five again
	for i := 0; i < 5; i++ {
		z.set(signers.Domains[i])
	}
	poll(one)
	for i := 0; i < 4; i++ {
		z.set(signers.Domains[i], record(t, keys[i], two))
	}
	z.set(signers.Domains[4], record(t, keys[4], wrong))
	poll(one)
	// Only the first signature for a height counts
	z.set(signers.Domains[4], record(t, keys[4], two))
	poll(one)
	if s := c.Status()[4]; !s.TwoFold || s.Number != 240 {
		t.Fatal("double signature not reported", s)
	}
	z.set(signers.Domains[4], record(t, keys[5], two))
	poll(one, two)

	// The memory is limited
	for n := uint64(1); n < 100; n++ {
		z.set(signers.Domains[0], record(t, keys[0], core.Checkpoint{Number: 1000 * n}))
		c.Poll(context.Background())
	}
	if n := len(c.votes[signers.Signers[0]]); n != votesPerSigner {
		t.Fatal("wrong number of votes", n)
	}
}

// A blocked, wrong or outdated DNS server does not matter if another one works.
func TestCollectorResolvers(t *testing.T) {
	keys, signers := testKeys(4)
	cp := core.Checkpoint{Number: 120, Hash: common.Hash{1}}
	down, old, good := &zone{down: true}, new(zone), new(zone)
	for i, d := range signers.Domains {
		old.set(d, "nothing here")
		good.set(d, record(t, keys[i], cp))
	}
	c, _ := NewCollector(testGenesis, signers, down, old, good)
	for i := 0; i < 2; i++ {
		if err := c.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.Signed(); len(got) != 1 || got[0] != cp {
		t.Fatal("not found", got)
	}
}

// serveDNS answers over UDP and TCP like a real server. Long answers are cut off over UDP.
// If alias is set, the question is answered with a CNAME to this name, which has the texts.
func serveDNS(t *testing.T, texts []string, alias string) string {
	answer := func(query []byte, limit int) []byte {
		var m dnsmessage.Message
		if m.Unpack(query) != nil || len(m.Questions) != 1 {
			return nil
		}
		m.Response, m.Additionals = true, nil
		if m.Questions[0].Type == dnsmessage.TypeTXT {
			name := m.Questions[0].Name
			if alias != "" {
				target := dnsmessage.MustNewName(alias)
				m.Answers = append(m.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeCNAME, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.CNAMEResource{CNAME: target},
				})
				name = target
			}
			for _, text := range texts {
				m.Answers = append(m.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.TXTResource{TXT: []string{text}},
				})
			}
		}
		out, _ := m.Pack()
		if len(out) > limit {
			m.Truncated, m.Answers = true, nil
			out, _ = m.Pack()
		}
		return out
	}
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp", udp.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close(); tcp.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			udp.WriteTo(answer(buf[:n], 1232), from)
		}
	}()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 2048)
			if n, err := conn.Read(buf); err == nil && n > 2 {
				out := answer(buf[2:n], 65535)
				conn.Write(append([]byte{byte(len(out) >> 8), byte(len(out))}, out...))
			}
			conn.Close()
		}
	}()
	return udp.LocalAddr().String()
}

// One domain with a copy of the records of all seven signers, read over the network.
func TestNameserver(t *testing.T) {
	keys, signers := testKeys(7)
	var texts []string
	for n := uint64(1); n <= 3; n++ {
		for _, key := range keys {
			texts = append(texts, record(t, key, core.Checkpoint{Number: 1200000 * n, Hash: common.Hash{byte(n)}}))
		}
	}
	signers.Domains = []string{"checkpoint.example."}
	if _, err := Nameservers([]string{"dns.example:53"}); err == nil {
		t.Fatal("accepted a name instead of an address")
	}
	for _, alias := range []string{"", "records.example.org."} {
		servers, err := Nameservers([]string{serveDNS(t, texts, alias)})
		if err != nil {
			t.Fatal(err)
		}
		c, _ := NewCollector(testGenesis, signers, servers...)
		if err := c.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := c.Signed(); len(got) != 3 {
			t.Fatalf("wrong checkpoints with alias %q: %v", alias, got)
		}
	}
}

// Signatures for the end block or later ones do not count, whoever has the key.
func TestCollectorEnd(t *testing.T) {
	keys, signers := testKeys(1)
	signers.EndBlock = 120
	z := new(zone)
	c, err := NewCollector(testGenesis, signers, z)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, n := range []uint64{60, 119, 120, 180} {
		texts = append(texts, record(t, keys[0], core.Checkpoint{Number: n, Hash: common.Hash{byte(n)}}))
	}
	z.set(signers.Domains[0], texts...)
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.Signed(); len(got) != 2 || got[1].Number != 119 {
		t.Fatal("wrong checkpoints", got)
	}
}

// The built-in signers have to be usable, and end some day.
func TestKnownSigners(t *testing.T) {
	signers := params.KnownCheckpointSigners(params.CyberGenesisHash)
	if signers == nil {
		t.Fatal("CyberChain has no signers")
	}
	if err := ValidateSigners(signers); err != nil {
		t.Fatal(err)
	}
	if hecate := params.CyberChainConfig.HecateBlock.Uint64(); signers.EndBlock <= hecate {
		t.Fatal("they end before the Hecate fork", signers.EndBlock)
	}
	if params.KnownCheckpointSigners(params.MainnetGenesisHash) != nil {
		t.Fatal("another network has signers")
	}
}
