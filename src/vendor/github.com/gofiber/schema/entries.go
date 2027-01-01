package schema

import (
	"reflect"
	"strings"
	"sync"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
)

// mapEntries is a map that a key names an entry of. Most of the next keys name others.
type mapEntries struct {
	part *pathPart      // leads to the map, and is nil if there is none
	base unsafe.Pointer // the struct that part starts in
	name string         // what the keys of the entries start with
	// many is set if the key's own entry is not set yet, as many more seem to follow.
	many bool
}

// has reports whether key names an entry of the map.
func (e *mapEntries) has(key string) bool {
	n := len(e.name) // the first letters tell most names apart
	return e.part != nil && len(key) > n && key[0] == e.name[0] && key[:n] == e.name
}

// entryRun tells what the pairs next to each other whose keys name entries of a map set.
type entryRun struct {
	end    int  // the place of the first pair after them
	single bool // each key has one pair
	// entries is how many entries they set, and text how long the text of their keys is.
	entries, text int
}

// runFrom returns the run that starts with the i-th pair, which names an entry of the map. An
// empty value sets none unless empties is set.
func (e *mapEntries) runFrom(p *pairs, i int, empties bool) entryRun {
	slots, name := p.slots, e.name
	keys, values, n := p.keys[:len(slots)], p.values[:len(slots)], len(name)
	// A short name is compared as a word, of which a key that starts with it gives the
	// letters.
	var word uint64
	mask, short := uint64(1)<<(8*n)-1, n <= 8 && len(keys[i]) >= 8
	if short {
		word = swar.Load8(keys[i], 0)
	}
	r := entryRun{single: true}
	for ; i < len(slots); i++ {
		if slots[i] != keyParsed {
			if slots[i] == keyAgain || slots[i] == keyTaken {
				r.single = false
				continue
			}
			if slots[i] != keyApart {
				break
			}
			r.single = false
		}
		key := keys[i]
		if len(key) <= n {
			break
		}
		if short && len(key) >= 8 {
			if (swar.Load8(key, 0)^word)&mask != 0 {
				break
			}
		} else if key[:n] != name {
			break
		}
		if empties || values[i] != "" {
			r.entries++
			r.text += len(key) - n
		}
	}
	r.end = i
	return r
}

// manyEntries is how many entries of a map next to each other are set for less in one go.
const manyEntries = 4

// enterMap is setEntry for a key that others may follow with entries of the same map. If
// its entries are alike, it keeps the map in c.entries for them. next is that of
// decodeParsed. If many of the next pairs of p seem to name entries too, enterMap leaves
// that of key to decodeEntries, which sets them all in one go. If p is nil, any keys can
// come before the next such one, and an element of a list can move until then. So a map is
// only kept then if no list is on the way to it.
func (d *Decoder) enterMap(c *decodeCall, p *pairs, next int, part *pathPart, base unsafe.Pointer, key string, start int, values []string, grow *growTracker) error {
	if (p != nil || base == c.base) && part.entriesAlike() {
		c.entries = mapEntries{part: part, base: base, name: key[:start]}
		if far := next + manyEntries - 2; p != nil && far < len(p.slots) && p.slots[far] == keyParsed && c.entries.has(p.keys[far]) {
			c.entries.many = true
			return nil
		}
	}
	return d.setEntry(part, base, key, start, values, grow)
}

// decodeEntries decodes the pairs from the i-th on for as long as they name entries of the
// map in c.entries, and forgets that map, as what holds it can move with a later key. The key
// before them led to the map, and first is the place of its first pair. decodeEntries
// returns the place of the first other pair, and errs with the errors it met added.
func (d *Decoder) decodeEntries(c *decodeCall, grow *growTracker, p *pairs, first, i int, errs MultiError) (int, MultiError) {
	e := c.entries
	c.entries.part = nil
	f, at, start := e.part.field, unsafe.Add(e.base, e.part.offset), len(e.name)
	if e.part.way == wayFar {
		var err error
		if at, _, err = e.part.follow(e.base, &grow.used); err != nil {
			return i, appendError(errs, p.keys[first], err) // the next key reports it again
		}
	}
	if e.many {
		r := e.runFrom(p, first, d.zeroEmpty)
		if f.stringMap && r.single {
			setStrings((*map[string]string)(at), p, first, start, r, d.zeroEmpty)
		} else {
			errs = d.setEntries(at, f, p, first, start, r, grow, errs)
		}
		return r.end, errs
	}
	for i < len(p.slots) && (p.slots[i] == keyParsed || p.slots[i] == keyApart) && e.has(p.keys[i]) {
		key := p.keys[i]
		values, next := p.values[i:i+1:i+1], i+1
		if !p.oneValue(i) {
			values, next = p.valuesAt(i)
		}
		i = next
		if f.stringMap {
			d.setString((*map[string]string)(at), key[start:], lastOf(values))
			continue
		}
		errs = appendError(errs, key, d.decodeMapEntry(f.valueAt(at), f, key, start, values, grow))
	}
	return i, errs
}

// setStrings sets the entries of m that the keys of p name from start on, from the i-th to
// the end of r. A key can lie in a buffer that the caller reuses, so m gets copies.
func setStrings(m *map[string]string, p *pairs, i, start int, r entryRun, empties bool) {
	if r.entries == 0 {
		return
	}
	entries := *m
	if entries == nil {
		entries = make(map[string]string, r.entries)
		*m = entries
	}
	keys, values := p.keys[i:r.end], p.values[i:r.end]
	text := textCopies{left: r.text}
	for i, key := range keys {
		value := values[i]
		if value == "" && !empties {
			continue
		}
		entries[utils.UnsafeString(text.copy(key[start:]))] = value
	}
}

