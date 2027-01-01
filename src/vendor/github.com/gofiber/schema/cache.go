// Copyright 2012 The Gorilla Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package schema

import (
	"encoding"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
	utilstrings "github.com/gofiber/utils/v2/strings"
	"github.com/gofiber/utils/v2/swar"
)

const maxParserIndex = 1000

// maxDirectKeyLen is the size of the stack buffers that keys are case-folded or
// assembled in for a map probe. Longer keys take a path that allocates.
const maxDirectKeyLen = 64

// maxPathReserve caps the hop and part slices the parser reserves from a path's
// separator count. That count comes from a key nothing has validated yet, so
// without a cap a key of mostly separators could claim megabytes before its
// first segment is rejected. Appending past the reservation still works, and
// real paths are a few segments deep.
const maxPathReserve = 16

// maxPathDepth caps the fields one path names. Decoding recurses per level, and
// nothing else limits the depth for a type that contains itself.
const maxPathDepth = 64

var (
	errInvalidPath   = errors.New("schema: invalid path")
	errIndexTooLarge = errors.New("schema: index exceeds parser limit")
	errPathTooDeep   = errors.New("schema: path exceeds depth limit")
)

// newCache returns a new cache.
func newCache() *cache {
	c := cache{
		tag:   "schema",
		store: &sharedMeta,
	}
	return &c
}

// cache caches meta-data about a struct.
type cache struct {
	l sync.RWMutex // serializes configuration writes (tag, regconv), and those to types
	// regconv holds the registered converters as an immutable map published
	// atomically. registerConverter replaces the whole map (copy-on-write under
	// l), so readers never touch a map that is being written.
	regconv atomic.Pointer[converterRegistry]
	tag     string
	exact   bool // ExactNames, written under l like tag
	// gen is incremented (under l) as a configuration change clears types. What a call
	// has built it adds, also under l, only if gen is still what it was before. So types
	// holds nothing but what was built under the current configuration, and any call that
	// starts after a reconfiguration returns sees the new one.
	gen atomic.Uint64
	// types finds what is known of a struct by its type, or by that of pointers to it,
	// which is all that Decode is given.
	types typeTable[typeInfo]
	// store is where a decoder's cache looks for metadata before it builds any.
	// It is nil for a cache that a store holds, whose configuration never
	// changes. That one counts its types in kept.
	store *metaStore
	kept  *atomic.Int32
}

// metaStore holds the metadata that decoders share, in a cache for each
// configuration. Metadata takes many times as long to build as a decode does,
// and more memory than all that a decoder needs besides, and a program can have
// many decoders. Fiber keeps them in a sync.Pool, which has one for each
// processor and drops them when the garbage collector runs.
type metaStore struct {
	mu     sync.RWMutex
	caches map[metaConfig]*cache
	// types is how many types the caches hold, and max the number from which on
	// no more go in. The last one to go in still brings the types below it.
	types atomic.Int32
	max   int32
}

// metaConfig is all of a decoder's configuration that metadata depends on.
type metaConfig struct {
	tag string
	// converted tells which types have a converter, as converterRegistry has it.
	// What the converters do makes no difference.
	converted string
	exact     bool
}

// sharedMeta is the metaStore of all decoders. What it holds stays for the life
// of the process. The types and tags of a program are few, but one that makes
// them at run time can have any number. Past the bound, a decoder builds what it
// needs for itself.
var sharedMeta = metaStore{max: 4096}

// meta returns the metadata of the struct type t for decoders configured as c
// is. It returns nil if the store does not hold it and has no room for it.
func (m *metaStore) meta(c *cache, t reflect.Type) *structMeta {
	var config metaConfig
	config.tag, config.exact = c.config()
	reg := c.regconv.Load()
	if reg != nil {
		config.converted = reg.converted
	}
	m.mu.RLock()
	shared := m.caches[config]
	m.mu.RUnlock()
	if m.types.Load() >= m.max {
		if shared == nil {
			return nil
		}
		if shared.types.find(typeAddr(t)) == nil {
			return nil
		}
	}
	if shared == nil {
		shared = m.add(config, reg)
	}
	return shared.get(t).structMeta
}

// add returns the cache for config, which it makes if there is none. reg is the
// registry that config.converted is from.
func (m *metaStore) add(config metaConfig, reg *converterRegistry) *cache {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.caches[config]; c != nil {
		return c
	}
	config.tag = strings.Clone(config.tag) // the caller's can lie in a buffer that it reuses
	c := &cache{tag: config.tag, exact: config.exact, kept: &m.types}
	if config.converted != "" {
		c.regconv.Store(reg.withoutFuncs())
	}
	if m.caches == nil {
		m.caches = make(map[metaConfig]*cache)
	}
	m.caches[config] = c
	return c
}

// typeCacheSlots is the size of Encoder.encSlots, a power of two so that a mask
// finds a slot without a division.
const typeCacheSlots = 32

// typeSlot returns the first Encoder.encSlots index t may take. The converter
// registry's filter uses it too.
func typeSlot(t reflect.Type) uintptr {
	return addrSlot(typeAddr(t))
}

// addrSlot returns the first index of the type at addr. It is bits of the
// address, as cheap to find as an index can be.
func addrSlot(addr uintptr) uintptr {
	return addr >> 4 & (typeCacheSlots - 1)
}

// addrSlot2 returns the second index of the type at addr. A type takes it when
// another type's live entry holds its first, so that neither of two types
// sharing a first slot looks itself up in the map on every call. A lookup tries
// it only after a miss in the first. Where the two indexes match, the type has
// one slot.
//
// The index is bits of the address, past the four that alignment leaves zero,
// mixed by two multiplications by 2^64 divided by the golden ratio. Types can
// lie at a regular stride, as the linker lays them out and as reflect allocates
// the ones it makes at run time. The address's own bits then give only some of
// the first indices: half at a stride of 96 bytes, and a single one at strides
// of 512 bytes and more. The second index spreads them over the slots as types
// at random addresses would be.
func addrSlot2(addr uintptr) uintptr {
	h := uint64(addr>>4) * 0x9e3779b97f4a7c15
	h ^= h >> 32
	h *= 0x9e3779b97f4a7c15
	return uintptr(h >> 59)
}

// typeAddr returns the address of t's type descriptor. Each type has one
// descriptor, so its address tells types apart as t itself does, in one word.
// It is the data word of the reflect.Type interface, read directly because
// reflect.ValueOf(t).Pointer() costs several times as much.
func typeAddr(t reflect.Type) uintptr {
	return (*[2]uintptr)(unsafe.Pointer(&t))[1]
}

// typeBit returns one of 64 bits for the type at addr. A set of types uses it
// to tell which types it may hold before it is searched.
func typeBit(addr uintptr) uint64 {
	return 1 << (addr >> 4 & 63)
}

// typeInfo is what cache.types knows of a type.
type typeInfo struct {
	info *structInfo
	// meta is info's, which Decode thus finds with one load less, for a type of pointers
	// to the struct, and nil for that of the struct itself.
	meta *structMeta
}

type converterRegistry struct {
	// m holds the converters by the typeAddr of their type, which makes a cheaper
	// key than the type.
	m map[uintptr]*valueConverter
	// slots has bit typeSlot(t) set for every registered t. A clear bit skips
	// the lookup in m.
	slots uint64
	// converted holds the addresses of the types that have a converter, sorted,
	// as a key for metaConfig.
	converted string
}

// setConverted sets r.converted by what r.m holds.
func (r *converterRegistry) setConverted() {
	var addrs []uintptr
	for addr, vc := range r.m {
		if vc != nil {
			addrs = append(addrs, addr)
		}
	}
	slices.Sort(addrs)
	var key []byte
	for _, addr := range addrs {
		key = binary.NativeEndian.AppendUint64(key, uint64(addr))
	}
	r.converted = string(key)
}

// withoutFuncs returns a registry that has a converter for the same types as r,
// for metadata to be built by. Those convert nothing.
func (r *converterRegistry) withoutFuncs() *converterRegistry {
	marked := &converterRegistry{m: make(map[uintptr]*valueConverter), slots: r.slots, converted: r.converted}
	for addr, vc := range r.m {
		if vc != nil {
			marked.m[addr] = new(valueConverter)
		}
	}
	return marked
}

// slots must hold a bit for each of typeCacheSlots.
const _ = uint8(64 - typeCacheSlots)

// registerConverter registers a converter function for a custom type.
func (c *cache) registerConverter(value any, converterFunc Converter) {
	var vc *valueConverter
	if converterFunc != nil {
		vc = &valueConverter{plain: converterFunc}
	}
	c.storeConverter(value, vc)
}

// registerConverterE registers an error-returning converter function for a
// custom type.
func (c *cache) registerConverterE(value any, converterFunc ConverterE) {
	var vc *valueConverter
	if converterFunc != nil {
		vc = &valueConverter{withErr: converterFunc}
	}
	c.storeConverter(value, vc)
}

// storeConverter publishes vc as the converter of value's type, replacing any
// converter of either kind registered for it before. A nil vc is stored as is,
// so a nil function reads back as no converter, as it always has.
func (c *cache) storeConverter(value any, vc *valueConverter) {
	c.l.Lock()
	t := reflect.TypeOf(value)
	next := &converterRegistry{m: make(map[uintptr]*valueConverter)}
	if prev := c.regconv.Load(); prev != nil {
		maps.Copy(next.m, prev.m)
		next.slots = prev.slots
	}
	next.m[typeAddr(t)] = vc
	next.slots |= 1 << typeSlot(t)
	next.setConverted()
	c.regconv.Store(next)
	c.reset()
	c.l.Unlock()
}

// parsePath parses a path in dotted notation verifying that it is a valid
// path to a struct field.
//
// It returns "path parts" which contain indices to fields to be used by
// reflect.Value.FieldByString(). Multiple parts are required for slices of
// structs.
func (c *cache) parsePath(p string, t reflect.Type) ([]pathPart, error) {
	if t.Kind() != reflect.Struct {
		return nil, errInvalidPath
	}
	return c.parsePathInfo(p, c.get(t))
}

