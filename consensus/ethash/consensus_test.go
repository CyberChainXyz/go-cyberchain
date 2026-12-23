// Copyright 2017 The go-ethereum Authors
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

package ethash

import (
	crand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

type diffTest struct {
	ParentTimestamp    uint64
	ParentDifficulty   *big.Int
	CurrentTimestamp   uint64
	CurrentBlocknumber *big.Int
	CurrentDifficulty  *big.Int
}

func (d *diffTest) UnmarshalJSON(b []byte) (err error) {
	var ext struct {
		ParentTimestamp    string
		ParentDifficulty   string
		CurrentTimestamp   string
		CurrentBlocknumber string
		CurrentDifficulty  string
	}
	if err := json.Unmarshal(b, &ext); err != nil {
		return err
	}

	d.ParentTimestamp = math.MustParseUint64(ext.ParentTimestamp)
	d.ParentDifficulty = math.MustParseBig256(ext.ParentDifficulty)
	d.CurrentTimestamp = math.MustParseUint64(ext.CurrentTimestamp)
	d.CurrentBlocknumber = math.MustParseBig256(ext.CurrentBlocknumber)
	d.CurrentDifficulty = math.MustParseBig256(ext.CurrentDifficulty)

	return nil
}

func TestCalcDifficulty(t *testing.T) {
	file, err := os.Open(filepath.Join("..", "..", "tests", "testdata", "BasicTests", "difficulty.json"))
	if err != nil {
		t.Skip(err)
	}
	defer file.Close()

	tests := make(map[string]diffTest)
	err = json.NewDecoder(file).Decode(&tests)
	if err != nil {
		t.Fatal(err)
	}

	config := &params.ChainConfig{HomesteadBlock: big.NewInt(1150000)}

	for name, test := range tests {
		number := new(big.Int).Sub(test.CurrentBlocknumber, big.NewInt(1))
		diff := CalcDifficulty(config, test.CurrentTimestamp, &types.Header{
			Number:     number,
			Time:       test.ParentTimestamp,
			Difficulty: test.ParentDifficulty,
		})
		if diff.Cmp(test.CurrentDifficulty) != 0 {
			t.Error(name, "failed. Expected", test.CurrentDifficulty, "and calculated", diff)
		}
	}
}

func randSlice(min, max uint32) []byte {
	var b = make([]byte, 4)
	crand.Read(b)
	a := binary.LittleEndian.Uint32(b)
	size := min + a%(max-min)
	out := make([]byte, size)
	crand.Read(out)
	return out
}

func TestDifficultyCalculators(t *testing.T) {
	for i := 0; i < 5000; i++ {
		// 1 to 300 seconds diff
		var timeDelta = uint64(1 + rand.Uint32()%3000)
		diffBig := new(big.Int).SetBytes(randSlice(2, 10))
		if diffBig.Cmp(params.MinimumDifficulty) < 0 {
			diffBig.Set(params.MinimumDifficulty)
		}
		//rand.Read(difficulty)
		header := &types.Header{
			Difficulty: diffBig,
			Number:     new(big.Int).SetUint64(rand.Uint64() % 50_000_000),
			Time:       rand.Uint64() - timeDelta,
		}
		if rand.Uint32()&1 == 0 {
			header.UncleHash = types.EmptyUncleHash
		}
		bombDelay := new(big.Int).SetUint64(rand.Uint64() % 50_000_000)
		for i, pair := range []struct {
			bigFn  func(time uint64, parent *types.Header) *big.Int
			u256Fn func(time uint64, parent *types.Header) *big.Int
		}{
			{FrontierDifficultyCalculator, CalcDifficultyFrontierU256},
			{HomesteadDifficultyCalculator, CalcDifficultyHomesteadU256},
			{DynamicDifficultyCalculator(bombDelay), MakeDifficultyCalculatorU256(bombDelay)},
		} {
			time := header.Time + timeDelta
			want := pair.bigFn(time, header)
			have := pair.u256Fn(time, header)
			if want.BitLen() > 256 {
				continue
			}
			if want.Cmp(have) != 0 {
				t.Fatalf("pair %d: want %x have %x\nparent.Number: %x\np.Time: %x\nc.Time: %x\nBombdelay: %v\n", i, want, have,
					header.Number, header.Time, time, bombDelay)
			}
		}
	}
}

func BenchmarkDifficultyCalculator(b *testing.B) {
	x1 := makeDifficultyCalculator(big.NewInt(1000000))
	x2 := MakeDifficultyCalculatorU256(big.NewInt(1000000))
	h := &types.Header{
		ParentHash: common.Hash{},
		UncleHash:  types.EmptyUncleHash,
		Difficulty: big.NewInt(0xffffff),
		Number:     big.NewInt(500000),
		Time:       1000000,
	}
	b.Run("big-frontier", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			calcDifficultyFrontier(1000014, h)
		}
	})
	b.Run("u256-frontier", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			CalcDifficultyFrontierU256(1000014, h)
		}
	})
	b.Run("big-homestead", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			calcDifficultyHomestead(1000014, h)
		}
	})
	b.Run("u256-homestead", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			CalcDifficultyHomesteadU256(1000014, h)
		}
	})
	b.Run("big-generic", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			x1(1000014, h)
		}
	})
	b.Run("u256-generic", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			x2(1000014, h)
		}
	})
}

