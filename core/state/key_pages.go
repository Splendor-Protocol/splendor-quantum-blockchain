package state

import "sort"

// Keys in a page share one byte arena. Only pages receiving new keys are
// repacked. Each new index shares the other pages with its predecessor.
type keyPage struct {
	arena []byte
	offs  []uint64
	end   int // exclusive global leaf position
}

func (p keyPage) key(i int) []byte { return p.arena[p.offs[i]:p.offs[i+1]] }
func (p keyPage) count() int       { return len(p.offs) - 1 }

func packKeyPages(arena []byte, offsets []uint64) []keyPage {
	count := len(offsets) - 1
	if count <= 0 {
		return nil
	}
	pages := make([]keyPage, 0, (count-1)/digestPage+1)
	for start := 0; start < count; start += digestPage {
		end := min(start+digestPage, count)
		pages = append(pages, keyPage{arena: arena, offs: offsets[start : end+1], end: end})
	}
	return pages
}

type keyInsertion struct {
	position int
	key      string
}

// The insertion positions refer to the old tree and arrive in key order.
func insertKeys(base []keyPage, additions []keyInsertion) []keyPage {
	pages := make([]keyPage, 0, len(base)+1)
	if len(base) == 0 {
		base = []keyPage{{offs: []uint64{0}}}
	}
	next, count := 0, 0
	for j, p := range base {
		first := next
		for next < len(additions) && (additions[next].position < p.end || j == len(base)-1) {
			next++
		}
		if next == first {
			count += p.count()
			p.end = count
			pages = append(pages, p)
			continue
		}
		total := p.count() + next - first
		var arena []byte
		offsets := make([]uint64, 1, total+1)
		add := func(b []byte) { arena = append(arena, b...); offsets = append(offsets, uint64(len(arena))) }
		start := p.end - p.count()
		for i := 0; i <= p.count(); i++ {
			for first < next && additions[first].position == start+i {
				add([]byte(additions[first].key))
				first++
			}
			if i < p.count() {
				add(p.key(i))
			}
		}
		// Split evenly so either half has room for further inserts.
		groups := (total-1)/digestPage + 1
		width := (total-1)/groups + 1
		for lo := 0; lo < total; lo += width {
			hi := min(lo+width, total)
			count += hi - lo
			pages = append(pages, keyPage{arena: arena, offs: offsets[lo : hi+1], end: count})
		}
	}
	return pages
}

func (t *leafTree) keyBytes(i int) []byte {
	p := t.keys[sort.Search(len(t.keys), func(j int) bool { return t.keys[j].end > i })]
	return p.key(i - (p.end - p.count()))
}

func (t *leafTree) find(key string) (int, bool) {
	if t == nil || len(t.keys) == 0 {
		return 0, false
	}
	j := sort.Search(len(t.keys), func(j int) bool { p := t.keys[j]; return string(p.key(p.count()-1)) >= key })
	if j == len(t.keys) {
		return t.size(), false
	}
	p := t.keys[j]
	i := sort.Search(p.count(), func(i int) bool { return string(p.key(i)) >= key })
	return p.end - p.count() + i, string(p.key(i)) == key
}