// parsePathInfo is parsePath with the root struct's info already resolved, so
// that Decode looks it up once per call and not for each key. The parsed-path
// cache lives on that structInfo, keyed by the plain path string, which hashes
// much cheaper than a composite key.
func (c *cache) parsePathInfo(p string, rootInfo *structInfo) ([]pathPart, error) {
	// Fast path: the precomputed direct paths, whose index matches the key
	// case-insensitively, as the fields do.
	if i := rootInfo.directIndex.lookup(rootInfo.direct, p); i >= 0 {
		return rootInfo.direct[i].parts(), nil
	}
	if rootInfo.missed(p) == keyUnknown {
		return nil, errInvalidPath
	}
	return c.parseIndirect(p, rootInfo, 0)
}

// parseIndirect is parsePathInfo for a key that missed says is keyParsed. depth is how
// many fields come before those of p, if that is the rest of a key.
func (c *cache) parseIndirect(p string, rootInfo *structInfo, depth int) ([]pathPart, error) {
	if root, _ := rootInfo.entryOf(p); root != nil {
		return root, nil
	}
	// The path of a map entry is cached without the entry's key (see below), up to
	// the dot before it. A path that ends there names no entry.
	if cached, ok := rootInfo.paths.load(p); ok && p[len(p)-1] != '.' {
		return cached, nil
	}
	if rootInfo.paths.entries.Load() {
		if i := strings.LastIndexByte(p, '.'); i+1 < len(p) {
			if cached, ok := rootInfo.paths.load(p[:i+1]); ok {
				return cached, nil
			}
		}
	}

	struc := rootInfo.structMeta
	var t reflect.Type
	var field *fieldInfo
	var index64 int64
	// The hops of every part share one backing array, cut into capped slices as
	// the parts are emitted.
	var parts []pathPart
	var hopBuf []pathHop
	hopStart := 0
	from, fromStart := rootInfo, 0 // the struct that the part field is in starts in, and where in p
	at := startPlace               // of field, in that struct
	// Only paths spelled as declared (alias or its lower case, plain indexes) are cached.
	canonical := true
	declared, lower := true, true // the names of the part are all spelled as declared, or all in lower case
	for keyStart := 0; ; depth++ {
		if depth >= maxPathDepth {
			return nil, errPathTooDeep
		}
		keyEnd, segment, err := nextPathSegment(p, keyStart)
		if err != nil {
			return nil, errInvalidPath
		}
		if hopStart > 0 && hopStart == len(hopBuf) {
			// The rest names a field of an element, which mostly has a direct
			// path there.
			rest := p[keyStart:]
			if i := struc.directIndex.lookup(struc.direct, rest); i >= 0 && depth+len(struc.direct[i].part.hops) <= maxPathDepth {
				parts = append(parts, struc.direct[i].part)
				if !canonical || !spelledAsDeclared(rest, struc.direct[i].key) {
					return parts, nil
				}
				return rootInfo.keepPath(p, parts, hopBuf), nil
			}
		}
		// The index of the direct paths finds a field sooner than get does, but it
		// holds none that a path cannot end at, such as a list. With exact names,
		// another case of the name can be that of an embedded struct instead.
		if i := struc.directIndex.lookup(struc.direct, segment); i >= 0 && (!struc.exact || segment == struc.direct[i].key) {
			field = struc.direct[i].part.field
		} else if field = struc.get(segment); field == nil {
			return nil, errInvalidPath
		}
		isAlias, isLower := segment == field.alias, segment == field.aliasLower
		declared, lower, canonical = declared && isAlias, lower && isLower, canonical && (isAlias || isLower)
		if parts == nil {
			// The arrays grow in the rare case that a path this long needs more.
			partCount, hopCount := pathRoom(p[:min(len(p), maxCachedPathLen)])
			parts = make([]pathPart, 0, min(partCount, maxPathReserve))
			hopBuf = make([]pathHop, 0, min(hopCount, maxPathReserve))
		}
		// Valid field. Append the hop; the field's index chain was resolved
		// when the structInfo was built, so the decoder walks plain indices
		// instead of repeating FieldByName lookups on every Decode call.
		hopBuf = append(hopBuf, struc.hopTo(field))
		at = at.to(struc, field)
		if field.mapValue != nil {
			// The rest of the path is a key of this map field, kept exactly
			// as sent. Keys are chosen by the client, so the path is cached
			// without it: caching it whole would keep every key ever sent for
			// the life of the process. No other path ends in a dot.
			keyStart = keyEnd + 1
			if keyStart >= len(p) {
				return nil, errInvalidPath
			}
			part := at.part(field).over(hopBuf[hopStart:len(hopBuf):len(hopBuf)])
			part.keyStart = int32(keyStart) //nolint:gosec // G115 - no key is that long
			part.layOut(from.typ, canonical)
			part.required = from.providedBelow(part.hops)
			parts = append(parts, part)
			if !canonical {
				return parts, nil
			}
			rootInfo.paths.entries.Store(true)
			return rootInfo.keepPath(p[:keyStart], parts, hopBuf), nil
		}
		if field.takesIndex() {
			// Parse a special case: slices of structs.
			// i+1 must be the slice index.
			//
			// Now that struct can implements TextUnmarshaler interface,
			// we don't need to force the struct's fields to appear in the path.
			// So checking i+2 is not necessary anymore.
			// We can skip this part if the type is multipart.FileHeader. It is another special case too.
			keyStart = keyEnd + 1
			if keyStart >= len(p) {
				return nil, errInvalidPath
			}
			keyEnd, segment, err = nextPathSegment(p, keyStart)
			if err != nil {
				return nil, errInvalidPath
			}
			// A negative index would wrap to a large one where int is 32 bits.
			if index64, err = utils.ParseInt(segment); err != nil || index64 < 0 {
				return nil, errInvalidPath
			}
			if index64 > maxParserIndex {
				return nil, errIndexTooLarge
			}
			if c := segment[0]; c == '+' || c == '-' || (c == '0' && len(segment) > 1) {
				canonical = false
			}
			part := c.listPart(from, at.part(field).over(hopBuf[hopStart:len(hopBuf):len(hopBuf)]), p[fromStart:keyEnd], keyStart-fromStart, declared || lower)
			part.index = int(index64)
			part.keyStart = int32(keyStart) //nolint:gosec // G115 - no key is that long
			parts = append(parts, part)
			hopStart, at, declared, lower = len(hopBuf), startPlace, true, true

			// Get the next struct type, dropping ptrs.
			if field.typ.Kind() == reflect.Pointer {
				t = field.typ.Elem()
			} else {
				t = field.typ
			}
			if t.Kind() == reflect.Slice {
				t = t.Elem()
				if t.Kind() == reflect.Pointer {
					t = t.Elem()
				}
			}
		} else if field.typ.Kind() == reflect.Pointer {
			t = field.typ.Elem()
		} else {
			t = field.typ
		}

		if keyEnd == len(p) {
			break
		}
		keyStart = keyEnd + 1
		if keyStart >= len(p) {
			return nil, errInvalidPath
		}
		if t.Kind() != reflect.Struct || field.whole {
			return nil, errInvalidPath
		}
		info := c.get(t)
		if hopStart < len(hopBuf) {
			at = at.into(field)
		} else { // an index led here, and at is where it did
			from, fromStart = info, keyStart
		}
		struc = info.structMeta
	}
	// Add the remaining. A part without hops means the path terminated at a
	// slice index ("a.0"), so the decoder receives a slice element there.
	if hops := hopBuf[hopStart:len(hopBuf):len(hopBuf)]; len(hops) > 0 {
		part := at.part(field).over(hops)
		part.layOut(from.typ, canonical)
		if len(parts) == 0 {
			part.required = rootInfo.requires(hops)
		}
		parts = append(parts, part)
	} else if field.elem != nil {
		parts = append(parts, field.elem.direct[0].part)
	} else {
		parts = append(parts, pathPart{field: field, index: -1, soleIndex: -1, elem: true})
	}
	if !canonical {
		return parts, nil
	}
	return rootInfo.keepPath(p, parts, hopBuf), nil
}

// listPart returns part, which leads to a list from the struct info describes, with what
// it needs besides its hops. path starts with the names that lead to the list, and at is
// where in it the index follows. declared tells whether they are all spelled as declared,
// or all in lower case. The struct keeps the list for the next keys, whatever the rest of
// this one names.
func (c *cache) listPart(info *structInfo, part pathPart, path string, at int, declared bool) pathPart {
	name, lists := path[:at], info.keptLists()
	steady := declared && len(part.hops) <= maxSteadyHops
	place, found := placeFor(lists, name, steady)
	if found {
		return lists[place].part
	}
	if part.placed {
		part.stride = part.field.elemStride
	}
	part.required = info.requires(part.hops)
	part.checks = c.elementChecksAt(part.field)
	part.layOut(info.typ, true)
	if place >= 0 && part.stride != 0 && (!info.exact || c.spelledExactly(path, info.structMeta)) {
		elem := part.field.elem
		if elem == nil {
			elem = c.get(part.field.elemStruct)
		}
		info.keepList(name, &part, elem, steady)
	}
	return part
}

// keepPath caches parts, whose hops lie in hops, under p, unless p is too long or
// the cache is full. It returns parts, or what p has in the cache.
func (info *structInfo) keepPath(p string, parts []pathPart, hops []pathHop) []pathPart {
	if len(p) > maxCachedPathLen || info.paths.full() {
		return parts
	}
	if cached, ok := info.paths.load(p); ok {
		return cached
	}
	// Detach the key: callers may pass strings aliasing reused request buffers.
	cost := len(p) + cap(parts)*int(unsafe.Sizeof(pathPart{})) + cap(hops)*int(unsafe.Sizeof(pathHop{}))
	for i := range parts {
		if part := &parts[i]; part.way == wayFar && part.hops[0].far != part.field.far {
			cost += int(unsafe.Sizeof(farPart{})) + cap(part.hops[0].far.steps)*int(unsafe.Sizeof(farStep{}))
		}
	}
	cached, _ := info.paths.loadOrStore(strings.Clone(p), parts, cost)
	return cached
}

// entryOf returns the path of an entry of a map field of the struct, if key names
// one, and where in key that of the entry starts. Or else it returns nil.
func (info *structMeta) entryOf(key string) (path []pathPart, start int) {
	if info.maps != 0 {
		if i := strings.IndexByte(key, '.'); i > 0 && i+1 < len(key) && info.maps&nameBit(key[:i]) != 0 {
			if f := info.get(key[:i]); f != nil {
				return f.mapRoot, i + 1
			}
		}
	}
	return nil, 0
}