func TestBlockReward(t *testing.T) {
	config := params.CyberChainConfig
	var riseBlock int64 = config.RiseBlock.Int64()
	var hecateBlock int64 = config.HecateBlock.Int64()
	tests := []struct {
		number *big.Int
		reward *big.Int
	}{
		{big.NewInt(1), CyberBlockReward},
		{big.NewInt(1000), CyberBlockReward},
		{big.NewInt(riseBlock - 1), CyberBlockReward},

		// Rise fork
		{big.NewInt(riseBlock), RiseBlockReward},
		{big.NewInt(riseBlock + 1), RiseBlockReward},
		{big.NewInt(riseBlock + 1000), RiseBlockReward},

		{big.NewInt(hecateBlock - 100), RiseBlockReward},
		{big.NewInt(hecateBlock - 1), RiseBlockReward},

		// Hecate fork
		{big.NewInt(hecateBlock), HecateBlockReward},

		{big.NewInt(hecateBlock + 86400*365*4/10 - 1), HecateBlockReward},
		{big.NewInt(hecateBlock + 86400*365*4/10), new(big.Int).Div(HecateBlockReward, big.NewInt(2))},

		{big.NewInt(hecateBlock + 86400*365*4/10*2 - 1), new(big.Int).Div(HecateBlockReward, big.NewInt(2))},
		{big.NewInt(hecateBlock + 86400*365*4/10*2), new(big.Int).Div(HecateBlockReward, big.NewInt(4))},

		{big.NewInt(hecateBlock + 86400*365*4/10*20 - 1), big.NewInt(152587890625000)},
		{big.NewInt(hecateBlock + 86400*365*4/10*20), big.NewInt(76293945312500)},

		{big.NewInt(hecateBlock + 86400*365*4/10*40 - 1), big.NewInt(145519152)},
		{big.NewInt(hecateBlock + 86400*365*4/10*40), big.NewInt(72759576)},

		{big.NewInt(hecateBlock + 86400*365*4/10*60 - 1), big.NewInt(138)},
		{big.NewInt(hecateBlock + 86400*365*4/10*60), big.NewInt(69)},

		{big.NewInt(hecateBlock + 86400*365*4/10*65 - 1), big.NewInt(4)},
		{big.NewInt(hecateBlock + 86400*365*4/10*65), big.NewInt(2)},

		{big.NewInt(hecateBlock + 86400*365*4/10*66 - 1), big.NewInt(2)},
		{big.NewInt(hecateBlock + 86400*365*4/10*66), big.NewInt(1)},

		{big.NewInt(hecateBlock + 86400*365*4/10*67 - 1), big.NewInt(1)},
		{big.NewInt(hecateBlock + 86400*365*4/10*67), big.NewInt(0)},
	}
	for _, v := range tests {
		reward := calcBlockReward(config, v.number)
		if reward.Cmp(v.reward) != 0 {
			t.Error("calcBlockReward failed. Expected", v.reward, "and calculated", reward)
		}
	}
}

// TestHecateDifficultyTransition checks that the difficulty rules switch from Rise
// to Hecate exactly at the fork block.
func TestHecateDifficultyTransition(t *testing.T) {
	const (
		parentTime = 1000000
		step       = 1000 // one adjustment step, parentDiff / 2048
		parentDiff = 2048 * step
	)
	config := params.CyberChainConfig
	hecate := config.HecateBlock.Int64()

	tests := []struct {
		delta        uint64 // seconds since the parent
		uncles       bool   // whether the parent has uncles
		rise, hecate int64  // expected adjustment steps
	}{
		{1, false, 1, 1},
		{4, false, 0, 1},
		{8, false, -1, 1},
		{9, false, -1, 0},
		{18, false, -3, -1},
		{8, true, 0, 2},
		{9, true, 0, 1},
		{100000, false, -99, -99},
	}
	for i, test := range tests {
		for _, fork := range []struct {
			number, steps int64
		}{
			{hecate - 1, test.rise},
			{hecate, test.hecate},
			{hecate + 1, test.hecate},
		} {
			parent := &types.Header{
				Number:     big.NewInt(fork.number - 1),
				Time:       parentTime,
				Difficulty: big.NewInt(parentDiff),
				UncleHash:  types.EmptyUncleHash,
			}
			if test.uncles {
				parent.UncleHash = common.Hash{1}
			}
			have := CalcDifficulty(config, parentTime+test.delta, parent)
			if want := big.NewInt(parentDiff + fork.steps*step); have.Cmp(want) != 0 {
				t.Errorf("test %d, block %d: difficulty mismatch: have %v, want %v", i, fork.number, have, want)
			}
		}
	}
}
