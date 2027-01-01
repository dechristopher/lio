package schema

import (
	"math"
	"math/bits"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
)

// maxDirectPaths caps the nested entries precomputed per struct type. Structs
// that hold many others at several levels multiply the dotted chains, and
// without a cap build time and retained memory grow exponentially. Excess keys
// use the generic parser.
const maxDirectPaths = 512

// directPath is a key that leads to a field with no index and no map key on the
// way, parsed when the metadata is built.
type directPath struct {
	part pathPart // the whole path
	// provides has bit g set if a non-empty value under the key provides the
	// required group g, for the first 64 groups. hits lists all it settles.
	provides uint64
	hits     []requiredHit
	// key is the path as the names of its fields are written.
	key string
	// refused is set if ExactNames refuses the key in any spelling, because it
	// names an embedded struct.
	refused bool
	// defaulted is set if the field has a default option.
	defaulted bool
	// settable is set if setDirect sets the field, see finishDirect.
	settable bool
	// names is the bit that stands for the field in tally.named, if it is settable
	// and has a default option.
	names uint64
}

// parts returns the path as parsePathInfo returns one.
func (p *directPath) parts() []pathPart {
	return unsafe.Slice(&p.part, 1)
}

// buildDirectPaths precomputes the parsed paths of every key resolvable without
// runtime state, and their index. Those are the flat aliases and the dotted
// chains through nested structs, held by value or behind a pointer.
func (c *cache) buildDirectPaths(info *structMeta) {
	info.segments = 1
	if info.caseTwins {
		info.leads = ^uint64(0)
		return // only the segment walk tells which of two such twins a key reaches
	}
	// Counted first, so that the paths, their hops and their keys take an array
	// each.
	flat, nested, hopCount, keyLen := 0, 0, 0, 0
	var leads, below uint64 // below has the names of all fields with paths below them
	children := make([]*structMeta, len(info.fields))
	for i, f := range info.fields {
		if !reachableByName(info, f) {
			// With exact names, another case of its name can still lead to an embedded
			// struct that a field shadows. Such a key is unknown, or has an index that
			// no key may have. Only the parser tells.
			if info.foldedByName[f.aliasLower] == f && f.holdsFields() {
				leads |= firstBit(f.alias)
			}
			continue
		}
		if f.endsPath() {
			flat++
			hopCount++
		}
		child := c.directChild(f)
		children[i] = child
		if child == nil {
			if f.leadsOn() {
				leads |= firstBit(f.alias)
			}
			continue
		}
		below |= firstBit(f.alias)
		if child.leads != 0 {
			leads |= firstBit(f.alias)
		}
		info.segments = max(info.segments, child.segments+1)
		nested += len(child.direct)
		for i := range child.direct {
			hopCount += 1 + len(child.direct[i].part.hops)
			keyLen += len(f.alias) + 1 + len(child.direct[i].key)
		}
	}
	// The flat aliases all go in, whatever the cap, so that a key without a dot
	// names no field if it is not here.
	total := max(flat, min(flat+nested, maxDirectPaths))
	// The parser refuses a path of more than maxPathDepth fields with an error
	// of its own.
	if total < flat+nested || info.segments >= maxPathDepth {
		leads |= below
	}
	info.leads = leads
	if total < flat+nested {
		hopCount, keyLen = 0, 0 // they are for all paths, and append makes room for those that fit
	}

	paths := make([]directPath, 0, total)
	hops := make([]pathHop, 0, hopCount)
	keys := make([]byte, 0, keyLen)
	var hits []requiredHit
	var steps []farStep // of the last path through pointers, mostly those of the next
	add := func(key string, from int, part pathPart, refused bool) {
		part.hops = hops[from:len(hops):len(hops)]
		part.soleIndex = soleHopIndex(part.hops)
		if far := part.goFar(info.typ, steps); far != nil {
			steps = far.steps
		}
		p := directPath{part: part, key: key, refused: refused, defaulted: part.field.def != nil}
		first := len(hits)
		for n := range part.hops {
			if h, ok := info.hit(part.hops, n, true); ok {
				hits = append(hits, h)
				if h.group < 64 {
					p.provides |= 1 << h.group
				}
			}
		}
		p.hits = hits[first:]
		paths = append(paths, p)
	}
	for _, f := range info.fields {
		if reachableByName(info, f) && f.endsPath() {
			hops = append(hops, info.hopTo(f))
			add(f.alias, len(hops)-1, startPlace.to(info, f).part(f), info.exact && f.promotes())
			f.slot = int32(len(paths)) //nolint:gosec // G115 - bounded by the number of fields
		}
	}
	nest := func(f *fieldInfo, child *structMeta) {
		at := startPlace.to(info, f).into(f)
		for i := range child.direct[:min(len(child.direct), total-len(paths))] {
			p := &child.direct[i]
			if len(p.part.hops) >= maxPathDepth {
				continue // too deep with f, which the parser reports
			}
			from := len(hops)
			hops = append(append(hops, info.hopTo(f)), p.part.hops...)
			start := len(keys)
			keys = append(append(append(keys, f.alias...), '.'), p.key...)
			key := utils.UnsafeString(keys[start:len(keys):len(keys)])
			rest := place{offset: at.offset + uintptr(p.part.offset), ok: at.ok && p.part.placed}
			add(key, from, rest.part(p.part.field), p.refused || info.exact && f.promotes())
		}
	}
	// What lies behind a pointer comes last, so that it takes no other path's
	// place if there are too many.
	for _, kind := range [...]reflect.Kind{reflect.Struct, reflect.Pointer} {
		for i, f := range info.fields {
			if children[i] != nil && f.typ.Kind() == kind {
				nest(f, children[i])
			}
		}
	}
	// hits moved each time it grew. The paths take their share of the last one.
	hits = slices.Clip(hits)
	for i, first := 0, 0; i < len(paths); i++ {
		last := first + len(paths[i].hits)
		paths[i].hits = hits[first:last:last]
		first = last
	}
	info.direct = paths
	info.directIndex = newFoldIndex(paths)
}