// entriesOf is entryOf for a map whose entries are alike, see entriesAlike.
func (c *cache) entriesOf(info *structMeta, key string) (part *pathPart, start int) {
	path, start := info.entryOf(key)
	if path == nil || !path[0].entriesAlike() || info.exact && !c.spelledExactly(key, info) {
		return nil, 0
	}
	return &path[0], start
}

// pathRoom returns how many parts and hops p parses to, if every name in it that
// starts with a digit is an index. An index ends a part, and any other name is a
// hop.
func pathRoom(p string) (parts, hops int) {
	parts, hops = 1, 1
	for i := 1; i < len(p); i++ {
		if p[i-1] != '.' {
			continue
		}
		if p[i]-'0' <= 9 {
			parts++
		} else {
			hops++
		}
	}
	return parts, hops
}

// spelledOther reports whether key, which parsePathInfo resolved to parts, names
// its field in a spelling that ExactNames refuses.
func (c *cache) spelledOther(key string, parts []pathPart, info *structMeta) bool {
	if strings.IndexByte(key, '.') < 0 { // the field parsePathInfo found is the only segment
		f := parts[len(parts)-1].field
		return f.promotes() || f.tagged && key != f.alias
	}
	return !c.spelledExactly(key, info)
}

// spelledExactly reports whether p, a path parsePathInfo resolves, names each
// field as ExactNames wants. That is by its tag as written, never by the name
// of an embedded struct, and with each index in plain digits.
func (c *cache) spelledExactly(p string, info *structMeta) bool {
	for keyStart := 0; ; {
		keyEnd, segment, _ := nextPathSegment(p, keyStart) //nolint:errcheck // p parsed already
		f := info.get(segment)
		if f == nil || f.promotes() || f.tagged && segment != f.alias {
			return false
		}
		if f.mapValue != nil {
			return true // the rest is a map key, kept as sent
		}
		t := indirectType(f.typ)
		if f.takesIndex() {
			keyEnd, segment, _ = nextPathSegment(p, keyEnd+1) //nolint:errcheck // p parsed already
			if c := segment[0]; c == '+' || c == '-' || (c == '0' && len(segment) > 1) {
				return false
			}
			t = indirectType(t.Elem())
		}
		if keyEnd == len(p) {
			return true
		}
		keyStart, info = keyEnd+1, c.get(t).structMeta
	}
}

// maxFastPaths bounds the copy-on-write map of pathCache. Each publish copies
// the whole map, so past this many paths further entries spill instead. Real
// structs stay well inside it.
const maxFastPaths = 512

// Bounds on the path cache. Past any of them, a path is parsed each time and
// not kept.
const (
	maxSpillPaths     = 16384
	maxCachedPathLen  = 256
	maxPathCacheBytes = 8 << 20
)

// stagedShare is the share of the published paths, one in stagedShare, that new
// paths may reach while they wait in spill for the copy that publishes them
// together. The request chooses how many new paths a call brings, and a copy of
// the map for each would be quadratic in them. Published by shares, each path
// is copied a few times while the map fills. A map of fewer than 2*stagedShare
// paths still takes every new path with a copy of its own.
const stagedShare = 8

// pathCache caches the parsed paths of one struct type, keyed by the raw source
// key. parsePathInfo probes it once per source key, so lookups run against a
// plain string-keyed map published atomically. A sync.Map would cost a type
// hash and a trie walk for its interface keys. Writes copy the map under the
// lock, so a reader only ever sees a complete one. Between two copies, new
// paths are staged in spill (see stagedShare).
type pathCache struct {
	fast atomic.Pointer[map[string][]pathPart]
	// spill holds paths seen after fast was sealed, so a key space larger than
	// maxFastPaths keeps its cache. Until then it holds the staged paths, which
	// the next copy moves into fast.
	spill    sync.Map // map[string][]pathPart
	spillLen atomic.Int64
	// bytes is the size of the kept paths.
	bytes  atomic.Int64
	mu     sync.Mutex
	sealed atomic.Bool
	// staged is the number of staged paths, guarded by mu.
	staged int
	// spilled reports that spill may hold a path, staged or spilled.
	spilled atomic.Bool
	// stagedHits counts the lookups that staged paths have answered since
	// fast was published.
	stagedHits atomic.Int64
	// entries is set once a path that leads to a map is cached. It ends in the
	// dot before the key of an entry.
	entries atomic.Bool
}

// full reports whether a bound is reached. Racing writers may overshoot it.
func (c *pathCache) full() bool {
	return c.bytes.Load() >= maxPathCacheBytes || (c.sealed.Load() && c.spillLen.Load() >= maxSpillPaths)
}

func (c *pathCache) load(key string) ([]pathPart, bool) {
	if m := c.fast.Load(); m != nil {
		if parts, ok := (*m)[key]; ok {
			return parts, true
		}
	}
	// spill only ever holds entries while paths are staged or fast is sealed.
	if c.spilled.Load() {
		if v, ok := c.spill.Load(key); ok {
			if !c.sealed.Load() {
				c.stagedHit()
			}
			return v.([]pathPart), true
		}
	}
	return nil, false
}

// stagedHit counts a lookup that a staged path answered. If no new path
// followed, the staged ones would be served from spill for good. So they are
// also published once they have answered as many lookups as fast holds paths
// for the copy to move, which keeps the copies linear in the lookups.
func (c *pathCache) stagedHit() {
	if m := c.fast.Load(); m == nil || c.stagedHits.Add(1) < int64(len(*m)) {
		return
	}
	c.mu.Lock()
	if c.staged > 0 {
		c.publish("", nil)
	}
	c.mu.Unlock()
}

// loadOrStore caches parts under key, or returns what a concurrent call
// cached there first.
func (c *pathCache) loadOrStore(key string, parts []pathPart, cost int) ([]pathPart, bool) {
	if !c.sealed.Load() {
		c.mu.Lock()
		n := 0
		if old := c.fast.Load(); old != nil {
			if existing, ok := (*old)[key]; ok {
				c.mu.Unlock()
				return existing, true
			}
			n = len(*old)
		}
		if c.staged > 0 {
			if v, ok := c.spill.Load(key); ok {
				c.mu.Unlock()
				return v.([]pathPart), true
			}
		}
		if kept := n + c.staged + 1; kept <= maxFastPaths {
			// The path that fills fast is published as well, so that the
			// seal finds none staged.
			if c.staged+1 >= n/stagedShare || kept == maxFastPaths {
				c.publish(key, parts)
			} else {
				c.spilled.Store(true)
				c.spill.Store(key, parts)
				c.staged++
			}
			c.bytes.Add(int64(cost))
			c.mu.Unlock()
			return parts, false
		}
		c.spilled.Store(true)
		c.sealed.Store(true)
		c.mu.Unlock()
	} else if m := c.fast.Load(); m != nil {
		// The caller may have looked key up before fast took its last
		// paths, key among them, and was sealed.
		if existing, ok := (*m)[key]; ok {
			return existing, true
		}
	}
	v, loaded := c.spill.LoadOrStore(key, parts)
	if !loaded {
		c.spillLen.Add(1)
		c.bytes.Add(int64(cost))
	}
	return v.([]pathPart), loaded
}

// publish replaces the map fast holds by a copy that also holds the staged
// paths and, unless key is empty, which no path is, parts under key. The caller
// holds mu and fast is not sealed, so spill holds the staged paths and nothing
// else.
//
// A reader can miss a path in the map it loaded earlier, and then in spill,
// emptied meanwhile. It parses the path again, and loadOrStore hands it the
// published parts.
func (c *pathCache) publish(key string, parts []pathPart) {
	old := c.fast.Load()
	n := c.staged + 1
	if old != nil {
		n += len(*old)
	}
	next := make(map[string][]pathPart, n)
	if old != nil {
		maps.Copy(next, *old)
	}
	if c.staged > 0 {
		c.spill.Range(func(k, v any) bool {
			next[k.(string)] = v.([]pathPart)
			return true
		})
	}
	if key != "" {
		next[key] = parts
	}
	c.fast.Store(&next)
	if c.staged > 0 {
		c.spill.Clear()
		c.staged = 0
		c.spilled.Store(false)
		c.stagedHits.Store(0)
	}
}

func (c *pathCache) clear() {
	c.mu.Lock()
	c.fast.Store(nil)
	// Nothing reaches spill unless spilled says so.
	if c.spilled.Load() {
		c.spill.Clear()
		c.spillLen.Store(0)
		c.sealed.Store(false)
		c.staged = 0
		c.spilled.Store(false)
		c.stagedHits.Store(0)
	}
	c.bytes.Store(0)
	c.mu.Unlock()
}

// spelledAsDeclared reports whether each name in the path p is spelled as in key,
// or in lower case. The two differ in case only.
func spelledAsDeclared(p, key string) bool {
	same, lower := true, true
	for i := range len(p) {
		if p[i] == '.' {
			if !same && !lower {
				return false
			}
			same, lower = true, true
			continue
		}
		same = same && p[i] == key[i]
		lower = lower && p[i]-'A' >= 26
	}
	return same || lower
}

// foldASCIILower writes the ASCII-lowercased form of s into buf and reports
// whether any byte changed. For a mixed-case key, folding into a stack buffer
// of the caller's saves the case-insensitive map probes below the allocation
// that utilstrings.ToLower makes. The caller guarantees len(buf) >= len(s).
func foldASCIILower(buf []byte, s string) bool {
	n := len(s)
	changed := false
	i := 0
	for ; i+swar.WordLen <= n; i += swar.WordLen {
		w := swar.Load8(s, i)
		lw := swar.ToLowerWord(w)
		changed = changed || lw != w
		swar.Store8(buf, i, lw)
	}
	for ; i < n; i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
			changed = true
		}
		buf[i] = ch
	}
	return changed
}

// dotBroadcast is the SWAR needle for '.'. It is computed once here, so the
// word loop in nextPathSegment does not pay for it on every call.
var dotBroadcast = swar.Broadcast('.')

func nextPathSegment(path string, start int) (int, string, error) {
	end := start
	for end+swar.WordLen <= len(path) {
		if m := swar.ZeroLanes(swar.Load8(path, end) ^ dotBroadcast); m != 0 {
			end += swar.FirstLane(m)
			if start == end {
				return 0, "", errInvalidPath
			}
			return end, path[start:end], nil
		}
		end += swar.WordLen
	}
	for end < len(path) && path[end] != '.' {
		end++
	}
	if start == end {
		return 0, "", errInvalidPath
	}
	return end, path[start:end], nil
}

