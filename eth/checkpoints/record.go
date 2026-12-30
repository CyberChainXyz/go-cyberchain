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

// Package checkpoints collects signatures of old blocks from DNS. A block that enough of the known
// signers have signed is a checkpoint: the node does not accept a chain without it any more.
package checkpoints

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"crypto/ecdsa"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/crypto"
)

// A record is a DNS TXT record with the signature of one signer for one block:
//
//	ccx-checkpoint1 <number> <block hash> <signature>
//
// It does not matter which domain it comes from, because the signature tells who made it.
const recordPrefix = "ccx-checkpoint1"

var errNotARecord = errors.New("not a checkpoint record")

// digest returns the hash to sign. The first byte makes sure that it can never be the hash of a
// transaction, and the genesis hash that it is only valid for one network.
func digest(genesis common.Hash, cp core.Checkpoint) []byte {
	var number [8]byte
	binary.BigEndian.PutUint64(number[:], cp.Number)
	return crypto.Keccak256([]byte("\x19CyberChain signed checkpoint\n"), genesis[:], number[:], cp.Hash[:])
}

// SignRecord returns the TXT record for a checkpoint.
func SignRecord(genesis common.Hash, cp core.Checkpoint, key *ecdsa.PrivateKey) (string, error) {
	sig, err := crypto.Sign(digest(genesis, cp), key)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s %d %x %x", recordPrefix, cp.Number, cp.Hash, sig), nil
}

// ParseRecord reads a TXT record and returns who has signed it. Records for other purposes give
// errNotARecord.
func ParseRecord(genesis common.Hash, text string) (core.Checkpoint, common.Address, error) {
	fields := strings.Fields(text)
	if len(fields) == 0 || fields[0] != recordPrefix {
		return core.Checkpoint{}, common.Address{}, errNotARecord
	}
	fail := func(what string) (core.Checkpoint, common.Address, error) {
		return core.Checkpoint{}, common.Address{}, fmt.Errorf("invalid %s in checkpoint record", what)
	}
	if len(fields) != 4 {
		return fail("number of fields")
	}
	number, err := strconv.ParseUint(fields[1], 10, 63)
	if err != nil || number == 0 {
		return fail("block number")
	}
	hash, err := hex.DecodeString(fields[2])
	if err != nil || len(hash) != common.HashLength {
		return fail("block hash")
	}
	sig, err := hex.DecodeString(fields[3])
	if err != nil || len(sig) != crypto.SignatureLength {
		return fail("signature")
	}
	cp := core.Checkpoint{Number: number, Hash: common.BytesToHash(hash)}
	key, err := crypto.SigToPub(digest(genesis, cp), sig)
	if err != nil {
		return fail("signature")
	}
	return cp, crypto.PubkeyToAddress(*key), nil
}