// ownPath returns the direct path that is just the name of the field f. It is nil if
// there is none, or if f is of other metadata than info.
func (info *structMeta) ownPath(f *fieldInfo) *directPath {
	if i := uint(f.slot) - 1; i < uint(len(info.direct)) && info.direct[i].part.field == f { //nolint:gosec // G115 - 0 wraps to the highest
		return &info.direct[i]
	}
	return nil
}

// reachableByName reports whether f is the field that its name leads to in
// info. A name with a dot leads to none, as keys split there.
func reachableByName(info *structMeta, f *fieldInfo) bool {
	return info.fieldsByName[info.key(f)] == f && strings.IndexByte(f.alias, '.') < 0
}

// maxFarFields is the most fields that a struct behind a pointer can have, with
// those of the structs below it, for direct paths to go on there. A struct that
// leads back to itself has more, however few those of its type are, as each time
// around counts.
const maxFarFields = 64

// directChild returns the metadata of the struct f holds, or points to, if direct
// paths go on into its fields, and nil otherwise. That metadata can always be
// built: a struct cannot hold itself by value, and pointers to larger structs than
// maxFarFields allows are not followed.
func (c *cache) directChild(f *fieldInfo) *structMeta {
	if !f.holdsFields() {
		return nil
	}
	if f.typ.Kind() == reflect.Pointer && (!f.passable || fieldsLeft(f.typ.Elem(), maxFarFields) < 0) {
		return nil
	}
	return c.get(indirectType(f.typ)).structMeta
}

