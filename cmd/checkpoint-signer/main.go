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

// checkpoint-signer signs old blocks of the chain, so that nodes do not accept a chain without them
// any more. See README.md.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/cmd/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/eth/checkpoints"
	"github.com/ethereum/go-ethereum/internal/flags"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gofrs/flock"
	"github.com/urfave/cli/v2"
)

var (
	rpcFlag       = &cli.StringFlag{Name: "rpc", Usage: "IPC file or URL of your own node", Required: true}
	checkFlag     = &cli.StringFlag{Name: "check", Usage: "Comma separated URLs of other nodes. A block is only signed if all of them have it too. Needed if one signature is enough for a checkpoint"}
	keyFlag       = &cli.StringFlag{Name: "key", Usage: "Keystore file with the key of the signer", Required: true}
	passwordFlag  = &cli.StringFlag{Name: "password", Usage: "File with the password of the key", Required: true}
	stateFlag     = &cli.StringFlag{Name: "state", Usage: "File that remembers what was signed. Never delete it", Value: "checkpoint-state.json"}
	firstFlag     = &cli.BoolFlag{Name: "first", Usage: "Start without a state file. Only if this key has never signed a checkpoint"}
	changeFlag    = &cli.StringFlag{Name: "change-to", Usage: "Go on with another chain, given as number:hash of one of its blocks, and exit. Only after all signers have agreed on it"}
	dnsFlag       = &cli.StringFlag{Name: "dns", Usage: "Comma separated DNS servers (ip:port) to ask, instead of the one of the computer and some public ones"}
	outFlag       = &cli.StringFlag{Name: "out", Usage: "Write the TXT records to this file"}
	nameFlag      = &cli.StringFlag{Name: "cloudflare.name", Usage: "Update the TXT records of this domain at Cloudflare. The API token is read from CLOUDFLARE_API_TOKEN"}
	zoneFlag      = &cli.StringFlag{Name: "cloudflare.zone", Usage: "Zone ID of the domain at Cloudflare"}
	signersFlag   = &cli.StringFlag{Name: "signers", Usage: "Comma separated addresses of all signers (default: the built-in ones of the network)"}
	domainsFlag   = &cli.StringFlag{Name: "domains", Usage: "Comma separated domains of all signers"}
	thresholdFlag = &cli.IntFlag{Name: "threshold", Usage: "Number of signatures a checkpoint needs"}
	intervalFlag  = &cli.Uint64Flag{Name: "interval", Usage: "Blocks between two checkpoints, the same for all signers", Value: 60}
	depthFlag     = &cli.Uint64Flag{Name: "depth", Usage: "Blocks that must be on top of a block before it is signed", Value: 60}
)

