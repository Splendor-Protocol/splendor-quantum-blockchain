package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
)

// rootChunkLeaves is the width of the aligned subtrees reduceRoot hashes in
// parallel. It must be a power of two of at least 2; anything else hashes
// sequentially. A variable so tests can drive small chunks.
var rootChunkLeaves = 4096

// rootWorkers is how many goroutines reduceRoot hashes chunks with.
var rootWorkers = func() int {
	return min(runtime.GOMAXPROCS(0), 8)
}

// leafTree is one immutable view of the committed leaf set: every leaf key in
// sorted order, each leaf's digest, and the Merkle root over them. Nothing
// mutates a tree once it is built — a commit installs a new one — so a reader
// holding a tree can walk it without the StateDB lock.
//
// Keys and digests use immutable pages shared between successive roots.
type leafTree struct {
	keys    []keyPage
	keySize uint64
	count   int
	chunks  [][][32]byte // leaf digests in aligned, immutable pages
	upper   [][][32]byte // upper[0] contains one root per page
	root    [32]byte
}

// size is the number of leaves. A nil tree (a simulation sandbox) has none.
func (t *leafTree) size() int {
	if t == nil {
		return 0
	}
	return t.count
}

// rootOrEmpty is the tree's root, or the empty-state root for a nil tree.
func (t *leafTree) rootOrEmpty() [32]byte {
	if t == nil {
		return stateEmptyRoot
	}
	return t.root
}

// Fixed page width is local indexing metadata. Every committed root uses the original pairing rule.
const digestPage = 1024

func (t *leafTree) digest(i int) [32]byte { return t.chunks[i/digestPage][i%digestPage] }

func indexedTree(arena []byte, offs []uint64, leaves [][32]byte) *leafTree {
	t := &leafTree{keys: packKeyPages(arena, offs), keySize: uint64(len(arena)), count: len(leaves), root: stateEmptyRoot}
	if len(leaves) == 0 {
		return t
	}
	count := (len(leaves)-1)/digestPage + 1
	t.chunks = make([][][32]byte, count)
	roots := make([][32]byte, count)
	for i := range roots {
		lo := i * digestPage
		t.chunks[i] = leaves[lo:min(lo+digestPage, len(leaves))]
	}
	t.buildUpper(roots, nil)
	return t
}

// Reuse the root of every aligned digest page shared with the previous view.
func (t *leafTree) buildUpper(roots [][32]byte, reused []bool) {
	count := len(roots)
	var next atomic.Int64
	var workers sync.WaitGroup
	for range max(1, min(rootWorkers(), count)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			scratch := make([][32]byte, digestPage/2)
			for {
				i := int(next.Add(1)) - 1
				if i >= count {
					return
				}
				if len(reused) == 0 || !reused[i] {
					roots[i] = reduceInto(t.chunks[i], scratch)
				}
			}
		}()
	}
	workers.Wait()
	t.upper = append(t.upper, roots)
	for len(roots) > 1 {
		up := make([][32]byte, (len(roots)+1)/2)
		for i := range up {
			up[i] = parentDigest(roots, i)
		}
		t.upper = append(t.upper, up)
		roots = up
	}
	t.root = roots[0]
}

func parentDigest(level [][32]byte, parent int) [32]byte {
	left := 2 * parent
	if left+1 == len(level) {
		return level[left]
	}
	return internalHash(level[left], level[left+1])
}

func (t *leafTree) key(i int) string { return string(t.keyBytes(i)) }

// leafTreeBuilder assembles a tree from leaves supplied in strictly increasing
// key order, which is the order LevelDB iterates in.
type leafTreeBuilder struct {
	arena []byte
	offs  []uint64
	dig   [][32]byte
}

func (b *leafTreeBuilder) add(key []byte, d [32]byte) error {
	if len(b.offs) == 0 {
		b.offs = append(b.offs, 0)
	}
	if n := len(b.dig); n > 0 {
		if prev := b.arena[b.offs[n-1]:]; bytes.Compare(prev, key) >= 0 {
			return fmt.Errorf("state: leaf key %q does not sort after %q", key, prev)
		}
	}
	// Guard the host slice capacity before allocating. Offsets are local metadata.
	if len(key) > math.MaxInt-len(b.arena) {
		return errors.New("state: leaf keys exceed the host address space")
	}
	b.arena = append(b.arena, key...)
	b.offs = append(b.offs, uint64(len(b.arena)))
	b.dig = append(b.dig, d)
	return nil
}

func (b *leafTreeBuilder) build() *leafTree {
	if len(b.offs) == 0 {
		b.offs = []uint64{0}
	}
	return indexedTree(b.arena, b.offs, b.dig)
}

