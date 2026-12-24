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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudflare/cloudflare-go"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

const (
	recordTTL    = 60 // seconds a DNS server may keep a record
	recordPrefix = "ccx-checkpoint1 "
)

// rpcNode asks a node over its API.
type rpcNode struct{ *rpc.Client }

func (n rpcNode) Head(ctx context.Context) (uint64, error) {
	var syncing interface{}
	if err := n.CallContext(ctx, &syncing, "eth_syncing"); err != nil {
		return 0, err
	}
	if syncing != false {
		return 0, fmt.Errorf("the node is not in sync")
	}
	var head hexutil.Uint64
	err := n.CallContext(ctx, &head, "eth_blockNumber")
	return uint64(head), err
}

func (n rpcNode) Hash(ctx context.Context, number uint64) (common.Hash, error) {
	var block *struct{ Hash common.Hash }
	if err := n.CallContext(ctx, &block, "eth_getBlockByNumber", hexutil.Uint64(number), false); err != nil || block == nil {
		return common.Hash{}, err
	}
	return block.Hash, nil
}

// filePublisher writes the records to a file, one per line, for an own DNS server. The file has only
// the own records, also if other signers use the same domain.
type filePublisher string

func (f filePublisher) Publish(_ context.Context, records []string, _ func(string) bool) error {
	tmp := filepath.Join(filepath.Dir(string(f)), "."+filepath.Base(string(f))+".tmp")
	if err := os.WriteFile(tmp, []byte(strings.Join(records, "\n")+"\n"), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, string(f))
}

// cloudflarePublisher stores the records at Cloudflare. The token needs only the permission
// "Zone - DNS - Edit" for this one zone.
type cloudflarePublisher struct {
	api  *cloudflare.API
	zone string
	name string
}

func newCloudflare(token, zone, name string) (*cloudflarePublisher, error) {
	api, err := cloudflare.NewWithAPIToken(token)
	if err != nil {
		return nil, err
	}
	return &cloudflarePublisher{api, zone, name}, nil
}

func (c *cloudflarePublisher) Publish(ctx context.Context, records []string, foreign func(string) bool) error {
	existing, err := c.api.DNSRecords(ctx, c.zone, cloudflare.DNSRecord{Type: "TXT", Name: c.name})
	if err != nil {
		return err
	}
	missing := make(map[string]bool)
	for _, r := range records {
		missing[r] = true
	}
	var old []cloudflare.DNSRecord // TXT records for other purposes or of other signers are left alone
	for _, e := range existing {
		content := strings.Trim(e.Content, `"`)
		if missing[content] {
			delete(missing, content)
		} else if e.Name == c.name && strings.HasPrefix(content, recordPrefix) && !foreign(content) {
			old = append(old, e)
		}
	}
	for _, r := range records {
		if !missing[r] {
			continue
		}
		record := cloudflare.DNSRecord{Type: "TXT", Name: c.name, Content: r, TTL: recordTTL}
		if len(old) > 0 {
			err = c.api.UpdateDNSRecord(ctx, c.zone, old[0].ID, record)
			old = old[1:]
		} else {
			_, err = c.api.CreateDNSRecord(ctx, c.zone, record)
		}
		if err != nil {
			return err
		}
	}
	for _, e := range old {
		if err := c.api.DeleteDNSRecord(ctx, c.zone, e.ID); err != nil {
			return err
		}
	}
	return nil
}