func main() {
	app := flags.NewApp("signs checkpoints for CyberChain")
	app.Name = "checkpoint-signer"
	app.Flags = []cli.Flag{rpcFlag, checkFlag, keyFlag, passwordFlag, stateFlag, firstFlag, changeFlag, outFlag, nameFlag, zoneFlag,
		signersFlag, domainsFlag, thresholdFlag, dnsFlag, intervalFlag, depthFlag}
	app.Action = run
	if err := app.Run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(c *cli.Context) error {
	log.Root().SetHandler(log.LvlFilterHandler(log.LvlInfo, log.StreamHandler(os.Stderr, log.TerminalFormat(false))))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s := &signer{file: c.String(stateFlag.Name), interval: c.Uint64(intervalFlag.Name), depth: c.Uint64(depthFlag.Name)}
	if s.interval == 0 || s.depth == 0 {
		return fmt.Errorf("--interval and --depth must not be 0")
	}
	lock := flock.New(s.file + ".lock")
	if ok, err := lock.TryLock(); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("another checkpoint-signer is using %s, stop it first", s.file)
	}
	defer lock.Unlock()

	data, err := os.ReadFile(c.String(keyFlag.Name))
	if err != nil {
		return err
	}
	password, err := os.ReadFile(c.String(passwordFlag.Name))
	if err != nil {
		return err
	}
	key, err := keystore.DecryptKey(data, strings.TrimRight(string(password), "\r\n"))
	if err != nil {
		return err
	}
	s.key = key.PrivateKey

	switch token := os.Getenv("CLOUDFLARE_API_TOKEN"); {
	case c.IsSet(changeFlag.Name): // nothing is published
	case c.IsSet(outFlag.Name) == c.IsSet(nameFlag.Name):
		return fmt.Errorf("use either --out or --cloudflare.name")
	case c.IsSet(outFlag.Name):
		s.publisher = filePublisher(c.String(outFlag.Name))
	case token == "" || !c.IsSet(zoneFlag.Name):
		return fmt.Errorf("--cloudflare.name needs --cloudflare.zone and CLOUDFLARE_API_TOKEN")
	default:
		if s.publisher, err = newCloudflare(token, c.String(zoneFlag.Name), c.String(nameFlag.Name)); err != nil {
			return err
		}
	}

	client, err := rpc.DialContext(ctx, c.String(rpcFlag.Name))
	if err != nil {
		return err
	}
	defer client.Close()
	node := rpcNode{client}
	s.node = node
	genesis, err := node.Hash(ctx, 0)
	if err != nil {
		return err
	}
	if err := s.setOthers(c, genesis, key.Address); err != nil {
		return err
	}
	for _, url := range utils.SplitAndTrim(c.String(checkFlag.Name)) {
		other, err := rpc.DialContext(ctx, url)
		if err != nil {
			return err
		}
		defer other.Close()
		s.checks = append(s.checks, checkNode{rpcNode{other}, fmt.Sprintf("node %d of --check", len(s.checks)+1)})
	}
	if s.config.Threshold == 1 && len(s.checks) == 0 {
		return fmt.Errorf("one signature is enough for a checkpoint, so other nodes are needed to compare the blocks, see --check")
	}
	if err := s.load(genesis, c.Bool(firstFlag.Name)); err != nil {
		return err
	}
	if c.IsSet(changeFlag.Name) {
		to, err := parseBlock(c.String(changeFlag.Name))
		if err != nil {
			return err
		}
		if err := s.change(ctx, to); err != nil {
			return fmt.Errorf("not changed: %w", err)
		}
		log.Info("Changed. Start the program again without --change-to", "number", to.Number, "hash", to.Hash)
		return nil
	}
	log.Info("Signing checkpoints", "signer", key.Address, "genesis", genesis, "interval", s.interval, "depth", s.depth)

	for last := ""; ; {
		stepCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err := s.step(stepCtx)
		cancel()
		if err != nil && ctx.Err() == nil && err.Error() != last {
			log.Error("Can't sign", "err", err)
		}
		last = ""
		if err != nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(20 * time.Second):
		}
	}
}

// setOthers prepares reading the signatures of the other signers.
func (s *signer) setOthers(c *cli.Context, genesis common.Hash, own common.Address) error {
	signers := params.KnownCheckpointSigners(genesis)
	if c.IsSet(signersFlag.Name) {
		signers = &params.CheckpointSigners{
			Domains: utils.SplitAndTrim(c.String(domainsFlag.Name)), Threshold: c.Int(thresholdFlag.Name),
		}
		for _, a := range utils.SplitAndTrim(c.String(signersFlag.Name)) {
			if !common.IsHexAddress(a) {
				return fmt.Errorf("invalid address %q", a)
			}
			signers.Signers = append(signers.Signers, common.HexToAddress(a))
		}
	}
	if signers == nil {
		return fmt.Errorf("this network has no built-in signers, use --signers, --domains and --threshold")
	}
	member := false
	for _, a := range signers.Signers {
		member = member || a == own
	}
	if !member {
		return fmt.Errorf("the key %v is not one of the signers", own)
	}
	var resolvers []checkpoints.Resolver
	if c.IsSet(dnsFlag.Name) {
		var err error
		if resolvers, err = checkpoints.Nameservers(utils.SplitAndTrim(c.String(dnsFlag.Name))); err != nil {
			return err
		}
	}
	collector, err := checkpoints.NewCollector(genesis, *signers, resolvers...)
	s.others, s.config = collector, *signers
	return err
}

// parseBlock reads number:hash.
func parseBlock(text string) (core.Checkpoint, error) {
	var cp core.Checkpoint
	number, hash, _ := strings.Cut(text, ":")
	n, err := strconv.ParseUint(number, 10, 64)
	if err != nil {
		return cp, fmt.Errorf("%q is not of the form number:hash", text)
	}
	if err := cp.Hash.UnmarshalText([]byte(hash)); err != nil {
		return cp, fmt.Errorf("%q is not of the form number:hash: %v", text, err)
	}
	cp.Number = n
	return cp, nil
}