// getRoot returns the structInfo of the struct type that t points to, creating
// it if necessary, and puts it in c.types for t. It leaves out a type of which an
// interface holds pointers in another way than others (see heldAsItself).
func (c *cache) getRoot(t reflect.Type) *structInfo {
	gen := c.gen.Load()
	info := c.get(t.Elem())
	if heldAsItself(t) {
		c.keep(gen, t, typeInfo{info: info, meta: info.structMeta})
	}
	return info
}

// get returns a cached structInfo, creating it if necessary.
func (c *cache) get(t reflect.Type) *structInfo {
	if known := c.types.find(typeAddr(t)); known != nil {
		return known.info
	}
	gen := c.gen.Load()
	return c.keep(gen, t, typeInfo{info: c.build(t)})
}

// keep adds what is known of t to c.types, unless the configuration has changed since gen.
// Then it serves only the call that found it out. If another call did so first, keep returns
// what that has built, so that every call of a generation gets the same structInfo for a type,
// and cached paths hold the fieldInfos that later parses find.
func (c *cache) keep(gen uint64, t reflect.Type, known typeInfo) *structInfo {
	c.l.Lock()
	defer c.l.Unlock()
	if c.gen.Load() != gen {
		return known.info
	}
	has, added := c.types.add(typeAddr(t), known)
	if added && c.kept != nil {
		c.kept.Add(1)
	}
	return has.info
}

// reset clears cached metadata. It must be called with c.l held. Parsed path
// caches live on the structInfos, so dropping them drops those too.
func (c *cache) reset() {
	c.gen.Add(1)
	c.types.clear()
}

// config returns the configured tag name and ExactNames under the
// configuration lock, so metadata builds racing a reconfiguration read
// consistent values.
func (c *cache) config() (string, bool) {
	c.l.RLock()
	tag, exact := c.tag, c.exact
	c.l.RUnlock()
	return tag, exact
}

// build returns a new structInfo of the struct type t, with metadata that other
// decoders share if it can be.
func (c *cache) build(t reflect.Type) *structInfo {
	if c.store != nil {
		if meta := c.store.meta(c, t); meta != nil {
			return &structInfo{structMeta: meta}
		}
	}
	return &structInfo{structMeta: c.create(t, "")}
}

// create creates the metadata of a struct.
func (c *cache) create(t reflect.Type, parentAlias string) *structMeta {
	// Snapshot the alias tag once so every field of this type is analyzed
	// under a consistent configuration and we don't churn the config lock
	// per field.
	tag, exact := c.config()
	info := &structMeta{typ: t, tag: tag, exact: exact, by: c}
	// The setDefaults walk also allocates nil anonymous embedded pointers,
	// so it can only be skipped when neither defaults nor such pointers
	// exist anywhere in the tree. Settled first: what the defaults plan
	// descends into decides which embedded pointers lead back (see leadsBack).
	info.needsDefaultsWalk = c.needsDefaultsWalk(t, tag, map[reflect.Type]bool{})
	var anonymousInfos []*structMeta
	var anonymousFields []*fieldInfo
	for i := 0; i < t.NumField(); i++ {
		structField := t.Field(i)
		f := c.createField(structField, parentAlias, tag)
		if f != nil && f.isAnonymous && c.leadsBack(f, t, tag, info.needsDefaultsWalk) {
			// Expanding it would build t again inside itself, without end.
			// It is a named struct pointer instead: nothing is promoted
			// through it, and keys name its fields under its alias.
			f.isAnonymous = false
		}
		// Only exported anonymous pointers can be allocated; unexported ones
		// are not settable and Set would panic. One leading back to t is not
		// allocated either, as a named pointer is not: a fresh one would
		// hold another such pointer for the walk to allocate, and so on. Nor
		// is one the tag skips, which is never set, or one to a file or a
		// struct decoded as a whole, whose fields no key reaches: its own key
		// allocates it.
		if f != nil && f.promotes() && allocatesEmbedded(structField) {
			info.anonymousPtrFields = append(info.anonymousPtrFields, i)
		}
		if f != nil {
			f.index = structField.Index
			info.fields = append(info.fields, f)
			if f.promotes() {
				anonymousInfos = append(anonymousInfos, c.create(indirectType(f.typ), f.canonicalAlias))
				anonymousFields = append(anonymousFields, f)
			}
		}
	}
	// The shadow check below reads the struct's own fields from fieldsByName.
	info.fieldsByName = make(map[string]*fieldInfo, len(info.fields))
	// ExactNames reaches no field through an embedded struct's name, so a field
	// of that name, also a promoted one, comes first and the struct last.
	info.addByName(info.fields, exact)
	info.addNamesakes()
	own := len(info.fields)
	for i, a := range anonymousInfos {
		others := []*structMeta{info}
		others = append(others, anonymousInfos[:i]...)
		others = append(others, anonymousInfos[i+1:]...)
		for _, f := range a.fields {
			if containsAlias(others[:1], f) {
				continue // t's own field takes the name in any case
			}
			shadowed := f.spelledOnly || containsAlias(others, f)
			if !shadowed || a.get(f.alias) == f && !containsSpelling(others, f) {
				// Copy the promoted field so its index chain can be prefixed
				// with the embedded field's index; the original stays valid
				// for the embedded type's own metadata.
				in, pf := anonymousFields[i], *f
				pf.spelledOnly, pf.slot = shadowed, 0
				pf.index = slices.Concat(in.index, f.index)
				pf.offset, pf.placed = in.offset+f.offset, f.placed && in.typ.Kind() == reflect.Struct
				info.fields = append(info.fields, &pf)
			}
		}
	}
	info.addByName(info.fields[own:], exact)
	if exact {
		info.addByName(info.fields, false)
		info.foldedByName = make(map[string]*fieldInfo, len(info.fields))
		for _, f := range info.fields {
			if _, exists := info.foldedByName[f.aliasLower]; !exists && !f.spelledOnly {
				info.foldedByName[f.aliasLower] = f
			}
		}
	}
	// Work the namesakes out again with the promoted fields indexed: the tag
	// of one can take the name of a field that was a namesake before.
	info.namesakes = nil
	info.addNamesakes()
	info.requiredGroups = c.buildRequiredFields(info)
	info.requiredUnexported = slices.ContainsFunc(info.requiredGroups, func(g requiredGroup) bool {
		return mayBeUnreachable(t, g.index, g.field.whole)
	})
	for _, f := range info.fields {
		// Per field, not per type: a promoted copy's path is its own.
		f.far, f.group = nil, 0
		if h, ok := info.hit([]pathHop{info.hopTo(f)}, 0, false); ok {
			f.group = h.group + 1
		}
		if f.mapValue == nil && !f.takesIndex() {
			continue
		}
		root := startPlace.to(info, f).part(f).over([]pathHop{info.hopTo(f)})
		f.far = root.goFar(t, nil)
		if f.mapValue != nil {
			root.required = info.providedBelow(root.hops)
			f.mapRoot = []pathPart{root}
			info.maps |= nameBit(f.alias)
		}
	}
	info.caseTwins = c.hasCaseTwins(info)
	c.buildDirectPaths(info)
	if n := len(info.requiredGroups); n > 0 {
		info.allRequired = ^uint64(0) >> max(64-n, 0)
	}
	if info.needsDefaultsWalk && parentAlias == "" { // promotion-only builds never walk
		info.defaults = c.buildDefaults(info, t)
		info.defaults.placed = info.defaults.place(c, t, tag)
	}
	enough := info.finishDirect()
	info.plain = enough && (!info.needsDefaultsWalk || info.defaults.placed.ok) && !info.requiredUnexported && len(info.requiredGroups) <= 64
	info.allSettable = info.plain && info.leads == 0 && !slices.ContainsFunc(info.direct, func(p directPath) bool {
		return !p.settable && (p.defaulted || !p.part.field.holdsFields())
	})
	return info
}

// buildDefaults plans every defaulted field of t, the struct info describes,
// through the structs it holds by value and behind embedded pointers, so that
// the walk starts anew only at named pointers. It plans no key: the decoder
// tells which fields the keys of a call name, see providedFields.
func (c *cache) buildDefaults(info *structMeta, t reflect.Type) defaultsPlan {
	var p defaultsPlan
	at := map[string]bool{} // index chains planned, merging the paths to one field
	add := func(f *fieldInfo, index []int) {
		if chain := fmt.Sprint(index); !at[chain] {
			at[chain] = true
			p.steps = append(p.steps, defaultStep{field: f, index: index})
		}
	}
	for _, idx := range info.anonymousPtrFields {
		p.allocs = append(p.allocs, []int{idx})
	}
	for _, f := range info.fields {
		if len(f.index) > 1 && info.fieldsByName[info.key(f)] != f {
			continue // shadowed promoted copy, reached through its embedded struct
		}
		if f.def != nil {
			add(f, f.index)
		}
		k := f.typ.Kind()
		structPtr := k == reflect.Pointer && f.typ.Elem().Kind() == reflect.Struct
		switch {
		case f.def != nil && !f.isAnonymous: // a defaulted named struct is reported, never descended
		case k == reflect.Struct || structPtr && f.isAnonymous:
			// A struct decoded as a whole included: no key names its fields,
			// so one left zero takes its default, and the embedded pointers
			// in it are allocated, as in any other struct.
			child := c.get(indirectType(f.typ)).defaults
			if len(f.index) == 1 && f.def == nil { // a defaulted embedded struct stays zero, so its error is reported
				for _, a := range child.allocs {
					p.allocs = append(p.allocs, slices.Concat(f.index, a))
				}
			}
			for _, s := range child.steps {
				add(s.field, slices.Concat(f.index, s.index))
			}
		case structPtr:
			add(f, f.index) // walked when set
		}
	}
	p.locateSteps(t)
	return p
}