// leafTreeFromIndex builds the tree over a leaf index (key -> value hash), as
// a snapshot import holds it.
func leafTreeFromIndex(index map[string][32]byte) (*leafTree, error) {
	keys := make([]string, 0, len(index))
	size := 0
	for k := range index {
		keys = append(keys, k)
		if len(k) > math.MaxInt-size {
			return nil, errors.New("state: leaf keys exceed the host address space")
		}
		size += len(k)
	}
	sort.Strings(keys)
	b := leafTreeBuilder{
		arena: make([]byte, 0, size),
		offs:  make([]uint64, 0, len(keys)+1),
		dig:   make([][32]byte, 0, len(keys)),
	}
	for _, k := range keys {
		if err := b.add([]byte(k), leafDigest(k, index[k])); err != nil {
			return nil, err
		}
	}
	return b.build(), nil
}

// leafWrite is one value the pending layer would commit, in commit order.
type leafWrite struct {
	key  string
	data []byte
	hash [32]byte // SHA3-256 of data
}

// leafChange is one leaf a commit sets: its key and its new digest.
type leafChange struct {
	key string
	dig [32]byte
}

// changeSet reduces ordered writes to the change set a tree applies: one entry
// per key, sorted, the last write to a key winning as it does in the commit
// batch.
func changeSet(writes []leafWrite) []leafChange {
	if len(writes) == 0 {
		return nil
	}
	last := make(map[string]int, len(writes))
	for i, w := range writes {
		last[w.key] = i
	}
	out := make([]leafChange, 0, len(last))
	for k, i := range last {
		out = append(out, leafChange{key: k, dig: leafDigest(k, writes[i].hash)})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].key < out[b].key })
	return out
}

func equalChanges(a, b []leafChange) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// apply returns the tree with delta applied — each change replaces an
// existing leaf's digest or inserts a new leaf — and leaves t as it was. delta
// must be sorted with no repeated key, as changeSet returns it.
//
// The work is one pass over the leaf arrays plus reduceRoot. Leaves are
// addressed by position in key order, so a key inserted anywhere but the end
// shifts every pair after it; that is why the internal levels are rehashed in
// full rather than patched.
func (t *leafTree) apply(delta []leafChange) (*leafTree, error) {
	if len(delta) == 0 {
		return t, nil
	}
	n := t.size()
	pos := make([]int, len(delta))
	found := make([]bool, len(delta))
	inserts, insertBytes := 0, 0
	for i, c := range delta {
		pos[i], found[i] = t.find(c.key)
		if !found[i] {
			inserts++
			if len(c.key) > math.MaxInt-insertBytes {
				return nil, errors.New("state: leaf keys exceed the host address space")
			}
			insertBytes += len(c.key)
		}
	}

	if inserts == 0 {
		unchanged := true
		for i, c := range delta {
			if t.digest(pos[i]) != c.dig {
				unchanged = false
				break
			}
		}
		if unchanged {
			return t, nil
		}
		// Rehash only pages containing changed balances and their ancestors.
		copyTree := *t
		copyTree.chunks = append([][][32]byte(nil), t.chunks...)
		copyTree.upper = make([][][32]byte, len(t.upper))
		for i, level := range t.upper {
			copyTree.upper[i] = append([][32]byte(nil), level...)
		}
		var changed []int
		for i, c := range delta {
			page := pos[i] / digestPage
			if len(changed) == 0 || changed[len(changed)-1] != page {
				copyTree.chunks[page] = append([][32]byte(nil), t.chunks[page]...)
				changed = append(changed, page)
			}
			copyTree.chunks[page][pos[i]%digestPage] = c.dig
		}
		scratch := make([][32]byte, digestPage/2)
		for _, page := range changed {
			copyTree.upper[0][page] = reduceInto(copyTree.chunks[page], scratch)
		}
		for depth := 1; depth < len(t.upper); depth++ {
			parents := changed[:0]
			for _, i := range changed {
				p := i / 2
				if len(parents) > 0 && parents[len(parents)-1] == p {
					continue
				}
				parents = append(parents, p)
				copyTree.upper[depth][p] = parentDigest(copyTree.upper[depth-1], p)
			}
			changed = parents
		}
		copyTree.root = copyTree.upper[len(t.upper)-1][0]
		return &copyTree, nil
	}

	if inserts > math.MaxInt-n {
		return nil, errors.New("state: too many leaves")
	}
	m := n + inserts
	result := &leafTree{count: m, keySize: uint64(insertBytes)}
	var keys []keyPage
	if t != nil {
		keys = t.keys
		result.keySize += t.keySize
	}
	additions := make([]keyInsertion, 0, inserts)
	for i, c := range delta {
		if !found[i] {
			additions = append(additions, keyInsertion{pos[i], c.key})
		}
	}
	result.keys = insertKeys(keys, additions)

	count := (m-1)/digestPage + 1
	result.chunks = make([][][32]byte, count)
	roots := make([][32]byte, count)
	reused := make([]bool, count)
	out := 0
	appendDigests := func(digests [][32]byte) {
		for len(digests) > 0 {
			page := out / digestPage
			if result.chunks[page] == nil {
				result.chunks[page] = make([][32]byte, 0, min(digestPage, m-out))
			}
			take := min(len(digests), cap(result.chunks[page])-len(result.chunks[page]))
			result.chunks[page] = append(result.chunks[page], digests[:take]...)
			out += take
			digests = digests[take:]
		}
	}
	copyBase := func(lo, hi int) {
		for lo < hi {
			page, offset := lo/digestPage, lo%digestPage
			take := min(hi-lo, len(t.chunks[page])-offset)
			if out%digestPage == 0 && offset == 0 && take == digestPage {
				target := out / digestPage
				result.chunks[target] = t.chunks[page]
				roots[target] = t.upper[0][page]
				reused[target] = true
				out += take
			} else {
				appendDigests(t.chunks[page][offset : offset+take])
			}
			lo += take
		}
	}
	next := 0
	for i, c := range delta {
		copyBase(next, pos[i])
		appendDigests([][32]byte{c.dig})
		next = pos[i]
		if found[i] {
			next++
		}
	}
	copyBase(next, n)
	result.buildUpper(roots, reused)
	return result, nil
}

