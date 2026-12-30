# checkpoint-signer

Signs a block of the chain every 60 blocks. That is about every 10 minutes after the Hecate fork, with a block every 10 seconds. Nodes that see enough signatures for a block do not accept a chain without
this block any more, even if it has more work. This protects against somebody who mines a longer chain in secret.

## CyberChain has a single signer for now

This is a temporary measure as long as the hash rate is low. The built-in list has one signer, whose signature is enough, and the
domain `checkpoint.cyberchain.xyz`. Nodes ignore checkpoints from block 11,250,000 on, about a year after the Hecate fork, and then
follow only the work again. To stop earlier, stop this program: there are no new checkpoints then, and the chain goes on. A longer
time or other signers need a new release.

A single signer can't take coins or create them, but it decides which chain the nodes follow. So:

- **Compare several nodes.** `--check URL,URL` names other nodes, and a block is only signed if all of them have it too. The option
  is required if one signature is enough. Use nodes on other machines and networks, with own connections to the big miners.
  Otherwise they are cut off together with the own node, and the comparison means nothing.
- **Keep the key away from public servers.** Whoever has it can choose the chain.
- **There is no way back from a wrong signature.** The nodes have accepted it already, so `--change-to` is refused. If the network has
  to follow another chain, a release with another key is needed.

What a signer needs:

- an own, synchronised node that nobody else controls, started with `--checkpoints enforce`,
- an own key that is used for nothing else,
- a domain at Cloudflare, or an own DNS server.

## Setup

```sh
ccx account new --keystore keys                   # creates the key, note the address
echo 'the password' > password && chmod 600 password

CLOUDFLARE_API_TOKEN=... checkpoint-signer --rpc /path/to/ccx.ipc --key keys/UTC--... --password password \
  --check http://10.0.0.2:8545,http://10.0.0.3:8545 --state checkpoint-state.json --cloudflare.name checkpoint.example.org --cloudflare.zone ZONE_ID --first
```

`--first` is only for the very first start. The API token needs just the permission *Zone / DNS / Edit* for this zone.

A token can always change the whole zone, so do not use the zone of an important website. Point the name to another zone instead,
with a CNAME that is created once by hand, and let the program write there: `checkpoint.example.org` → CNAME →
`checkpoint.other-zone.example`. Nodes follow the CNAME.

With `--out records.txt` the program writes the TXT records to a file instead, one per line, for an own DNS server.
Use a TTL of 60 seconds.

Every signer should have an own domain. If one is blocked or lost, the others still work. Several signers can share a name at
Cloudflare, because the program leaves the records of the other signers alone. A file of `--out` has only the own records.

## The state file

`checkpoint-state.json` remembers what was signed. **Never delete it, never restore an old copy, and never run the program twice
with the same key.** Otherwise the signer could sign two different blocks at the same height. If the file is lost, use a new key
and let the others replace the old one.

## Rules

- Blocks with a number that can be divided by 60 are signed when 60 blocks are on top of them. All signers must use the same
  `--interval`.
- A height is signed only once, and only if all nodes of `--check` are in sync and have the same block.
- A block is only signed if it comes after the last signed block on the same chain. If the node has changed to another chain,
  the program waits until enough other signers have signed on that chain. If this does not happen, see below. There are no new
  checkpoints meanwhile, but the network goes on.

## If the signers are split

If the signers have signed different blocks, for example 4 against 3, no block gets enough signatures, and the log says
`the node is not on the chain that was signed`. Then:

1. **Talk to the other signers** over a channel where you know who is speaking. Find out why the chain has split, and agree on
   one chain and on one block of it, with its number and hash. All of you must choose the same chain.
2. Check that your own node is on this chain.
3. If your program has signed another chain: stop it, and run it once with the same options and `--change-to NUMBER:HASH`.
   It shows where the other signers are, checks the block, and exits.
4. Start it again without `--change-to`.

If you have chosen a chain, but the others agree on another one before you have signed again, nothing needs to be done: the program
goes on as soon as this chain has a checkpoint. You can also repeat step 3 with the other chain.

The change is refused if the old chain could still get a checkpoint, for example because some signers are offline. Wait for them
then. The check believes what the other signers have published. **If one of them may be cheating, do not change:** in the worst
case both chains get a checkpoint. The decision is recorded in the state file.

## Settings of a node

| Flag | Meaning |
| --- | --- |
| `--checkpoints enforce` | refuse chains without the signed blocks, and serve the last one as the `finalized` block (default) |
| `--checkpoints warn` | only write to the log |
| `--checkpoints off` | ignore signatures and forget the stored checkpoints |
| `--checkpoints.signers`, `.domains`, `.threshold` | use other signers than the built-in ones |
| `--checkpoints.dns` | DNS servers to ask, if the usual ones are blocked |

`admin.checkpoints` in the console shows the last checkpoint and when each signer was last seen.

If a node finds itself on a wrong chain, it goes back on its own, but never by more than 1000 blocks. Beyond that it stops there
and asks for a decision in the log. It does the same if it would have to execute more than 100000 old blocks again, or blocks from
before its snap sync.

Light clients can't use checkpoints. They refuse to start with these settings.