// locateSteps finds the structs the steps lie in from their index chains. All
// but the last index of a chain lead through structs held by value and through
// embedded pointers, starting at the plan's own struct, of type t.
func (p *defaultsPlan) locateSteps(t reflect.Type) {
	var types []reflect.Type // of p.structs
	for i := range p.steps {
		s := &p.steps[i]
		s.in = -1
		holder := t
		for n := 1; n < len(s.index); n++ {
			// The steps of a struct mostly follow each other, so it is
			// mostly the last one found, and few plans hold many.
			j := len(p.structs) - 1
			for j >= 0 && !slices.Equal(p.structs[j].index, s.index[:n]) {
				j--
			}
			if j < 0 {
				held := holder.Field(s.index[n-1]).Type
				ptr := held.Kind() == reflect.Pointer
				if ptr {
					held = held.Elem()
				}
				j = len(p.structs)
				p.structs = append(p.structs, planStruct{index: s.index[:n], typ: typeAddr(held), parent: s.in, ptr: ptr})
				p.types |= typeBit(typeAddr(held))
				types = append(types, held)
			}
			s.in, holder = j, types[j]
		}
	}
	if len(p.structs) < 2 {
		return
	}
	// Two structs held by value in one struct are apart. One behind a pointer
	// is wherever the caller pointed it, which can be at another.
	byPointer := make([]bool, len(p.structs))
	seen := map[uintptr]bool{} // whether one of the type seen so far is behind a pointer
	for i, s := range p.structs {
		byPointer[i] = s.ptr || s.parent >= 0 && byPointer[s.parent]
		other, ok := seen[s.typ]
		p.aliases = p.aliases || ok && (other || byPointer[i])
		seen[s.typ] = other || byPointer[i]
	}
}

// endsPath reports whether a path may end at f. A slice of structs needs an
// index after it, and a map field a key.
func (f *fieldInfo) endsPath() bool {
	return !f.takesIndex() && f.mapValue == nil
}

// promotes reports whether f is an embedded struct whose fields are promoted.
func (f *fieldInfo) promotes() bool {
	return f.isAnonymous && indirectType(f.typ).Kind() == reflect.Struct && !f.whole
}

// takesIndex reports whether a path through f must carry a slice element index.
// It must if f is a slice of structs walked element by element, and need not if
// a multipart binder, a TextUnmarshaler or a converter of the slice type takes
// the slice whole.
func (f *fieldInfo) takesIndex() bool {
	return f.isSliceOfStructs && !f.isMultipart &&
		(!f.unmarshalerInfo.IsValid || f.unmarshalerInfo.IsSliceElement)
}

// allocatesEmbedded reports whether field is an embedded pointer of the kind
// the decoder allocates to keep the fields promoted through it reachable. The
// pointer must be exported, as no other can be set, and point to a struct, as
// nothing else has fields.
func allocatesEmbedded(field reflect.StructField) bool {
	return field.Anonymous && field.IsExported() && field.Type.Kind() == reflect.Pointer && field.Type.Elem().Kind() == reflect.Struct
}

// needsDefaultsWalk reports whether the setDefaults walk can have any effect on
// the struct tree rooted at t. It can if the tree declares a default tag
// option, or has an exported anonymous pointer field, which the walk allocates.
// visited guards against recursive types. tag is the alias tag snapshot for
// this build, so no per-field config lock is taken.
func (c *cache) needsDefaultsWalk(t reflect.Type, tag string, visited map[reflect.Type]bool) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || visited[t] {
		return false
	}
	visited[t] = true
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		alias, options := fieldAlias(field, tag)
		if alias == "-" {
			continue
		}
		// One that leads back to t, or that is decoded as a whole, counts as
		// well, though it is not allocated: leadsBack is settled by this
		// answer, so the answer cannot wait for it, and the walk then finds
		// nothing to do.
		if allocatesEmbedded(field) {
			return true
		}
		if options.getDefaultOptionValue() != "" {
			return true
		}
		if c.needsDefaultsWalk(field.Type, tag, visited) {
			return true
		}
	}
	return false
}

// pointedSet is the set of the types of the structs that a pointer field leads
// to anywhere in the tree of a struct. It holds the types as typeAddr gives
// them, and the typeBit of each.
type pointedSet struct {
	types []uintptr
	bits  uint64
}

// pointedTypes returns the pointedSet of the struct info describes. A walk that
// starts there can come to a struct a second time only through a pointer. That
// struct is then of one of these types, or is the destination within a struct a
// pointer leads to, and the walk need not record any other. The set is worked
// out when a walk first asks for it, as few do.
func (c *cache) pointedTypes(info *structInfo) *pointedSet {
	if p := info.pointed.Load(); p != nil {
		return p
	}
	tag := info.tag
	root := typeAddr(info.typ)
	found := &pointedSet{types: []uintptr{root}, bits: typeBit(root)}
	visited := map[reflect.Type]bool{}
	var visit func(reflect.Type)
	visit = func(t reflect.Type) {
		if visited[t] {
			return
		}
		visited[t] = true
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if alias, _ := fieldAlias(field, tag); alias == "-" {
				continue
			}
			ft := field.Type
			if ft.Kind() == reflect.Pointer {
				if ft = ft.Elem(); ft.Kind() == reflect.Struct && !slices.Contains(found.types, typeAddr(ft)) {
					found.types = append(found.types, typeAddr(ft))
					found.bits |= typeBit(typeAddr(ft))
				}
			}
			if ft.Kind() == reflect.Struct {
				visit(ft)
			}
		}
	}
	visit(info.typ)
	info.pointed.Store(found)
	return found
}

// leadsBack reports whether f, an embedded field of struct t, is a pointer to a
// struct that leads back to t. A build descends into struct values and embedded
// struct pointers. No struct holds itself through values alone, so every way
// back to a type being built passes through such a pointer, and with none of
// them expanded every build ends. The answer depends only on the types and the
// configuration, whatever order the types are built in, so the metadata can be
// cached.
//
// Go shadows everything that a pointer back to t reaches. Where a pointer leads
// back to another struct of the cycle, as when two structs embed pointers to
// each other, Go promotes what it reaches. Here, keys reach that only by naming
// the embedded fields.
//
// planned reports whether t has a defaults plan, see reaches.
func (c *cache) leadsBack(f *fieldInfo, t reflect.Type, tag string, planned bool) bool {
	// Only the plan expands a pointer to a struct decoded as a whole.
	if f.typ.Kind() != reflect.Pointer || f.whole && !planned {
		return false
	}
	et := f.typ.Elem()
	return et.Kind() == reflect.Struct && c.reaches(et, t, tag, planned, map[reflect.Type]bool{})
}

// reaches reports whether struct type from is target, or holds it through the
// fields a build descends into: struct values and embedded struct pointers,
// other than the skipped ones. It follows embedded pointers whether or not they
// lead back themselves, so that the answer does not depend on the order the
// types are built in.
//
// Only the defaults plan descends into a struct decoded as a whole, so reaches
// follows one only where there is a plan. planned reports whether target has
// one. Every struct on a way back to target then has one too, because each
// holds all the others, and with them the same defaults and pointers to
// allocate. Without a plan no build comes back through such a field, and the
// embedded pointers before it are expanded as they always were.
func (c *cache) reaches(from, target reflect.Type, tag string, planned bool, seen map[reflect.Type]bool) bool {
	if from == target {
		return true
	}
	if seen[from] {
		return false
	}
	seen[from] = true
	for i := 0; i < from.NumField(); i++ {
		sf := from.Field(i)
		ft := sf.Type
		if sf.Anonymous && ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		alias, options := fieldAlias(sf, tag)
		if alias == "-" {
			continue
		}
		// The plan leaves a defaulted named struct alone as well. Whether the
		// field is decoded whole only matters in these two cases, and is
		// costly to find out, so no other case asks.
		if !planned || !sf.Anonymous && options.getDefaultOptionValue() != "" {
			if f := c.createField(sf, "", tag); f != nil && f.whole {
				continue
			}
		}
		if c.reaches(ft, target, tag, planned, seen) {
			return true
		}
	}
	return false
}

