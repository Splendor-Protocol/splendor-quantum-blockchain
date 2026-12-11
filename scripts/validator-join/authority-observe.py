#!/usr/bin/env python3
"""Assert the validator authority switch on a live lab chain.

For heights FROM..TO on every node URL given:

  * every node returns the same hash, state root and producer;
  * heights link to their parents;
  * at and below the checkpoint H every block was sealed by the retired key,
    and block H is the pinned block;
  * above H every block was sealed by a replacement key, carries a qc_root
    and a quorum of votes from replacement keys only (a one-member set still
    needs its one vote), and block H+1 names the pinned block as its parent.

Usage:
  authority-observe.py --checkpoint H --block-hash HEX --retired SQ:.. \\
      --replacement SQ:..[,SQ:..] --from A --to B URL [URL...]

Exits non-zero with a diagnosis on the first window that fails.
"""

import argparse
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from observe import fetch_block, summarise  # noqa: E402


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("nodes", nargs="+")
    ap.add_argument("--checkpoint", type=int, required=True)
    ap.add_argument("--block-hash", required=True)
    ap.add_argument("--retired", required=True)
    ap.add_argument("--replacement", required=True)
    ap.add_argument("--from", dest="lo", type=int, required=True)
    ap.add_argument("--to", dest="hi", type=int, required=True)
    args = ap.parse_args()

    H = args.checkpoint
    pinned = args.block_hash.lower()
    replacement = set(args.replacement.split(","))
    quorum = (len(replacement) * 2) // 3 + 1
    failures = []
    prev = None

    for h in range(args.lo, args.hi + 1):
        views = {n: summarise(fetch_block(n, h)) for n in args.nodes}
        ref_node, ref = next(iter(views.items()))
        for node, v in views.items():
            for field in ("hash", "state_root", "producer", "qc_root"):
                if v[field] != ref[field]:
                    failures.append(f"height {h}: {node} {field}={v[field]} but {ref_node} has {ref[field]}")
        if prev is not None and ref["prev"] != prev:
            failures.append(f"height {h}: prev {ref['prev'][:16]} does not link to {prev[:16]}")
        prev = ref["hash"]
        voters = {vt["by"] for vt in ref["votes"]}
        if h <= H:
            if ref["producer"] != args.retired:
                failures.append(f"height {h}: sealed by {ref['producer']}, the historical producer is {args.retired}")
            if h == H and ref["hash"] != pinned:
                failures.append(f"height {h}: hash {ref['hash']} is not the pinned checkpoint {pinned}")
        else:
            if ref["producer"] not in replacement:
                failures.append(f"height {h}: sealed by {ref['producer']}, not a replacement key")
            if not ref["qc_root"]:
                failures.append(f"height {h}: no certificate above the checkpoint")
            if not voters <= replacement:
                failures.append(f"height {h}: votes from outside the replacement set: {sorted(voters - replacement)}")
            if len(voters) < quorum:
                failures.append(f"height {h}: {len(voters)} replacement votes, need {quorum}")
            if h == H + 1 and ref["prev"] != pinned:
                failures.append(f"height {h}: parent {ref['prev']} is not the pinned block {pinned}")
            for vt in ref["votes"]:
                if vt["block"] != ref["hash"] or vt["height"] != h:
                    failures.append(f"height {h}: vote from {vt['by']} is for another block")
        tag = "pinned" if h == H else ("historical" if h < H else "replacement")
        print(f"  h={h:<5} {tag:<11} producer={ref['producer'][:14]}… votes={len(voters)} "
              f"qc={'yes' if ref['qc_root'] else 'no':<3} hash={ref['hash'][:12]}…")

    if failures:
        print("\nFAILURES:", file=sys.stderr)
        for f in failures:
            print(f"  - {f}", file=sys.stderr)
        sys.exit(1)
    print(f"\nOK: heights {args.lo}..{args.hi} agree on {len(args.nodes)} node(s); "
          f"retired key up to {H}, replacement set with certificates above it.")


if __name__ == "__main__":
    main()
