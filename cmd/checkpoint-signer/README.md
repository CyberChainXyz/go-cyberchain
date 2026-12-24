# checkpoint-signer

Signs a block of the chain about every 10 minutes. Nodes that see enough signatures for a block do not accept a chain without
this block any more, even if it has more work. This protects against somebody who mines a longer chain in secret.

What a signer needs:

- an own, synchronised node that nobody else controls, started with `--checkpoints enforce`,
- an own key that is used for nothing else,
- a domain at Cloudflare, or an own DNS server.

## Setup

```sh
ccx account new --keystore keys                   # creates the key, note the address
echo 'the password' > password && chmod 600 password

CLOUDFLARE_API_TOKEN=... checkpoint-signer --rpc /path/to/ccx.ipc --key keys/UTC--... --password password \
  --state checkpoint-state.json --cloudflare.name checkpoint.example.org --cloudflare.zone ZONE_ID --first
```

`--first` is only for the very first start. The API token needs just the permission *Zone / DNS / Edit* for this zone.

With `--out records.txt` the program writes the TXT records to a file instead, one per line, for an own DNS server.
Use a TTL of 60 seconds.

## The state file

`checkpoint-state.json` remembers what was signed. **Never delete it, never restore an old copy, and never run the program twice
with the same key.** Otherwise the signer could sign two different blocks at the same height. If the file is lost, use a new key
and let the others replace the old one.

## Rules

- Blocks with a number that can be divided by 120 are signed when 120 blocks are on top of them. All signers must use the same
  `--interval`.
- A height is signed only once.
- A block is only signed if it comes after the last signed block on the same chain. If the node has changed to another chain,
  the program waits until enough other signers have signed on that chain. If this does not happen, the signers have to talk to
  each other. There are no new checkpoints meanwhile, but the network goes on.

## Settings of a node

| Flag | Meaning |
| --- | --- |
| `--checkpoints enforce` | refuse chains without the signed blocks, and serve the last one as the `finalized` block |
| `--checkpoints warn` | only write to the log (default) |
| `--checkpoints off` | ignore signatures and forget the stored checkpoints |
| `--checkpoints.signers`, `.domains`, `.threshold` | use other signers than the built-in ones |
| `--checkpoints.dns` | DNS servers to ask, if the usual ones are blocked |

`admin.checkpoints` in the console shows the last checkpoint and when each signer was last seen.

If a node finds itself on a wrong chain, it goes back on its own, but never by more than 1000 blocks. Beyond that it stops there
and asks for a decision in the log.