// createField creates a fieldInfo for the given field. tag is the alias tag
// snapshot for the enclosing type's build.
func (c *cache) createField(field reflect.StructField, parentAlias, tag string) *fieldInfo {
	alias, options := fieldAlias(field, tag)
	if alias == "-" {
		// Ignore this field.
		return nil
	}
	canonicalAlias := alias
	if parentAlias != "" {
		canonicalAlias = parentAlias + "." + alias
	}
	name, _ := parseTag(field.Tag.Get(tag))
	tagged := name != ""
	if c.isKeyedMap(field.Type) {
		return c.createMapField(field, alias, canonicalAlias, options, tag, tagged)
	}
	// Check if the type is supported and don't cache it if not.
	// First let's get the basic type.
	isSlice, isStruct := false, false
	ft := field.Type
	m := isTextUnmarshaler(reflect.Zero(ft))
	if ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	if isSlice = ft.Kind() == reflect.Slice; isSlice {
		ft = ft.Elem()
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
	}
	// What the field, or an element of its slice, is as a whole.
	one := ft
	if ft.Kind() == reflect.Array {
		ft = ft.Elem()
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
	}
	if isStruct = ft.Kind() == reflect.Struct; !isStruct {
		// A type that unmarshals itself or has a converter is decoded as a
		// whole, and a slice of them element by element, whatever their kind
		// and whatever they hold: a map, a slice such as net.IP, an array, or
		// a slice of any of them.
		if c.converter(ft) == nil && getBuiltinConverter(ft.Kind()) == nil && !m.IsValid &&
			c.converter(one) == nil && c.converter(indirectType(field.Type)) == nil {
			// Type is not supported.
			return nil
		}
	}

	// Reuse the unmarshaler facts when the successive type unwrappings land
	// on the same type (the common non-pointer, non-slice case).
	derefT := indirectType(field.Type)
	derefU := m
	if derefT != field.Type {
		derefU = isTextUnmarshaler(reflect.Zero(derefT))
	}
	// An element's facts are its own: a slice's element after one pointer,
	// not what an array element of it holds, so an array type that
	// unmarshals itself is decoded as one.
	elemT := ft
	if isSlice {
		elemT = indirectType(derefT.Elem())
	}
	elemU := derefU
	if elemT != derefT {
		elemU = isTextUnmarshaler(reflect.Zero(elemT))
	}

	// Non-pointer builtin scalars without unmarshalers or custom converters
	// can skip decode's dispatch entirely; converter registration resets the
	// cache, so this build-time decision stays valid.
	fastKind := reflect.Invalid
	if k := field.Type.Kind(); k != reflect.Pointer && !m.IsValid &&
		getBuiltinConverter(k) != nil && c.converter(field.Type) == nil && field.IsExported() {
		fastKind = k
	}
	pointee, elems := reflect.Invalid, reflect.Invalid
	native := c.decodesNatively(derefT, derefU)
	if k := derefT.Kind(); derefT != field.Type && !derefU.IsValid &&
		getBuiltinConverter(k) != nil && c.converter(derefT) == nil && field.IsExported() {
		pointee = k
	} else if native && field.IsExported() {
		elems = derefT.Elem().Kind()
		if derefT != field.Type {
			pointee = reflect.Slice
		}
	}

	f := &fieldInfo{
		typ:              field.Type,
		fastKind:         fastKind,
		pointee:          pointee,
		elems:            elems,
		offset:           field.Offset,
		placed:           true,
		passable:         field.IsExported() || field.Anonymous,
		name:             field.Name,
		alias:            alias,
		aliasLower:       utilstrings.ToLower(alias),
		canonicalAlias:   canonicalAlias,
		tagged:           tagged,
		unmarshalerInfo:  m,
		derefUnmarshaler: derefU,
		elemUnmarshaler:  elemU,
		isMultipart:      isMultipartField(field.Type),
		nativeSlice:      native,
		// A slice type with a converter of its own is decoded as a whole from
		// the field's own key, as one that unmarshals itself is, so no key
		// names an index below it.
		isSliceOfStructs: isSlice && isStruct && c.converter(derefT) == nil,
		isAnonymous:      field.Anonymous,
		isRequired:       options.Contains("required"),
		defaultValue:     options.getDefaultOptionValue(),
	}
	f.whole = f.isMultipart || isStruct && (elemU.IsValid || c.converter(ft) != nil)
	if f.takesIndex() && elemT.Kind() == reflect.Struct {
		f.placed = derefT == field.Type
		byPointer := derefT.Elem().Kind() == reflect.Pointer
		if f.whole {
			// A field of the elements' type is decoded the way they are.
			f.elem = wholeElement(c.createField(reflect.StructField{Name: field.Name, Type: elemT}, "", tag))
		} else if f.elemStruct = elemT; c.needsDefaultsWalk(elemT, tag, map[reflect.Type]bool{}) {
			f.elemDefaults = elemDefaultsByValue
			if byPointer {
				f.elemDefaults = elemDefaultsByPointer
			}
		}
		if size := derefT.Elem().Size(); field.IsExported() && size <= math.MaxUint32 {
			f.elemStride = uint32(size)
			f.ptr = reflect.Zero(reflect.PointerTo(derefT)).Interface()
			if byPointer {
				f.way = wayPointer
			} else if f.elemDefaults == elemDefaultsByValue {
				f.way = wayDefaults
			}
		}
	}
	if derefU.IsValid {
		self := derefT
		if derefU.IsSliceElement {
			self = elemT
		}
		f.text, _ = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.Zero(reflect.PointerTo(self)))
	}
	if field.IsExported() && !f.takesIndex() && !f.isMultipart {
		switch {
		case c.converter(derefT) != nil:
			f.way = wayCustom
		case derefU.IsPtr:
			f.way = wayText
		case derefU.IsValid || isSlice && c.converter(elemT) != nil:
			f.way = wayCustom
		}
		if f.way != 0 {
			f.ptr = reflect.Zero(reflect.PointerTo(derefT)).Interface()
		}
	}
	f.resolveDefault()
	return f
}

// isKeyedMap reports whether t is a map type that neither a converter nor
// encoding.TextUnmarshaler decodes as a whole, so that only keys below a field
// of it could fill it.
func (c *cache) isKeyedMap(t reflect.Type) bool {
	return t.Kind() == reflect.Map && c.converter(t) == nil && !isTextUnmarshaler(reflect.Zero(t)).IsValid
}

// createMapField creates the fieldInfo for a map field, which is decoded from
// keys of the form "<alias>.<key>", one map entry per key. Only maps with
// string keys are supported. Their values must be ones the decoder fills from
// text: scalars, types with a converter or encoding.TextUnmarshaler, and
// pointers to or slices of those. Any other map field without a converter of
// its own cannot be decoded and is ignored, as before.
func (c *cache) createMapField(field reflect.StructField, alias, canonicalAlias string, options tagOptions, tag string, tagged bool) *fieldInfo {
	t := field.Type
	if t.Key().Kind() != reflect.String || c.isKeyedMap(t.Elem()) {
		return nil
	}
	// The value is described as a field of the value type, so decode handles
	// it the way it handles any field of that type.
	value := c.createField(reflect.StructField{Name: field.Name, Type: t.Elem()}, "", tag)
	if value == nil || value.isMultipart || !c.decodesFromText(value) {
		return nil
	}
	f := &fieldInfo{
		typ:            t,
		fastKind:       reflect.Invalid,
		offset:         field.Offset,
		placed:         true,
		name:           field.Name,
		alias:          alias,
		aliasLower:     utilstrings.ToLower(alias),
		canonicalAlias: canonicalAlias,
		tagged:         tagged,
		isAnonymous:    field.Anonymous,
		isRequired:     options.Contains("required"),
		defaultValue:   options.getDefaultOptionValue(),
		mapValue:       []pathPart{startPlace.part(value)},
		entries:        newMapEntryPool(t),
	}
	if field.IsExported() && f.defaultValue == "" {
		f.ptr = reflect.Zero(reflect.PointerTo(t)).Interface()
		f.stringMap = value.fastKind == reflect.String && t.Key() == reflect.TypeFor[string]() && t.Elem() == reflect.TypeFor[string]()
		f.entriesAlike = value.fastKind|value.pointee|value.elems != reflect.Invalid
	}
	f.resolveDefault()
	return f
}

// decodesFromText reports whether a map value described by f is filled from
// text. A struct, or a slice of them, needs a converter or
// encoding.TextUnmarshaler for that, since its fields have no keys of their own
// here.
func (c *cache) decodesFromText(f *fieldInfo) bool {
	t := indirectType(f.typ)
	// A type with a converter of its own, or that unmarshals itself, such as
	// a slice type implementing encoding.TextUnmarshaler, is decoded as a
	// whole.
	if c.converter(t) != nil || f.derefUnmarshaler.IsValid && !f.derefUnmarshaler.IsSliceElement {
		return true
	}
	if f.isSliceOfStructs {
		return f.elemUnmarshaler.IsValid || c.converter(indirectType(t.Elem())) != nil
	}
	if t.Kind() == reflect.Struct {
		return f.derefUnmarshaler.IsValid || c.converter(t) != nil
	}
	return true
}

// decodesNatively reports whether decode hands a value of t, whose
// encoding.TextUnmarshaler facts are u, to decodeBuiltinSlice. It does for a
// slice whose elements are of a builtin kind, or point to such, if neither the
// slice nor its elements unmarshal themselves or have a converter. Registering a
// converter resets the cache, so the answer for a field holds for as long as its
// metadata.
func (c *cache) decodesNatively(t reflect.Type, u unmarshaler) bool {
	return isNativeSlice(t) && u.IsSliceElement && !u.IsValid &&
		c.converter(t) == nil && c.converter(indirectType(t.Elem())) == nil
}

// converter returns the converter registered for a type, or nil.
func (c *cache) converter(t reflect.Type) *valueConverter {
	reg := c.regconv.Load()
	if reg == nil || reg.slots&(1<<typeSlot(t)) == 0 {
		return nil
	}
	return reg.m[typeAddr(t)]
}

// ----------------------------------------------------------------------------

// structInfo is what a decoder knows of a struct type.
type structInfo struct {
	*structMeta
	// lists are the first lists in the struct that keys went through, see keepList.
	lists atomic.Pointer[[]listPath]
	// paths caches the parsed paths rooted at this struct type. Its keys are
	// cloned, so they never alias reused request buffers.
	paths pathCache
}

// structMeta is the metadata of a struct type under one configuration. It does
// not change once it is built, other than to take what is worked out when first
// asked for, so decoders can share it (see metaStore).
type structMeta struct {
	typ reflect.Type // the struct described
	tag string       // the alias tag it was built with
	// by is the cache that built it. What is worked out later is worked out from
	// the metadata of that cache: the one that asks can belong to a decoder that
	// has been reconfigured since, and other decoders would get what it finds.
	by           *cache
	fields       []*fieldInfo
	fieldsByName map[string]*fieldInfo
	// foldedByName holds, under ExactNames, the fields by lowercase alias. It
	// finds a tag in another case, for spelledOther to refuse.
	foldedByName map[string]*fieldInfo
	// namesakes holds, by alias as written, the fields that a key names only if
	// it is spelled exactly so. In any other case the key names another field
	// or none. It is nil if there are no such fields, see addNamesakes.
	namesakes          map[string]*fieldInfo
	anonymousPtrFields []int
	// requiredGroups lists the required fields in the order that hit searches
	// them in. The index of each is the one a requiredSet has it under.
	requiredGroups []requiredGroup
	// requiredUnexported is set if the decoder cannot set the field of a required
	// group in some destination, see mayBeUnreachable.
	requiredUnexported bool
	// direct holds the paths that resolve statically, and directIndex finds
	// them by key. Both are built once and immutable, see buildDirectPaths.
	direct      []directPath
	directIndex foldIndex
	// segments is the most fields a direct path can name, whether or not the cap
	// left the path out.
	segments int
	// leads has the bits, see firstBit, of the names that keys without a direct path
	// can start with and still name a field. Such keys lead on to an index, a map key
	// or a field that the cap left out. With caseTwins set, it has all bits.
	leads uint64
	// plain is set if a tally can keep what a call has to know of the struct, so
	// that decodeDirect can decode its keys. allSettable is set if every key also
	// leads to a field that setDirect sets, or to a struct held by value.
	plain, allSettable bool
	// custom is set if setCustom sets one of the fields that direct leads to. What
	// it calls can panic, so decodeGuarded has to decode the keys then.
	custom bool
	// allRequired has a bit set for each of the first 64 required groups.
	allRequired uint64
	// maps has bit nameBit(alias) set for each map field decoded entry by entry.
	maps uint64
	// defaults is the setDefaults walk of this struct tree, see buildDefaults.
	defaults defaultsPlan
	// pointed caches pointedTypes for a walk that starts at this struct.
	pointed atomic.Pointer[pointedSet]
	// asElement caches elementPlan, the struct as a slice element.
	asElement atomic.Pointer[elementPlan]
	// asElementDefaults caches elementDefaults, what the struct takes as a
	// slice element the decoder makes.
	asElementDefaults atomic.Pointer[elementDefaults]
	// elementsChecked caches checksElements: 0 until asked, then 1 for no
	// and 2 for yes.
	elementsChecked atomic.Int32
	// needsDefaultsWalk reports whether the setDefaults walk can have any
	// effect on this struct tree. It is set when a default tag option, or an
	// anonymous embedded pointer field for the walk to allocate, exists
	// anywhere in the tree. The decoder skips the walk otherwise.
	needsDefaultsWalk bool
	// exact is set when the info was built for ExactNames.
	exact bool
	// caseTwins is what hasCaseTwins reports. If it is set, there are no direct
	// paths.
	caseTwins bool
}