// proofSteps walks leaf i up to the root, recording each sibling and the side
// it sits on. A carried odd node has no sibling and adds no step.
func (t *leafTree) proofSteps(ctx context.Context, i int) ([]MerkleStep, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	level := t.chunks[i/digestPage]
	var steps []MerkleStep
	idx := i % digestPage
	for len(level) > 1 {
		next := make([][32]byte, 0, (len(level)+1)/2)
		for j := 0; j < len(level); j += 2 {
			if j&8191 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if j+1 == len(level) {
				next = append(next, level[j])
				break
			}
			left, right := level[j], level[j+1]
			next = append(next, internalHash(left, right))
			if idx == j {
				steps = append(steps, MerkleStep{Sibling: right, Left: false})
			} else if idx == j+1 {
				steps = append(steps, MerkleStep{Sibling: left, Left: true})
			}
		}
		idx /= 2
		level = next
	}
	idx = i / digestPage
	for _, level := range t.upper {
		sibling := idx ^ 1
		if sibling < len(level) {
			steps = append(steps, MerkleStep{Sibling: level[sibling], Left: sibling < idx})
		}
		idx /= 2
	}
	return steps, ctx.Err()
}

// reduceRoot is the Merkle root over leaf digests already in key order: pairs
// hash left to right and an odd last node is carried up unchanged, exactly as
// merkleRoot builds it.
//
// Large trees are hashed in parallel in aligned chunks of rootChunkLeaves
// leaves, and that is exact rather than an approximation. A full chunk starts
// at an even index on every level below its own root, so no pair straddles it
// and it never carries. The tail chunk is the last run on every level, so its
// carries are the tree's own. The level the chunks reduce to is therefore just
// their roots in order, and the rest is the ordinary reduction over those.
func reduceRoot(dig [][32]byte) [32]byte {
	n := len(dig)
	if n == 0 {
		return stateEmptyRoot
	}
	chunk, workers := rootChunkLeaves, rootWorkers()
	if workers < 2 || chunk < 2 || chunk&(chunk-1) != 0 || n <= chunk {
		return reduceInto(dig, make([][32]byte, (n+1)/2))
	}
	chunks := (n + chunk - 1) / chunk
	workers = min(workers, chunks)
	roots := make([][32]byte, chunks)
	var claim atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			scratch := make([][32]byte, (chunk+1)/2)
			for {
				c := int(claim.Add(1)) - 1
				if c >= chunks {
					return
				}
				lo := c * chunk
				roots[c] = reduceInto(dig[lo:min(lo+chunk, n)], scratch)
			}
		}()
	}
	wg.Wait()
	return reduceInto(roots, make([][32]byte, (chunks+1)/2))
}

// reduceInto hashes level up to its root without modifying it, using scratch
// (at least (len(level)+1)/2 entries) as the working level.
func reduceInto(level, scratch [][32]byte) [32]byte {
	if len(level) == 1 {
		return level[0]
	}
	m := 0
	for i := 0; i+1 < len(level); i += 2 {
		scratch[m] = internalHash(level[i], level[i+1])
		m++
	}
	if len(level)%2 == 1 {
		scratch[m] = level[len(level)-1]
		m++
	}
	for m > 1 {
		j := 0
		for i := 0; i+1 < m; i += 2 {
			scratch[j] = internalHash(scratch[i], scratch[i+1])
			j++
		}
		if m%2 == 1 {
			scratch[j] = scratch[m-1]
			j++
		}
		m = j
	}
	return scratch[0]
}
