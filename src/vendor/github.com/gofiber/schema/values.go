package schema

import (
	"errors"
	"hash/maphash"
)

// errValuesLength is returned by DecodeValues for keys and values of
// different lengths.
var errValuesLength = errors.New("schema: keys and values differ in length")

const (
	// maxInlinePairs is how many pairs DecodeValues resolves, or groups, in
	// arrays on its own stack. More pairs take an array of indexPool or, past
	// maxPooledPairs, one allocated for the call.
	maxInlinePairs = 32
	// maxScanPairs is how many pairs are grouped by comparing each key with the
	// keys before it. For so few, hashing the keys for a table costs more than
	// comparing them. So few pairs also have smaller arrays of their own.
	maxScanPairs = 8
)

// pairIndex links the pairs with the same key without building a map. Only the
// pairs of a call that gives a key more than once, with others in between, need
// that (see cache.resolve).
//
// The fields that keys name tell most of them apart, see recent. The pairs before
// with the same key as another are found through an open-addressing table, or among
// a few pairs by comparing the keys. The keys come from the request, so the table
// hashes them as a Go map would, with a seed drawn per process (see pairSeed). It
// hashes them exactly, as they are grouped. No choice of keys can then pile them
// onto one slot.
//
// decodeGrouped sets the slices on the pairIndex where it lies, and the methods
// store no slices, only what goes into those, and mask. If one stored a slice
// through its pointer, the compiler would count that as a store to the heap and
// move the arrays decodeGrouped keeps on its stack there too.
type pairIndex struct {
	keys []string
	// table holds, for each key, the last of its pairs that find was asked for,
	// plus one, so that 0 marks a free slot. It is a power of two long and at most
	// half full, and nil for maxScanPairs pairs or fewer.
	table []int32
	// next holds, for each pair, the next pair with the same key plus one, or 0
	// for its key's last pair.
	next []int32
	mask uint64
	// recent holds the last pair that earlier was asked for whose key names a certain
	// direct path, plus one. Paths that many places apart share one.
	recent [64]int32
}

// pairSeed seeds the hash of pairIndex. Without it, an attacker could predict
// the hash and send enough colliding keys to make every insert probe past all
// the keys before it, which is quadratic in their number. The same would happen
// under a hash that makes distinct keys collide by construction, as a
// case-folding one does for keys that differ only in case.
var pairSeed = maphash.MakeSeed()

// pairHash is the hash pairIndex keeps key under.
func pairHash(key string) uint64 { return maphash.String(pairSeed, key) }

// indexSize returns the table length that indexes n pairs.
func indexSize(n int) int {
	size := 2
	for size < 2*n {
		size *= 2
	}
	return size
}

// index links the pairs with the same key through p.next. That and p.table must be
// zeroed. p.table must be indexSize(len(p.keys)) long, or nil for maxScanPairs pairs
// or fewer, and p.next len(p.keys) long.
//
// slots has what the first resolved keys name in the struct info describes, and
// index adds the others, see cache.find. It marks all but the first pair of a key
// as keyAgain or keyTaken, and that, if other pairs lie between them, as one whose
// values are to be gathered. The pairs of keys that name nothing it does not link.
//
// Keys that come more than once are mostly the columns of a table, row after row
// in the same order. So each key is first compared with the one that came after the
// earlier pair of the key before it, which saves looking it up.
func (p *pairIndex) index(c *cache, info *structMeta, slots []int32, resolved int) {
	if p.table != nil {
		p.mask = uint64(len(p.table) - 1)
	}
	keys, next, slots := p.keys, p.next[:len(p.keys)], slots[:len(p.keys)]
	like := 0 // the pair to compare the next key with
	for i, key := range keys {
		if i < resolved && slots[i] >= 0 {
			// For the keys to come. None is earlier, as resolve stops at such a one.
			p.earlier(i, slots[i])
			continue
		}
		var before int // the last pair with the same key
		if like < i && keys[like] == key {
			before = like
			like++
			if next[before] != 0 {
				before = p.last(c, info, before, i)
			}
		} else if i > 0 && keys[i-1] == key {
			before = i - 1
		} else {
			if i > resolved { // resolve found what the key names that it stopped at
				slots[i] = c.find(info, key)
			}
			if slots[i] == keyUnknown {
				continue
			}
			found := p.earlier(i, slots[i])
			if found == i {
				continue
			}
			before, like = p.tail(found), found+1
		}
		slot := slots[before]
		if slot == keyUnknown {
			slots[i] = keyUnknown
			continue
		}
		next[before] = int32(i + 1) //nolint:gosec // G115 - bounded by the number of pairs
		switch {
		case slot == keyTaken:
			slots[i] = keyTaken
		case before == i-1:
			slots[i] = keyAgain
		default:
			slots[i] = keyTaken
			for ; slot == keyAgain; slot = slots[before] {
				before--
			}
			slots[before] = apartSlot(slot) // the first pair of the key
		}
	}
}

// last returns the last pair before i with the same key, which pair j has, too, and
// others after it.
func (p *pairIndex) last(c *cache, info *structMeta, j, i int) int {
	// They are close if each row has a few.
	for range 4 {
		if j = int(p.next[j]) - 1; p.next[j] == 0 {
			return j
		}
	}
	return p.tail(p.earlier(i, c.find(info, p.keys[i])))
}

// tail returns the last pair linked to pair j, which is one that earlier returned.
// That has put a later one in its place, so no link is followed twice from there.
func (p *pairIndex) tail(j int) int {
	for p.next[j] != 0 {
		j = int(p.next[j]) - 1
	}
	return j
}

// earlier returns a pair before i with the same key, or i if there is none. slot is
// what the key names. It has to be asked for the first pair of each key.
func (p *pairIndex) earlier(i int, slot int32) int {
	if slot < 0 {
		return p.find(i)
	}
	recent := &p.recent[int(slot)%len(p.recent)]
	j := int(*recent) - 1
	*recent = int32(i + 1) //nolint:gosec // G115 - bounded by the number of pairs
	switch {
	case j < 0:
		return i
	case p.keys[j] == p.keys[i]:
		return j
	}
	// The keys spell a field differently, or name two that share the place. The table
	// is to hold every key that had it.
	p.find(j)
	return p.find(i)
}

// find is earlier for the keys that recent does not tell apart. It finds only pairs
// that it was asked for, but for a few pairs, of which it finds any.
func (p *pairIndex) find(i int) int {
	key := p.keys[i]
	if p.table == nil {
		for j := i - 1; j >= 0; j-- {
			if p.keys[j] == key {
				return j
			}
		}
		return i
	}
	for h := pairHash(key) & p.mask; ; h = (h + 1) & p.mask {
		j := int(p.table[h]) - 1
		if j < 0 || p.keys[j] == key {
			p.table[h] = int32(i + 1) //nolint:gosec // G115 - bounded by the number of pairs
			if j < 0 {
				return i
			}
			return j
		}
	}
}

// gather returns the values of the key whose first pair is i, if apartSlot gave that
// its slot. They are good until the next call.
func (p *pairs) gather(i int) []string {
	from, next, buf := p.values, p.next, p.buf
	for n := 0; ; {
		if n == len(buf) {
			size := n + 1
			for j := next[i]; j != 0; j = next[j-1] {
				size++
			}
			longer := make([]string, size)
			copy(longer, buf)
			// Never buf itself: the compiler would move what it lay in to the heap.
			p.buf, buf = longer, longer
		}
		buf[n] = from[i]
		n++
		if i = int(next[i]) - 1; i < 0 {
			return buf[:n:n]
		}
	}
}