// fieldsLeft returns what is left of n after one is taken off for each field of
// the struct type t and of the structs that directChild can go on to from there.
// It stops as soon as that is negative.
func fieldsLeft(t reflect.Type, n int) int {
	n -= t.NumField()
	for i := 0; i < t.NumField() && n >= 0; i++ {
		f := t.Field(i)
		ft := f.Type
		if ft.Kind() == reflect.Pointer && (f.IsExported() || f.Anonymous) {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct {
			n = fieldsLeft(ft, n)
		}
	}
	return n
}

// leadsOn reports whether keys go on below f where no direct path follows: to
// an index, a map key, or the fields of a struct that directChild has not
// followed the pointer to.
func (f *fieldInfo) leadsOn() bool {
	return !f.endsPath() || f.holdsFields()
}

// holdsFields reports whether f is a struct, or a pointer to one, that keys name
// fields of.
func (f *fieldInfo) holdsFields() bool {
	return !f.whole && indirectType(f.typ).Kind() == reflect.Struct
}

// place is where a path has come to in the struct that it, or its part after an
// index, starts in.
type place struct {
	offset uintptr
	// ok is set if offset is where that lies in every such struct, and what
	// lies there can be set through a pointer to the struct. No pointer is on
	// the way then, nor an embedded one to allocate, and no named field that is
	// unexported.
	ok bool
}

// startPlace is the place of the struct itself.
var startPlace = place{ok: true}

// to returns the place of f, a field of the struct at p, which info describes.
// Whether f itself is exported is left to who sets it.
func (p place) to(info *structMeta, f *fieldInfo) place {
	return place{offset: p.offset + f.offset, ok: p.ok && f.placed && len(info.anonymousPtrFields) == 0}
}

// into returns the place of the struct that f, the field at p, holds. There is
// none for one that f points to, see farPart.
func (p place) into(f *fieldInfo) place {
	p.ok = p.ok && f.passable && f.typ.Kind() == reflect.Struct
	return p
}

// part returns the path part that ends at f, the field at p, without its hops.
func (p place) part(f *fieldInfo) pathPart {
	part := pathPart{field: f, index: -1, soleIndex: -1}
	if p.ok && p.offset <= math.MaxUint32 {
		part.placed, part.offset = true, uint32(p.offset)                                         //nolint:gosec // G115 - it fits
		part.kind, part.pointee, part.elems = uint8(f.fastKind), uint8(f.pointee), uint8(f.elems) //nolint:gosec // G115 - a kind fits
		part.way = f.way
	}
	return part
}

// farPart is how the decoder gets by offsets to a field that pointers lead to from
// the struct its path starts in, or that lies in a struct with embedded pointers.
// So it does to a slice of structs that the field itself points to.
type farPart struct {
	steps []farStep
	// part leads on to the field, or that slice, from where steps lead to. It has
	// no hops.
	part pathPart
}

// farStep is one pointer to a struct on the way, or that to the slice at its end. It is
// allocated if it is nil.
type farStep struct {
	offset uintptr      // where the pointer lies in the struct the steps before lead to
	typ    reflect.Type // what it points to
	// follows is set if the path goes on there. An embedded pointer is allocated
	// by any key for a field of its struct, see pathHop.
	follows bool
}

// goFar gives p, a part that starts in a struct of type t, a farPart, and returns
// that. It returns nil if p needs none, if the decoder does not get to such a field
// by offsets, or if there can be a nil pointer on the way that cannot be set. The
// farPart shares steps, those of another, if its own are the same.
func (p *pathPart) goFar(t reflect.Type, steps []farStep) *farPart {
	if p.placed {
		return nil
	}
	if far := p.field.far; far != nil && len(p.hops) == 1 {
		p.hops[0].far, p.way, p.stride = far, wayFar, far.part.stride
		return far
	}
	var own []farStep
	var offset uintptr
	for _, hop := range p.hops {
		for n, i := range hop.index {
			if t.Kind() == reflect.Pointer {
				own = append(own, farStep{offset: offset, typ: t.Elem(), follows: true})
				t, offset = t.Elem(), 0
			}
			if n == 0 && hop.ensure != nil {
				for _, e := range *hop.ensure {
					own = append(own, farStep{offset: offset + t.Field(e).Offset, typ: t.Field(e).Type.Elem()})
				}
			}
			field := t.Field(i)
			if !field.IsExported() && (!field.Anonymous || field.Type.Kind() == reflect.Pointer) {
				return nil
			}
			offset += field.Offset
			t = field.Type
		}
	}
	list := p.field.takesIndex()
	if list && t.Kind() == reflect.Pointer {
		own = append(own, farStep{offset: offset, typ: t.Elem(), follows: true})
		offset = 0
	}
	part := place{offset: offset, ok: true}.part(p.field)
	if list {
		part.stride = p.field.elemStride
	}
	if len(own) == 0 || !part.placed || !part.settable() && !part.namesEntry() && part.stride == 0 {
		return nil
	}
	if slices.Equal(own, steps) {
		own = steps
	}
	far := &farPart{steps: slices.Clip(own), part: part}
	p.hops[0].far, p.way, p.stride = far, wayFar, part.stride
	return far
}

// maxParsedHops is how many hops a part can have that layOut gives a farPart.
const maxParsedHops = 8

// layOut gives p, a part that the parser found, a farPart if that is worth it: if the path
// is kept for later keys, as kept tells, or if p has a single hop, whose farPart is there
// already. It is not worth it for many hops. They mostly lead through a type that leads back
// to itself, in so many ways that hardly two keys go the same one, and to go a way just once
// takes less field by field.
func (p *pathPart) layOut(t reflect.Type, kept bool) {
	if n := len(p.hops); n == 1 || kept && n <= maxParsedHops {
		p.goFar(t, nil)
	}
}

// follow returns the address of the field, or slice, that p, whose way is wayFar,
// leads to from the struct at base, and the way of the field.
func (p *pathPart) follow(base unsafe.Pointer, used *int) (at unsafe.Pointer, way uint8, err error) {
	far := p.hops[0].far
	if base, err = far.reach(base, used); err != nil {
		return nil, 0, err
	}
	return unsafe.Add(base, far.part.offset), far.part.way, nil
}

// reach returns the address that the steps lead to from the struct at base. It
// allocates what is not there as walkHops does, and counts it in used.
func (p *farPart) reach(base unsafe.Pointer, used *int) (unsafe.Pointer, error) {
	for i := range p.steps {
		s := &p.steps[i]
		ptr := (*unsafe.Pointer)(unsafe.Add(base, s.offset))
		if err := allocate(ptr, s.typ, used); err != nil {
			return nil, err
		}
		if s.follows {
			base = *ptr
		}
	}
	return base, nil
}

// The values a key resolves to, other than the index of its direct path.
const (
	keyUnknown = -1 - iota // names no field
	keyAgain               // the same key as the pair before, which takes its value
	keyTaken               // the same key as an earlier pair, which takes its value
	keyParsed              // parsePathInfo tells what it names
	keyApart               // keyParsed for a key whose values gather returns
)

// apartSlot turns the slot of a key into that of its first pair if gather returns
// its values, and that back. It is keyApart or less.
func apartSlot(slot int32) int32 { return keyApart + keyParsed - slot }

// missed returns what key, which no direct path has, resolves to.
func (info *structMeta) missed(key string) int32 {
	if !info.leadsOn(key) {
		return keyUnknown
	}
	return info.missedAhead(key)
}

// leadsOn reports whether key starts like one that leads on from a field.
func (info *structMeta) leadsOn(key string) bool {
	return key != "" && info.leads&firstBit(key) != 0
}

// missedAhead is missed for a key that starts like one that leads on.
func (info *structMeta) missedAhead(key string) int32 {
	// Every field a key without a dot can name has a direct path.
	if !info.caseTwins && strings.IndexByte(key, '.') < 0 {
		return keyUnknown
	}
	return keyParsed
}

// pathOf returns the direct path that key finds, or nil.
func (info *structMeta) pathOf(key string) *directPath {
	if i := info.directIndex.lookup(info.direct, key); i >= 0 {
		return &info.direct[i]
	}
	return nil
}

// refuses reports whether ExactNames refuses key, which found direct path i.
// Such a key names no field.
func (c *cache) refuses(info *structMeta, key string, i int32) bool {
	return c.refusesPath(info, key, &info.direct[i])
}

// refusesPath is refuses for a direct path itself.
func (c *cache) refusesPath(info *structMeta, key string, p *directPath) bool {
	return p.refused || key != p.key && c.spelledOther(key, p.parts(), info)
}

// resolve finds what each of keys names, and stores it in slots: the index of a
// direct path, keyUnknown, keyParsed, or keyAgain for the same key as the pair
// before. It reports whether a key may have pairs that lie apart, which only
// grouping them settles. It can stop at such a key, once it has stored what that
// names. n is how many keys it got through.
func (c *cache) resolve(info *structMeta, keys []string, slots []int32) (n int, apart bool) {
	var r resolution
	if n = info.resolveRun(keys, slots, &r, 0); n < len(keys) {
		return c.resolveRest(info, keys, slots, &r, n)
	}
	return n, r.parsed > 1 && c.parsedApart(keys, slots)
}

// resolveRest is resolve from the i-th key on, which resolveRun left. Few calls have such a
// key, and the others do not have to keep what this needs.
func (c *cache) resolveRest(info *structMeta, keys []string, slots []int32, r *resolution, i int) (n int, apart bool) {
	for ; i < len(keys); i = info.resolveRun(keys, slots, r, i+1) {
		k := keys[i]
		found := info.directIndex.lookup(info.direct, k)
		if found < 0 {
			if slots[i] = info.missed(k); slots[i] == keyParsed {
				r.parsed++
			}
			continue
		}
		if info.exact && c.refuses(info, k, found) {
			slots[i] = keyUnknown
			continue
		}
		slots[i] = found
		if r.add(found) {
			continue
		}
		if k != keys[i-1] {
			return i, true
		}
		// The values of a list mostly come one after the other.
		for slots[i] = keyAgain; i+1 < len(keys) && keys[i+1] == k; i++ {
			slots[i+1] = keyAgain
		}
	}
	return len(keys), r.parsed > 1 && c.parsedApart(keys, slots)
}

// resolution is what resolve keeps from key to key.
type resolution struct {
	// seen has a bit for each direct path that a key named. Paths 512 apart share one, as
	// they do for a struct with more fields than the cap. That can only ask for a grouping
	// that is not needed.
	seen [maxDirectPaths / 64]uint64
	// parsed is how many keys are keyParsed, and dot where the last one that resolveRun
	// told of has its first dot.
	parsed, dot int
}

// add adds a direct path to seen, and reports whether it was not there.
func (r *resolution) add(path int32) bool {
	word, bit := &r.seen[path>>6&(maxDirectPaths/64-1)], uint64(1)<<(path&63)
	was := *word
	*word = was | bit
	return was&bit == 0
}

// maxDotScan is how far into a key resolveRun looks for a dot, a byte at a time. The names
// of lists are shorter.
const maxDotScan = 32

// resolveRun is resolve for the keys from i on, up to the first that takes more than a look at
// the slot that foldIndex.lookup starts from. Few do. It returns the place of that key, or how
// many keys there are.
//
// It calls no other function, so that all it needs stays in registers.
func (info *structMeta) resolveRun(keys []string, slots []int32, r *resolution, i int) int {
	x := &info.directIndex
	slots = slots[:len(keys)]
	last := int32(-1) // the path of the key before, if that is written as the path's own
	for ; i < len(keys); i++ {
		k := keys[i]
		n := len(k)
		// Most of a request's headers name no field, for a struct that binds a few, and
		// their length alone tells it of most of those.
		if x.lens&lenBit(n) != 0 && n <= int(x.longest) {
			var a, b uint64 // as keyWords gives them
			if n >= 8 {
				a, b = swar.Load8(k, 0), swar.Load8(k, n-8)
			} else if n >= 4 {
				a = load4(k, 0) | load4(k, n-4)<<32
			} else if n > 0 {
				a = uint64(k[0]) | uint64(k[n>>1])<<8 | uint64(k[n-1])<<16
			}
			h := foldHash(a, b, n, x.mult)
			if n > 16 {
				for j := 8; j < n-8; j += 8 { // as foldMiddle does
					h = (bits.RotateLeft64(h, 29) ^ (swar.Load8(k, j) | caseBits)) * hashMult
				}
			}
			s := &x.slots[h>>(x.shift&63)]
			differ := (a ^ s.a) | (b ^ s.b)
			if int(s.n) == n && differ&^caseBits == 0 {
				found := s.path
				if n > 16 {
					key := info.direct[found].key
					for j := 8; j < n-8; j += 8 {
						differ |= swar.Load8(k, j) ^ swar.Load8(key, j)
					}
				}
				if differ == 0 {
					if found == last {
						if slots[i-1] == keyAgain {
							break // a long list, which resolveRest goes through for less
						}
						slots[i] = keyAgain
						continue
					}
					last = found
				} else {
					if n > 16 || !sameLetters(a, a^s.a) || !sameLetters(b, b^s.b) {
						break
					}
					last = -1
				}
				if info.exact && (differ != 0 || info.direct[found].refused) || !r.add(found) {
					break
				}
				slots[i] = found
				continue
			}
			if s.n >= 0 && !x.home {
				break
			}
		}
		slots[i], last = keyUnknown, -1
		if n > 0 && info.leads&firstBit(k) != 0 {
			// As missedAhead tells. Mostly, the key before had its dot at the same place.
			dot := r.dot
			if uint(dot) >= uint(n) || k[dot] != '.' {
				for dot = 0; dot < n && dot < maxDotScan && k[dot] != '.'; dot++ {
				}
				if dot == maxDotScan || info.caseTwins {
					break
				}
				if dot == n {
					continue
				}
				r.dot = dot
			}
			slots[i] = keyParsed
			r.parsed++
		}
	}
	return i
}

// sameLetters reports whether the bits in differ, which are all in caseBits, only change the
// case of letters in w.
func sameLetters(w, differ uint64) bool {
	return differ&^(swar.MatchRangeMask(w|caseBits, 'a', 'z')>>2) == 0
}

// partsOf returns the path of key, which info.missed says is keyParsed, or the error for
// a key that names no field, as one in a spelling that ExactNames refuses. depth is that
// of parseIndirect.
func (c *cache) partsOf(key string, info *structInfo, depth int) ([]pathPart, error) {
	parts, err := c.parseIndirect(key, info, depth)
	if err == nil && info.exact && c.spelledOther(key, parts, info.structMeta) {
		return nil, errInvalidPath
	}
	return parts, err
}

// find returns what resolve finds that key names.
func (c *cache) find(info *structMeta, key string) int32 {
	slot := info.directIndex.lookup(info.direct, key)
	if slot < 0 {
		return info.missed(key)
	}
	if info.exact && c.refuses(info, key, slot) {
		return keyUnknown
	}
	return slot
}

// hashMult is 2^64 divided by the golden ratio, made odd. A product with it has
// its top bits well mixed.
const hashMult uint64 = 0x9e3779b97f4a7c15

const (
	// maxRepeatScans is how many keys parsedApart compares with all those before
	// them. A client can choose keys that all look repeated.
	maxRepeatScans = 8
	// maxFilterPairs is how many pairs parsedApart looks for repeats among. For the
	// most, the filter takes 32 KB. More pairs are always grouped.
	maxFilterPairs = 8192
)

// parsedApart is what is left of resolve for the keys that parsePathInfo parses:
// it marks those that repeat the key of the pair before, and reports whether
// one may repeat an earlier key. After that it leaves the rest unmarked.
func (c *cache) parsedApart(keys []string, slots []int32) bool {
	// With 16 bits or more for each key, the filter tells nearly all repeats from
	// other keys.
	switch n := len(keys); {
	case n <= maxScanPairs:
		return scanApart(keys, slots)
	case n <= 64:
		var seen [16]uint64
		return filterApart(keys, slots, seen[:])
	case n <= 1024:
		return filterManyApart(keys, slots)
	case n <= maxFilterPairs:
		return filterApart(keys, slots, make([]uint64, 1<<bits.Len(uint(n-1)>>1)))
	}
	return true
}

// filterManyApart is parsedApart for up to 1024 keys. The stack frame with its
// filter is its own, for smaller forms to do without.
//
//go:noinline
func filterManyApart(keys []string, slots []int32) bool {
	var seen [256]uint64
	return filterApart(keys, slots, seen[:])
}

// scanApart is parsedApart for up to maxScanPairs keys, which it compares with each
// other. It compares a word of each first, made of its first and last eight bytes.
// The keys of a list mostly differ in those.
func scanApart(keys []string, slots []int32) bool {
	var words [maxScanPairs]uint64
	for i, k := range keys {
		if slots[i] != keyParsed {
			continue
		}
		var w uint64
		if len(k) >= 8 {
			w = bits.RotateLeft64(swar.Load8(k, 0), 23) ^ swar.Load8(k, len(k)-8)
		}
		words[i] = w
		for j := i - 1; j >= 0; j-- {
			if words[j] != w || keys[j] != k {
				continue
			}
			if j < i-1 {
				return true
			}
			slots[i] = keyAgain
			break
		}
	}
	return false
}

// filterApart is parsedApart with seen, a power of two of zero words, as the filter
// of firstAlike.
func filterApart(keys []string, slots []int32, seen []uint64) bool {
	for i, scans := 0, 0; ; i++ {
		if i = firstAlike(keys, slots, seen, i); i == len(keys) {
			return false
		}
		k := keys[i]
		if k != keys[i-1] { // i is not 0, as the first key found its bits clear
			if scans++; scans > maxRepeatScans || slices.Contains(keys[:i-1], k) {
				return true
			}
			continue
		}
		// The values of a list mostly come one after the other.
		for slots[i] = keyAgain; i+1 < len(keys) && keys[i+1] == k; i++ {
			slots[i+1] = keyAgain
		}
	}
}

// firstAlike returns the place of the first of keys from i on that parsePathInfo
// parses and that may be the same as one before, or len(keys). Each such key sets
// four bits of one word of seen. If one of them was clear, no key before was the
// same.
//
// It calls no other function, so that all it needs stays in registers.
func firstAlike(keys []string, slots []int32, seen []uint64, i int) int {
	slots = slots[:len(keys)]
	for ; i < len(slots); i++ {
		if slots[i] != keyParsed {
			continue
		}
		k := keys[i]
		var a, b uint64
		if len(k) >= 8 {
			a, b = swar.Load8(k, 0), swar.Load8(k, len(k)-8)
		} else {
			a, b = keyWords(k)
		}
		h := (a^uint64(len(k)))*hashMult + b
		for j := 8; j < len(k)-8; j += 8 {
			h = (bits.RotateLeft64(h, 29) ^ swar.Load8(k, j)) * hashMult
		}
		// The keys of a list differ in few bits. Mixed once more, they fill the
		// filter as evenly as random ones.
		h = (h ^ h>>32) * hashMult
		word := &seen[h>>52&uint64(len(seen)-1)]
		four := uint64(1)<<(h>>46&63) | uint64(1)<<(h>>40&63) | uint64(1)<<(h>>34&63) | uint64(1)<<(h>>28&63)
		was := *word
		*word = was | four
		if was&four == four {
			return i
		}
	}
	return len(keys)
}

// foldIndex is a read-only open-addressing index of a struct's direct paths,
// probed ASCII case-insensitively. A slot holds the key's first and last eight
// bytes, so that a key is found, or turned away, by comparing two words on one
// cache line. Keys mostly come in the case the alias is written in, so that is
// tried first. The hash leaves out the bit that tells the cases apart, and a key
// in another case is confirmed with utils.EqualFold.
type foldIndex struct {
	// slots is a power of two long and at most half full, so every probe
	// reaches a free slot.
	slots []foldSlot
	// lens has bit lenBit(len(key)) set for each key held.
	lens uint64
	// mult and shift turn a key into the slot it is looked up in first, see
	// foldHash.
	mult  uint64
	shift uint8
	// home is set if every key lies in that slot.
	home bool
	// longest is the length of the longest key. No longer one is hashed, as a
	// client chooses how long its keys are.
	longest int32
}

type foldSlot struct {
	a, b uint64 // see keyWords
	n    int32  // the key's length, or -1 for a free slot
	path int32
}

// lenBit returns the bit of foldIndex.lens for keys of length n. Lengths 64
// apart share a bit, which only lets a key through to the probe that settles
// it.
func lenBit(n int) uint64 {
	return 1 << (uint(n) & 63)
}

// firstBit returns the bit of structMeta.leads for the first letter of name, which
// is not empty, in any case.
func firstBit(name string) uint64 {
	return 1 << ((name[0] | 0x20) & 63)
}

// nameBit returns the bit of structMeta.maps for a field with the name, which is
// not empty, in any case. Other names can share it, which only lets a key through
// to the lookup that settles it.
func nameBit(name string) uint64 {
	return 1 << ((uint(name[0]|0x20) + 26*uint(len(name))) & 63)
}

// caseBits holds, for each byte of a word, the bit in which the two cases of an
// ASCII letter differ.
const caseBits = 0x2020202020202020

// load4 returns the four bytes of s from i as the low half of a word.
func load4(s string, i int) uint64 {
	w := s[i : i+4]
	return uint64(w[0]) | uint64(w[1])<<8 | uint64(w[2])<<16 | uint64(w[3])<<24
}

// keyWords returns two words that, with its length, tell a key of up to 16
// bytes from any other. Of a longer one they are the first and last eight
// bytes.
func keyWords(k string) (a, b uint64) {
	n := len(k)
	switch {
	case n >= 8:
		return swar.Load8(k, 0), swar.Load8(k, n-8)
	case n >= 4:
		return load4(k, 0) | load4(k, n-4)<<32, 0
	case n > 0:
		return uint64(k[0]) | uint64(k[n>>1])<<8 | uint64(k[n-1])<<16, 0
	}
	return 0, 0
}

// foldHash hashes a key of length n with the words a and b, whatever its case.
// The top bits are mixed best.
func foldHash(a, b uint64, n int, mult uint64) uint64 {
	return ((a | caseBits) ^ bits.RotateLeft64(b|caseBits, 23) ^ uint64(n)) * mult //nolint:gosec // G115 - a length is not negative
}

// foldMiddle adds the bytes between a long key's first and last eight to its
// hash h.
func foldMiddle(k string, h uint64) uint64 {
	for i := 8; i < len(k)-8; i += 8 {
		h = (bits.RotateLeft64(h, 29) ^ (swar.Load8(k, i) | caseBits)) * hashMult
	}
	return h
}

// newFoldIndex indexes paths, whose keys must differ in more than case.
func newFoldIndex(paths []directPath) foldIndex {
	if len(paths) == 0 {
		return foldIndex{}
	}
	size, shift := 8, uint8(64-3)
	for size < 2*len(paths) {
		size, shift = 2*size, shift-1
	}
	x := foldIndex{slots: make([]foldSlot, size), shift: shift}
	for i := range paths {
		n := len(paths[i].key)
		x.lens |= lenBit(n)
		x.longest = max(x.longest, int32(n)) //nolint:gosec // G115 - the names of a type's fields have fewer bytes
	}
	// Of the multipliers tried, the one kept puts the most keys in the slot they
	// are looked up in first. That is mostly all of them, but there is little
	// hope of it for many keys.
	tries := 16
	if len(paths) > 16 {
		tries = 2
	}
	mult := hashMult
	least, best := x.fill(paths, mult), mult
	for ; tries > 1 && least > 0; tries-- {
		mult = mult*0xd1342543de82ef95 + 2 // stays odd
		if moved := x.fill(paths, mult); moved < least {
			least, best = moved, mult
		}
	}
	if x.mult != best {
		x.fill(paths, best)
	}
	x.home = least == 0
	return x
}

// fill puts paths in the slots that mult gives them, and returns how far, taken
// together, they lie from those.
func (x *foldIndex) fill(paths []directPath, mult uint64) (moved int) {
	x.mult = mult
	for i := range x.slots {
		x.slots[i] = foldSlot{n: -1}
	}
	for i := range paths {
		k := paths[i].key
		a, b := keyWords(k)
		j := x.slot(k, a, b)
		for x.slots[j].n >= 0 {
			j = (j + 1) & uint64(len(x.slots)-1)
			moved++
		}
		x.slots[j] = foldSlot{a: a, b: b, n: int32(len(k)), path: int32(i)} //nolint:gosec // G115 - a type has fewer fields, and their names fewer bytes
	}
	return moved
}

// slot returns the slot that k, whose words are a and b, is looked up in first.
func (x *foldIndex) slot(k string, a, b uint64) uint64 {
	h := foldHash(a, b, len(k), x.mult)
	if len(k) > 16 {
		h = foldMiddle(k, h)
	}
	return h >> (x.shift & 63)
}

// lookup returns the index of the path whose key equals k ASCII
// case-insensitively, or -1.
func (x *foldIndex) lookup(paths []directPath, k string) int32 {
	if x.lens&lenBit(len(k)) == 0 {
		return -1
	}
	n := len(k)
	var a, b uint64 // as keyWords gives them, spelled out as it is not inlined
	if n >= 8 {
		a, b = swar.Load8(k, 0), swar.Load8(k, n-8)
	} else if n >= 4 {
		a = load4(k, 0) | load4(k, n-4)<<32
	} else if n > 0 {
		a = uint64(k[0]) | uint64(k[n>>1])<<8 | uint64(k[n-1])<<16
	}
	h := foldHash(a, b, n, x.mult)
	if n > 16 {
		if n > int(x.longest) {
			return -1
		}
		h = foldMiddle(k, h)
	}
	h >>= x.shift & 63
	s := &x.slots[h]
	// Up to 16 bytes are all in the two words.
	if s.a == a && s.b == b && int(s.n) == n && n <= 16 {
		return s.path
	}
	if s.n < 0 || x.home && (int(s.n) != n || ((a^s.a)|(b^s.b))&^caseBits != 0) {
		return -1
	}
	return x.probe(paths, k, a, b, h)
}

// probe is lookup for a key whose words are a and b, from slot j on.
func (x *foldIndex) probe(paths []directPath, k string, a, b, j uint64) int32 {
	for {
		s := &x.slots[j]
		if s.n < 0 {
			return -1
		}
		if int(s.n) == len(k) && ((a^s.a)|(b^s.b))&^caseBits == 0 && utils.EqualFold(paths[s.path].key, k) {
			return s.path
		}
		if x.home {
			return -1 // k would lie here
		}
		j = (j + 1) & uint64(len(x.slots)-1)
	}
}