// addByName indexes fields by name (see key), and the first field of a name
// wins. It leaves out the embedded structs if skipEmbedded is set.
func (i *structMeta) addByName(fields []*fieldInfo, skipEmbedded bool) {
	for _, field := range fields {
		if field.spelledOnly || skipEmbedded && field.promotes() {
			continue
		}
		if _, exists := i.fieldsByName[i.key(field)]; !exists {
			i.fieldsByName[i.key(field)] = field
		}
	}
}

// addNamesakes indexes the fields whose names differ only in case from one in
// fieldsByName, so that a key spelled exactly like one of them names it. Any
// other spelling names the same field as without them. An embedded struct
// neither is nor has such a namesake, because its name leads to its fields in
// any case.
func (i *structMeta) addNamesakes() {
	for _, f := range i.fields {
		first := i.fieldsByName[i.key(f)]
		if f.promotes() || !f.spelledOnly && (first.alias == f.alias || first.promotes()) {
			continue
		}
		if g := i.fieldsByName[f.alias]; g != nil && g.alias == f.alias && !g.promotes() {
			continue // a tag, which under ExactNames comes before a Go name
		}
		if _, exists := i.namesakes[f.alias]; exists {
			continue
		}
		if i.namesakes == nil {
			i.namesakes = make(map[string]*fieldInfo)
		}
		i.namesakes[f.alias] = f
	}
}

// key is the name f is indexed by. That is its alias in lower case or, for a
// tagged field under ExactNames, its tag as written.
func (i *structMeta) key(f *fieldInfo) string {
	if i.exact && f.tagged {
		return f.alias
	}
	return f.aliasLower
}

func (i *structMeta) get(alias string) *fieldInfo {
	if i.namesakes != nil {
		if field, ok := i.namesakes[alias]; ok {
			return field
		}
	}
	// fieldsByName is keyed by lowercase alias (or a tag as written, see key),
	// so the raw probe settles an already-lowercase one without folding. A
	// mixed-case alias is folded into a stack buffer and probed from there: the
	// compiler elides the string conversion in a map index, so that allocates
	// nothing either.
	if field, ok := i.fieldsByName[alias]; ok {
		return field
	}
	if n := len(alias); n <= maxDirectKeyLen {
		var buf [maxDirectKeyLen]byte
		if !foldASCIILower(buf[:], alias) {
			if i.exact {
				return i.foldedByName[alias] // a tag in another case
			}
			return nil // already lowercase: the probe above was conclusive
		}
		if field := i.fieldsByName[string(buf[:n])]; field != nil || !i.exact {
			return field
		}
		return i.foldedByName[string(buf[:n])]
	}
	lower := utilstrings.ToLower(alias)
	if field := i.fieldsByName[lower]; field != nil || !i.exact {
		return field
	}
	return i.foldedByName[lower]
}

// buildRequiredFields lists the required fields of info's struct and of the
// structs it holds by value or embeds, also through a pointer. A group is one
// field, told by its index chain and not by its key: the field of an embedded
// struct and that of a named struct tagged with the embedded one's name share a
// key, and each stays required. So does a field that no key reaches.
//
// The groups are in the order that compareWay gives them.
func (c *cache) buildRequiredFields(info *structMeta) []requiredGroup {
	var groups []requiredGroup
	for _, field := range info.fields {
		if len(field.index) > 1 {
			continue // the embedded struct that a promoted field is from gives it
		}
		if ft := indirectType(field.typ); ft.Kind() == reflect.Struct && (ft == field.typ || field.isAnonymous) && !field.whole {
			nested := c.get(ft).requiredGroups
			for i := range nested {
				groups = append(groups, newRequiredGroup(field.canonicalAlias+"."+nested[i].key, slices.Concat(field.index, nested[i].index), nested[i].field))
			}
		}
		if field.isRequired {
			groups = append(groups, newRequiredGroup(field.canonicalAlias, field.index, field))
		}
	}
	return groups
}

// hasCaseTwins reports whether two field names differ only in case, either in
// info or in a struct that its direct paths or its required keys reach into.
func (c *cache) hasCaseTwins(info *structMeta) bool {
	if info.namesakes != nil {
		return true
	}
	if info.exact { // else fieldsByName is keyed in lower case
		folded := make(map[string]bool, len(info.fieldsByName))
		for key := range info.fieldsByName {
			lower := utilstrings.ToLower(key)
			if folded[lower] {
				return true
			}
			folded[lower] = true
		}
	}
	for _, f := range info.fields {
		ft := indirectType(f.typ)
		if ft.Kind() == reflect.Struct && (ft == f.typ || f.isAnonymous) && !f.whole && c.get(ft).caseTwins {
			return true
		}
	}
	return false
}

// containsAlias reports whether a field of infos takes the name of f (see key).
// Under ExactNames an embedded struct takes none.
func containsAlias(infos []*structMeta, f *fieldInfo) bool {
	for _, info := range infos {
		if g, ok := info.fieldsByName[info.key(f)]; ok && (!info.exact || !g.promotes()) {
			return true
		}
	}
	return false
}

// containsSpelling reports whether f cannot be a namesake (see addNamesakes) of
// the fields of infos. It cannot if one of them has its name in the same case,
// or in any case at another embedding depth, or if f or the field that takes its
// name in any case is an embedded struct.
func containsSpelling(infos []*structMeta, f *fieldInfo) bool {
	if f.promotes() {
		return true
	}
	for _, info := range infos {
		if g, ok := info.fieldsByName[info.key(f)]; ok && (g.alias == f.alias || g.promotes() || len(g.index) != len(f.index)) {
			return true
		}
		for alias, g := range info.namesakes {
			if alias == f.alias || len(g.index) != len(f.index) && utils.EqualFold(alias, f.alias) {
				return true
			}
		}
	}
	return false
}

type fieldInfo struct {
	typ reflect.Type
	// fastKind is the field's builtin scalar kind when decode can set it
	// directly, and Invalid otherwise. Decode can for an exported field that is
	// no pointer and has no unmarshaler or custom converter. Decode sets no
	// unexported field, and never asks an unexported field's kind.
	fastKind reflect.Kind
	// pointee is the like for a field that points to such a scalar, and holds its
	// kind. elems is the like for a slice of them, or of pointers to them, and holds
	// the kind of the elements. For a pointer to such a slice, pointee is Slice.
	pointee, elems reflect.Kind
	// offset is where the field lies in the struct whose structMeta holds this
	// fieldInfo, if placed is set. It is not for a field promoted through an
	// embedded pointer, nor for a pointer to a slice of structs, see goFar.
	offset uintptr
	placed bool
	// passable is set if the fields of a struct that this one holds can be set
	// through it. They can for any but a named field that is unexported.
	passable bool
	// index is the field index chain relative to the struct type whose
	// structMeta holds this fieldInfo. Promoted fields carry the full chain
	// through the embedded structs, and a copy is made per promotion level.
	index []int
	// name is the field name in the struct.
	name  string
	alias string
	// aliasLower is the pre-computed lowercase alias for fast lookups.
	aliasLower string
	// spelledOnly is set on a promoted field if another embedded struct promotes
	// one from the same depth whose name differs from its own only in case. Only
	// a key spelled exactly like it reaches it.
	spelledOnly bool
	// canonicalAlias is almost the same as the alias, but is prefixed with
	// an embedded struct field alias in dotted notation if this field is
	// promoted from the struct.
	// For instance, if the alias is "N" and this field is an embedded field
	// in a struct "X", canonicalAlias will be "X.N".
	canonicalAlias string
	// tagged is set when the alias comes from the tag, which ExactNames then
	// matches as written.
	tagged bool
	// unmarshalerInfo contains information regarding the
	// encoding.TextUnmarshaler implementation of the field type.
	unmarshalerInfo unmarshaler
	// derefUnmarshaler caches the encoding.TextUnmarshaler information for the
	// field type after one pointer dereference, which is what the decoder sees
	// after walking to the field. Only the type-level flags are meaningful, as
	// the decoder binds instances to live values itself.
	derefUnmarshaler unmarshaler
	// elemUnmarshaler is like derefUnmarshaler but for the fully unwrapped
	// slice element type. The decoder uses it when a path ends at a slice index
	// (e.g. "a.0") and the value at hand is an element of the slice field.
	elemUnmarshaler unmarshaler
	// isMultipart indicates whether the field type is one of the supported
	// multipart file header shapes. It is precomputed so that the decoder can
	// skip the type comparisons on every other field.
	isMultipart bool
	// whole marks a file field, or a struct (or slice of them) that a converter
	// or encoding.TextUnmarshaler fills. No key continues into the struct's own
	// fields.
	whole bool
	// nativeSlice is set when the field type after one pointer dereference, as
	// for derefUnmarshaler, is a slice that decode hands decodeBuiltinSlice
	// directly (see decodesNatively). A path ending at an index never meets
	// one, because only a slice of structs takes an index, and its element is a
	// struct or an array.
	nativeSlice bool
	// isSliceOfStructs indicates if the field type is a slice of structs, other
	// than one its own converter fills as a whole.
	isSliceOfStructs bool
	// slot is the place, plus one, of the field's own path in structMeta.direct, or 0
	// if it has none, see ownPath.
	slot int32
	// elemStruct is the struct of the elements of a slice of structs that keys
	// name by index and go on below. It is nil for any other field.
	elemStruct reflect.Type
	// elem stands for the struct of the elements of a slice of structs that are decoded as
	// a whole, see wholeElement. It is nil for any other field.
	elem *structInfo
	// elemDefaults tells whether elemStruct has defaults to set or embedded
	// pointers to allocate, and whether the slice holds its elements by value
	// or by pointer (see defaultElement).
	elemDefaults uint8
	// elemStride is how far apart the elements of elemStruct, or of elem, or the pointers
	// to them, lie in the slice. It is 0 if enter cannot get to one by it, as in an
	// unexported field.
	elemStride uint32
	// way is what else enter has to know to get to an element. In a field
	// that takes no index it tells setDirect whether setCustom sets the field.
	way uint8
	// ptr is a nil pointer to the field's type, or to the one it points to, if
	// setCustom or setEntry sets the field or elemStride is set (see valueAt).
	ptr any
	// text is a nil pointer to the type that unmarshals itself: the field's, the
	// one it points to, or that of its elements (see textAt).
	text encoding.TextUnmarshaler
	// isAnonymous indicates whether the field is embedded in the struct and
	// expanded as such. An embedded pointer leading back to the struct is a
	// named field instead (see leadsBack).
	isAnonymous bool
	isRequired  bool
	// group is one more than the place of the field in the requiredGroups of the
	// struct, or 0 if it has none there.
	group        int32
	defaultValue string
	// def is the default option resolved at build time (see resolveDefault). It
	// is nil for the fields that have none.
	def *fieldDefault
	// mapValue is set for a map field decoded entry by entry. It is the path
	// part that decode fills a map value with, and describes the map's value
	// type as a field of its own. It is nil for every other field.
	mapValue []pathPart
	// mapRoot is the path of an entry named by the bare alias, the same for every key.
	mapRoot []pathPart
	// far is what goFar gives a part that leads from the struct to this field, if
	// keys go on below it to an index or a map key.
	far     *farPart
	entries *sync.Pool
	// stringMap is set for an exported map field without a default option whose values are
	// plain strings.
	stringMap bool
	// entriesAlike is set for a map field whose values are decoded without running the
	// code of a converter or of an UnmarshalText, which could do anything.
	entriesAlike bool
}

