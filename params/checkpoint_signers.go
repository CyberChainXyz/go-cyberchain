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

package params

import "github.com/ethereum/go-ethereum/common"

// CheckpointSigners are the people who sign old blocks, see the package eth/checkpoints.
type CheckpointSigners struct {
	Signers   []common.Address
	Domains   []string // names of the DNS TXT records with the signatures
	Threshold int      // number of signers that is needed
	EndBlock  uint64   // checkpoints are only used below this block, 0 for no end
}

// CyberChainCheckpointSigners are the signers for CyberChain. A single one is a temporary measure as
// long as the hash rate is low. It ends on its own about a year after the Hecate fork, also for nodes
// that are not upgraded until then.
var CyberChainCheckpointSigners = &CheckpointSigners{
	Signers:   []common.Address{common.HexToAddress("0xBa91F6b96e16484b8A5cA7C60b19F57a103D971F")},
	Domains:   []string{"checkpoint.cyberchain.xyz"},
	Threshold: 1,
	EndBlock:  11_250_000,
}

// KnownCheckpointSigners returns the signers for a network. Nil means that the network has none,
// and nodes follow only the proof of work.
func KnownCheckpointSigners(genesis common.Hash) *CheckpointSigners {
	switch genesis {
	case CyberGenesisHash:
		return CyberChainCheckpointSigners
	default:
		return nil
	}
}