// setEntries is setStrings for a map of any values, and for keys with several.
func (d *Decoder) setEntries(at unsafe.Pointer, f *fieldInfo, p *pairs, i, start int, r entryRun, grow *growTracker, errs MultiError) MultiError {
	m := f.valueAt(at)
	e, _ := f.entries.Get().(*mapEntry)
	text := textCopies{left: r.text}
	for i < r.end {
		key := p.keys[i]
		values, next := p.values[i:i+1:i+1], i+1
		if !p.oneValue(i) {
			values, next = p.valuesAt(i)
		}
		i = next
		if d.skipsEntry(f, values) {
			continue
		}
		v, err := d.fillEntry(e, f, key, values, grow)
		if err == nil {
			f.storeEntry(m, utils.UnsafeString(text.copy(key[start:])), v, e, r.entries)
		}
		e.val.SetZero()
		errs = appendError(errs, key, err)
	}
	f.entries.Put(e)
	return errs
}

// setEntry sets an entry of the map that part leads to in the struct at base to the
// values of key, as decode does. The key of the entry is key from start on. The part has
// to be one with namesEntry set.
func (d *Decoder) setEntry(part *pathPart, base unsafe.Pointer, key string, start int, values []string, grow *growTracker) error {
	at := unsafe.Add(base, part.offset)
	if part.way == wayFar {
		var err error
		if at, _, err = part.follow(base, &grow.used); err != nil {
			return err
		}
	}
	if part.field.stringMap {
		d.setString((*map[string]string)(at), key[start:], lastOf(values))
		return nil
	}
	return d.decodeMapEntry(part.field.valueAt(at), part.field, key, start, values, grow)
}

// setString sets the entry key of m to value. An empty value counts only if ZeroEmpty is
// set, as for a field.
func (d *Decoder) setString(m *map[string]string, key, value string) {
	if value == "" && !d.zeroEmpty {
		return
	}
	if *m == nil {
		*m = make(map[string]string)
	}
	(*m)[strings.Clone(key)] = value
}

// skipsEntry reports whether values set no entry of the map that field f holds. A plain
// scalar field ignores an empty value unless ZeroEmpty is set, so such a value leaves the
// map as it is rather than storing a zero value.
func (d *Decoder) skipsEntry(f *fieldInfo, values []string) bool {
	return !d.zeroEmpty && lastOf(values) == "" && f.mapValue[0].field.fastKind != reflect.Invalid
}

// mapEntry is a key and a value to decode an entry of a map into.
type mapEntry struct {
	key, val reflect.Value
	at       unsafe.Pointer // the address of val
}

func newMapEntryPool(t reflect.Type) *sync.Pool {
	return &sync.Pool{New: func() any {
		val := reflect.New(t.Elem())
		return &mapEntry{key: reflect.New(t.Key()).Elem(), val: val.Elem(), at: val.UnsafePointer()}
	}}
}

// decodeMapEntry decodes values into the entry of v, the map that field f holds, whose
// key is path from start on, allocating the map on first use. The value
// is decoded as a field of the map's value type, so it converts, reports errors
// and takes the last of several values the way such a field does. The key is
// stored exactly as sent. What decoding the value allocates counts toward grow,
// as it does for a field, but the map itself does not.
func (d *Decoder) decodeMapEntry(v reflect.Value, f *fieldInfo, path string, start int, values []string, grow *growTracker) error {
	if d.skipsEntry(f, values) {
		return nil
	}
	e, _ := f.entries.Get().(*mapEntry)
	val, err := d.fillEntry(e, f, path, values, grow)
	if err == nil {
		f.storeEntry(v, strings.Clone(path[start:]), val, e, 0)
	}
	// The map holds copies; zero the pair so the pool keeps none of the request's data.
	e.val.SetZero()
	f.entries.Put(e)
	return err
}

// fillEntry decodes values into the value of e, or into one of its own, and returns its
// address.
func (d *Decoder) fillEntry(e *mapEntry, f *fieldInfo, path string, values []string, grow *growTracker) (unsafe.Pointer, error) {
	part, at := &f.mapValue[0], e.at
	if part.field.unmarshalerInfo.IsPtr {
		// decode hands UnmarshalText the address of the zero value it
		// fills, and a type may keep it, as one that points into its own
		// storage does. The map's copy then still points there, so such a
		// value is the entry's own: the pooled one is the next entry's,
		// and another call's.
		at = reflect.New(part.field.typ).UnsafePointer()
	}
	if part.setScalar(at, lastOf(values)) {
		return at, nil
	}
	if part.settable() {
		return at, d.setDirect(part, at, path, values, &grow.used)
	}
	return at, d.decode(reflect.NewAt(part.field.typ, at).Elem(), path, f.mapValue, values, nil, grow, false)
}

// storeEntry sets the entry key of m, the map that f holds, to the value at at. e is what
// that was decoded into, or would have been. If the map is nil, it makes one for the given
// number of entries.
func (f *fieldInfo) storeEntry(m reflect.Value, key string, at unsafe.Pointer, e *mapEntry, entries int) {
	val := e.val
	if at != e.at {
		val = f.mapValue[0].field.valueAt(at)
	}
	if m.IsNil() {
		m.Set(reflect.MakeMapWithSize(f.typ, entries))
	}
	e.key.SetString(key)
	m.SetMapIndex(e.key, val)
	e.key.SetZero()
}