type defaultsPlan struct {
	allocs [][]int // nil embedded pointers to allocate, parents first
	steps  []defaultStep
	// structs lists the structs the steps lie in other than the plan's own,
	// each after the one that holds it (see defaultsWalk).
	structs []planStruct
	// types has the typeBit of each of structs set.
	types uint64
	// aliases reports that two of structs could be one struct in a destination
	// the caller filled. For that they must be of one type, and at least one of
	// them reached through a pointer.
	aliases bool
	// placed is the walk by offsets, for a destination without pointers in it.
	placed placedDefaults
}

// planStruct is a struct that a defaults plan reaches without a pointer step.
// It is held by value, or behind an embedded pointer the plan expands.
type planStruct struct {
	index  []int   // to the struct, or to the embedded pointer to it
	typ    uintptr // the struct's type, as typeAddr gives it
	parent int     // the one of defaultsPlan.structs holding it, or -1
	ptr    bool    // index ends at an embedded pointer
}

// defaultStep is a defaulted field, or a named struct pointer walked when set.
type defaultStep struct {
	field *fieldInfo
	index []int
	in    int // the one of defaultsPlan.structs holding the field, or -1
}

// The values of fieldInfo.elemDefaults.
const (
	elemDefaultsNone      = iota // nothing to default in an element
	elemDefaultsByValue          // struct elements to default
	elemDefaultsByPointer        // pointer elements to default as they are allocated
)

// The values of fieldInfo.way. It is 0 for a slice that holds the elements by
// value, with nothing to default in them, and for a field that neither enter nor
// setCustom deals with. A path that leads through pointers has wayFar in place of
// its field's.
const (
	wayPointer  = 1 + iota // the slice holds pointers to the elements
	wayDefaults            // it holds them by value, and new ones take defaults
	wayCustom              // a converter fills the field, or an UnmarshalText
	wayText                // the UnmarshalText of a pointer to it does
	wayFar                 // pointers lead to the field, see farPart
)

// fieldDefault is what setDefaults assigns for a field's default option. val is
// for a scalar field, converted to the field type, or a pointer field,
// converted to the pointee type. slice is a template that a slice field's
// default is copied from. An element that failed to convert leaves the template
// short and sets err, which is reported each time the default applies. A kind
// that takes no default leaves val and slice unset and sets unsupported.
type fieldDefault struct {
	val   reflect.Value
	slice reflect.Value
	value fieldValue // val or slice, for placedDefaults
	err   error
	// unsupported is set for a field of a kind that takes no default.
	unsupported bool
}

type pathPart struct {
	field *fieldInfo
	hops  []pathHop // path to the field: walks structs using field indices.
	index int       // struct index in slices of structs.
	// offset is where the field lies in the struct the part starts in, if placed
	// is set (see place).
	offset uint32
	// keyStart is where the index begins in the path or, for a terminal part
	// through a map field, the key of the map entry. That is the same for all
	// entries of the map, whose paths share the part. Zero marks a mapRoot part,
	// whose key follows the first '.'.
	keyStart int32
	// soleIndex is the single struct field index that hops walks, or -1 (see
	// soleHopIndex).
	soleIndex int32
	// stride is the field's elemStride for a part with an index, if placed is set
	// or way is wayFar.
	stride uint32
	way    uint8 // the field's, if placed is set, or wayFar
	placed bool
	// kind is the field's fastKind if placed is set. The decoder then sets the
	// field at its offset. It is Invalid for any other field. pointee and elems
	// are the field's in the same way. Only one of the three is valid, or both of
	// these for a pointer to a slice.
	kind, pointee, elems uint8
	// elem marks a terminal part whose path ended at a slice index ("a.0"). The
	// decoder's value is then an element of the slice field and not the field
	// itself.
	elem bool
	// checks tells markElements whether the element a part names holds required
	// checks, or whether one below it can (see elementChecksAt).
	checks uint8
	// required is set on a part that can settle a required group of the struct it
	// starts in (see structMeta.requires), if it has an index or is the first of the
	// path, or leads to an entry of a map (see structMeta.providedBelow). Only that of
	// the first and of those is of use. A direct path has its hits instead.
	required bool
}

// settable reports whether setDirect sets the field of the part, which has no
// index.
func (p *pathPart) settable() bool {
	return p.kind|p.pointee|p.elems != uint8(reflect.Invalid) || p.way >= wayCustom && p.field.mapValue == nil
}

// runsCode reports whether setDirect runs the code of a converter, or of an
// UnmarshalText, to set the field of the part.
func (p *pathPart) runsCode() bool {
	if p.way == wayFar {
		p = &p.hops[0].far.part
	}
	return p.way >= wayCustom
}

// namesEntry reports whether the part leads to an entry of a map that setEntry
// can set.
func (p *pathPart) namesEntry() bool {
	return (p.placed || p.way == wayFar) && p.field.mapValue != nil && p.field.ptr != nil
}

// entriesAlike reports whether the part leads to an entry of a map, and setting one does
// nothing else, whatever its key. Then those of several keys can be set in one go.
func (p *pathPart) entriesAlike() bool {
	return p.field.entriesAlike && !p.required && p.namesEntry()
}

// entryStart returns where the key of the map entry begins in path, which the
// part is of.
func (p *pathPart) entryStart(path string) int {
	if p.keyStart != 0 {
		return int(p.keyStart)
	}
	return strings.IndexByte(path, '.') + 1
}

// over returns the part with the hops that lead to its field.
func (p pathPart) over(hops []pathHop) pathPart {
	p.hops, p.soleIndex = hops, soleHopIndex(hops)
	return p
}

// soleHopIndex returns the single struct field index hops walks. It returns -1
// when the walk needs decode's general loop, which is for several hops, a
// promoted field's index chain, or embedded pointers to allocate on the way.
func soleHopIndex(hops []pathHop) int32 {
	if len(hops) != 1 || hops[0].ensure != nil || len(hops[0].index) != 1 {
		return -1
	}
	return int32(hops[0].index[0]) //nolint:gosec // G115 - a type has fewer fields
}

// pathHop describes one named-field lookup along a path. index is the field
// index chain relative to the struct at this level, with more than one element
// when the field is promoted from embedded structs. ensure lists the anonymous
// pointer fields of that struct that must be allocated before the walk so that
// promoted fields stay reachable. It is nil if there are none. far is set in the
// first hop of a part whose way is wayFar.
type pathHop struct {
	index  []int
	ensure *[]int
	far    *farPart
}

// hopTo returns the hop to f, a field of the struct.
func (info *structMeta) hopTo(f *fieldInfo) pathHop {
	hop := pathHop{index: f.index}
	if len(info.anonymousPtrFields) > 0 {
		hop.ensure = &info.anonymousPtrFields
	}
	return hop
}

// ----------------------------------------------------------------------------

func indirectType(typ reflect.Type) reflect.Type {
	if typ.Kind() == reflect.Pointer {
		return typ.Elem()
	}
	return typ
}

// fieldAlias parses a field tag to get a field alias.
func fieldAlias(field reflect.StructField, tagName string) (alias string, options tagOptions) {
	if tag := field.Tag.Get(tagName); tag != "" {
		alias, options = parseTag(tag)
	}
	if alias == "" {
		alias = field.Name
	}
	return alias, options
}

// tagOptions is the string following a comma in a struct field's tag, or
// the empty string. It does not include the leading comma. Keeping the raw
// comma-separated string avoids the []string allocation of strings.Split on
// hot paths (the encoder parses tags on every Encode call).
type tagOptions string

// parseTag splits a struct field's url tag into its name and comma-separated
// options.
func parseTag(tag string) (string, tagOptions) {
	if before, after, ok := strings.Cut(tag, ","); ok {
		return before, tagOptions(after)
	}
	return tag, ""
}

// Contains checks whether the tagOptions contains the specified option.
func (o tagOptions) Contains(option string) bool {
	if o == "" {
		return false
	}
	for s := range strings.SplitSeq(string(o), ",") {
		if s == option {
			return true
		}
	}
	return false
}

func (o tagOptions) getDefaultOptionValue() string {
	if o == "" {
		return ""
	}
	for s := range strings.SplitSeq(string(o), ",") {
		if value, ok := strings.CutPrefix(s, "default:"); ok {
			return value
		}
	}
	return ""
}
