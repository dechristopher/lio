// Copyright 2012 The Gorilla Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package schema

import (
	"encoding"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"mime/multipart"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
	"github.com/gofiber/utils/v2/swar"
)

const (
	defaultMaxSize = 16000
	// maxAllocBytes bounds the slices and pointer targets one call allocates.
	// No per-field limit bounds them: keys reach new ones per parent element or
	// pointer path, and a key's values size the slice they decode to. The index
	// limit bounds how many elements a slice grows to, but not their size.
	maxAllocBytes = 8 << 20
)

// errNotPointerToStruct is returned by Decode for invalid destinations. It is a
// package variable so that the check does not allocate on every call.
var errNotPointerToStruct = errors.New("schema: interface must be a pointer to struct")

var errAllocLimit = errors.New("schema: keys allocate past the per-call limit")

// errValuesChanged reports values that yield more items than the commas they
// held when their decode began allow for. That can happen when a converter
// rewrites the values while it runs.
var errValuesChanged = errors.New("schema: values changed while being decoded")

// fileKeyValues stands in for the value of a multipart file's key in the decode
// view. Nothing writes through a source map's values, and the map it goes into
// is this package's own copy, so one slice serves every file key.
var fileKeyValues = []string{""}

// valuesOfFileKey returns the values a key of the files map decodes with:
// fileKeyValues, or none for an empty list. An empty list holds no file, just
// as a key with no values holds no value, so a required field it names is
// missing.
func valuesOfFileKey(files []*multipart.FileHeader) []string {
	if len(files) == 0 {
		return nil
	}
	return fileKeyValues
}

// NewDecoder returns a new Decoder.
func NewDecoder() *Decoder {
	return &Decoder{cache: newCache(), maxSize: defaultMaxSize}
}

// Decoder decodes values from a map[string][]string to a struct.
type Decoder struct {
	cache             *cache
	zeroEmpty         bool
	ignoreUnknownKeys bool
	maxSize           int
}

// SetAliasTag changes the tag used to locate custom field aliases.
// The default tag is "schema".
func (d *Decoder) SetAliasTag(tag string) {
	d.cache.l.Lock()
	d.cache.tag = tag
	d.cache.reset()
	d.cache.l.Unlock()
}

// ZeroEmpty controls the behaviour when the decoder encounters empty values in
// a map. If z is true and a key in the map has the empty string as a value then
// the corresponding struct field is set to the zero value. A field that no
// value could set is left alone, such as a struct without a converter or
// TextUnmarshaler. If z is false then empty strings are ignored.
//
// The default value is false, that is empty values do not change the value of
// the struct field.
func (d *Decoder) ZeroEmpty(z bool) {
	d.zeroEmpty = z
}

// IgnoreUnknownKeys controls the behaviour when the decoder encounters unknown
// keys in the map.
// If i is true and an unknown field is encountered, it is ignored. This is
// similar to how unknown keys are handled by encoding/json.
// If i is false then Decode will return an error. Note that any valid keys
// will still be decoded in to the target struct.
//
// To preserve backwards compatibility, the default value is false.
func (d *Decoder) IgnoreUnknownKeys(i bool) {
	d.ignoreUnknownKeys = i
}

// ExactNames controls how strictly a key has to name a field. If e is true:
//
//   - A field with a name in its tag matches only that name as written.
//   - A field without a name in its tag still matches its Go name in any case.
//   - A promoted field matches only its own name, and is not reached through the
//     name of the struct it is embedded in.
//   - A slice index matches only in plain digits ("items.0", not "items.00").
//   - A field shadows an embedded struct of its name, so a key through that name
//     reaches only the field's own fields.
//
// A key in another spelling is an unknown key and fills no required field.
//
// The default value is false. Keys then match case-insensitively, and reach
// promoted fields also through the embedded struct's name. If the names of two
// fields at the same embedding depth differ only in case, a key spelled exactly
// like one of them goes to that field. A struct's own field shadows promoted
// ones in any case.
func (d *Decoder) ExactNames(e bool) {
	d.cache.l.Lock()
	d.cache.exact = e
	d.cache.reset()
	d.cache.l.Unlock()
}

// MaxSize limits the index a key may name in a slice of structs. A higher index
// is refused. Indexes above 1000 are refused whatever the size set here, so a
// larger size, such as the default, has no effect of its own.
//
// Choose MaxSize carefully, as a slice grows to hold the index named. The key
// "items.1000.name" alone creates 1,001 elements, all but one of them zero.
func (d *Decoder) MaxSize(size int) {
	d.maxSize = size
}

// RegisterConverter registers a converter function for a custom type. It
// replaces any converter registered for the type before, including one
// registered with RegisterConverterE.
func (d *Decoder) RegisterConverter(value any, converterFunc Converter) {
	d.cache.registerConverter(value, converterFunc)
}

// RegisterConverterE registers a converter function for a custom type that
// reports why a value does not convert. A non-nil error fails the conversion
// and is kept as the Err of the returned ConversionError. RegisterConverterE
// replaces any converter registered for the type before, including one
// registered with RegisterConverter.
func (d *Decoder) RegisterConverterE(value any, converterFunc ConverterE) {
	d.cache.registerConverterE(value, converterFunc)
}

// Decode decodes a map[string][]string to a struct.
//
// The first parameter must be a pointer to a struct.
//
// The second parameter is a map, typically url.Values from an HTTP request.
// Keys are "paths" in dotted notation to the struct fields and nested structs.
//
// See the package documentation for a full explanation of the mechanics.
func (d *Decoder) Decode(dst any, src map[string][]string, files ...map[string][]*multipart.FileHeader) error {
	var multipartFiles map[string][]*multipart.FileHeader

	if len(files) > 0 {
		multipartFiles = files[0]
	}

	// Add files as empty string values to the decode view so path parsing
	// works uniformly. Work on a copy: the caller's src map must not be
	// mutated (and a caller-provided value under a file's key must not be
	// overwritten in it).
	if len(multipartFiles) > 0 {
		merged := make(map[string][]string, len(src)+len(multipartFiles))
		maps.Copy(merged, src)
		for path, fhs := range multipartFiles {
			merged[path] = valuesOfFileKey(fhs)
		}
		src = merged
	}

	info, meta, base, err := d.destination(dst)
	if info == nil {
		return err
	}
	if meta.allSettable && len(multipartFiles) == 0 {
		var p pairs // none, but for what the keys of src came to
		var errs MultiError
		if meta.custom {
			errs, _, err = d.decodeGuarded(meta, base, &p, src)
			if err != nil {
				return err
			}
		} else {
			errs = d.decodeDirectMap(meta, base, src, &p.tally)
		}
		if errs == nil && p.complete(meta, base) {
			return nil
		}
		return d.decodeSource(dst, info, base, nil, &p, nil, errs)
	}
	return d.decodeSource(dst, info, base, src, nil, multipartFiles, nil)
}

// DecodeValues decodes key/value pairs to a struct, as Decode decodes the map
// they make. values[i] is a value of the key keys[i], and a key given more than
// once has all of its values, in the order given. A caller that has the pairs
// one at a time, as from a parsed query string, does not have to build that
// map, and the decode does not have to iterate it.
//
// Several keys can name the same field, such as keys that differ only in case.
// DecodeValues decodes the keys in the order of their first pairs, so the key
// whose first pair comes last wins. With Decode, the key that the map yields
// last wins.
//
// Files are decoded in the same pass, as Decode decodes them. A map has no
// order, so the files' keys are decoded first, in sorted order. If several of
// them name one file field, the last in that order wins, and in a slice field
// it replaces the files of an earlier key. A file's key replaces the values a
// pair gives it, as in Decode.
//
// The first parameter must be a pointer to a struct, and keys and values must
// be the same length. The slices are only read, and only during the call.
func (d *Decoder) DecodeValues(dst any, keys, values []string, files ...map[string][]*multipart.FileHeader) error {
	if len(keys) != len(values) {
		return errValuesLength
	}
	if len(files) > 0 && len(files[0]) > 0 {
		// Declared here, so that a call without files does not zero them.
		var keyBuf, valueBuf [maxInlineFilePairs]string
		keys, values = withFileKeys(files[0], keys, values, keyBuf[:0], valueBuf[:0])
		return d.decodePairs(dst, keys, values, files[0])
	}
	return d.decodePairs(dst, keys, values, nil)
}

// decodePairs is DecodeValues for the pairs with the keys of the files among
// them, see withFileKeys.
func (d *Decoder) decodePairs(dst any, keys, values []string, files map[string][]*multipart.FileHeader) error {
	info, meta, base, err := d.destination(dst)
	if info == nil {
		return err
	}
	// Set up field by field where it lies. Go puts a literal for a variable
	// whose address is taken together elsewhere and copies it over, and the copy
	// reads back in wide loads the words just stored in narrow ones, which
	// stalls each load.
	var p pairs
	p.keys, p.values, p.files = keys, values, len(files)
	switch n := len(keys); {
	case n <= maxScanPairs:
		var slots [maxScanPairs]int32
		p.slots = slots[:n]
		return d.decodeResolved(dst, info, meta, base, &p, files)
	case n <= maxInlinePairs:
		var slots [maxInlinePairs]int32
		p.slots = slots[:n]
		return d.decodeResolved(dst, info, meta, base, &p, files)
	case n <= maxPooledPairs:
		pooled := acquireIndex()
		p.slots = pooled[:n]
		err := d.decodeResolved(dst, info, meta, base, &p, files)
		// What can panic is recovered from below, so it always gets here.
		indexPool.Put(pooled)
		return err
	default:
		p.slots = make([]int32, n)
		return d.decodeResolved(dst, info, meta, base, &p, files)
	}
}

// pairs is what decodeSource knows of the pairs DecodeValues was given.
type pairs struct {
	keys, values []string
	// slots holds what each key names, see cache.resolve.
	slots []int32
	// files is how many pairs, from the first, are the keys of multipart files.
	// Their values are those valuesOfFileKey gives; see withFileKeys.
	files int
	// done is how many pairs, from the first, are decoded, for decodeDirect to go on
	// from, and tally what they came to.
	done int
	tally
	// apart is set if the pairs of a key may not all be next to each other. Of
	// the slots, only the first resolved are filled in then.
	apart    bool
	resolved int
	// next links the pairs with the same key, see pairIndex, for gather to collect
	// the values of those that lie apart in buf.
	next []int32
	buf  []string
}

// decodeResolved decodes pairs into the struct at base, which dst points to and
// info, with its meta, describes. It finds what every key names before it
// decodes any, because only then is it known whether the pairs have to be
// grouped by key.
func (d *Decoder) decodeResolved(dst any, info *structInfo, meta *structMeta, base unsafe.Pointer, p *pairs, files map[string][]*multipart.FileHeader) error {
	if len(p.keys) == 0 { // as of a request without a query
		if meta.plain && p.complete(meta, base) {
			return nil
		}
		return d.decodeSource(dst, info, base, nil, p, files, nil)
	}
	p.resolved, p.apart = d.cache.resolve(meta, p.keys, p.slots)
	var errs MultiError
	if meta.plain && !p.apart && p.files == 0 && p.slots[0] > keyParsed {
		var all bool
		if meta.custom {
			var err error
			errs, all, err = d.decodeGuarded(meta, base, p, nil)
			if err != nil {
				return err
			}
		} else {
			errs, all = d.decodeDirect(meta, base, p, nil)
		}
		if all && errs == nil && p.complete(meta, base) {
			return nil
		}
	}
	return d.decodeSource(dst, info, base, nil, p, files, errs)
}

// decodeGuarded is decodeDirectMap for src if that is not nil, and decodeDirect
// otherwise, for a struct with custom set. err is what the code of a converter or
// an UnmarshalText panicked with.
func (d *Decoder) decodeGuarded(info *structMeta, base unsafe.Pointer, p *pairs, src map[string][]string) (errs MultiError, all bool, err error) {
	defer recoverError(&err)
	if src != nil {
		return d.decodeDirectMap(info, base, src, &p.tally), true, nil
	}
	errs, all = d.decodeDirect(info, base, p, nil)
	return errs, all, nil
}

// tally is what the keys of a call came to that decodeDirect or decodeDirectMap
// decoded, but for the errors. It stands in for all the state that decodeSource
// keeps.
type tally struct {
	// provided has bit g set if the required group g is provided.
	provided uint64
	// named has the bits of the fields with a default option that keys named, see
	// directPath.names. Those that a key left zero stay so.
	named uint64
	// used is what was allocated, as growTracker counts it.
	used int
}

// complete reports whether nothing is left to do once every key is decoded
// without an error. If so, it has set the defaults of the struct at base.
func (t *tally) complete(info *structMeta, base unsafe.Pointer) bool {
	return t.provided == info.allRequired &&
		(!info.needsDefaultsWalk || info.defaults.placed.set(base, nil, t.named))
}

// decodeDirect decodes pairs, from p.done on, for as long as each names a field
// whose path is settable, or none. Unless info has custom set, such pairs run no
// code but the decoder's own, and cannot panic. It returns errs with the errors it
// met added, and whether those were all the pairs. If not, decodeInOrder goes on
// from there.
func (d *Decoder) decodeDirect(info *structMeta, base unsafe.Pointer, p *pairs, errs MultiError) (_ MultiError, all bool) {
	paths, slots, values := info.direct, p.slots, p.values
	i, provided, named := p.done, p.provided, p.named
	for i < len(slots) {
		slot := slots[i]
		if slot < 0 {
			if slot <= keyParsed {
				break
			}
			if slot == keyUnknown && !d.ignoreUnknownKeys && (i == 0 || p.keys[i] != p.keys[i-1]) {
				errs = appendUnknown(errs, p.keys[i])
			}
			i++
			continue
		}
		next := i + 1
		for next < len(slots) && slots[next] == keyAgain {
			next++
		}
		path := &paths[slot]
		val := values[next-1] // a scalar takes the last value
		if val != "" && path.part.kind == uint8(reflect.String) {
			*(*string)(unsafe.Add(base, path.part.offset)) = val // as setScalar does, for most fields
			provided |= path.provides
		} else if path.part.setScalar(base, val) {
			provided |= path.provides
		} else {
			if !path.settable {
				break
			}
			err := d.setDirect(&path.part, base, p.keys[i], values[i:next:next], &p.used)
			errs = appendError(errs, p.keys[i], err)
			path.settle(&provided, values[i:next], d.zeroEmpty)
		}
		named |= path.names
		i = next
	}
	p.done, p.provided, p.named = i, provided, named
	return errs, i == len(slots)
}

// decodeDirectMap is decodeDirect for the map Decode was given, for a struct
// with allSettable set. It decodes every key.
func (d *Decoder) decodeDirectMap(info *structMeta, base unsafe.Pointer, src map[string][]string, t *tally) (errs MultiError) {
	lens := info.directIndex.lens
	for key, values := range src {
		slot := int32(-1)
		if lens&lenBit(len(key)) != 0 { // as in resolve
			slot = info.directIndex.lookup(info.direct, key)
		}
		if slot < 0 || info.exact && d.cache.refuses(info, key, slot) {
			if !d.ignoreUnknownKeys {
				errs = appendUnknown(errs, key)
			}
			continue
		}
		path := &info.direct[slot]
		if path.part.setScalar(base, lastOf(values)) {
			t.provided |= path.provides
		} else {
			var err error
			if path.settable {
				err = d.setDirect(&path.part, base, key, values, &t.used)
			} else {
				// The key of a struct, or of a pointer to one, which takes no value.
				grow := growTracker{used: t.used}
				err = d.decode(reflect.NewAt(info.typ, base).Elem(), key, path.parts(), values, nil, &grow, false)
				t.used = grow.used
			}
			errs = appendError(errs, key, err)
			path.settle(&t.provided, values, d.zeroEmpty)
		}
		t.named |= path.names
	}
	return errs
}

// settle settles in provided, which has a bit for each required group, those
// that a key of the path settles by its values.
func (p *directPath) settle(provided *uint64, values []string, zeroEmpty bool) {
	for _, h := range p.hits {
		h.settle(provided, 1<<(h.group&63), values, zeroEmpty)
	}
}

// setScalar sets the field that p leads to in the struct at base to val, if it is a
// scalar at a known offset, and val is not empty and one for it. It is written as the
// compiler inlines it.
func (p *pathPart) setScalar(base unsafe.Pointer, val string) bool {
	return val != "" && p.kind != uint8(reflect.Invalid) && setScalar(unsafe.Add(base, p.offset), reflect.Kind(p.kind), val)
}

// lastOf returns the last of values, which is what a scalar takes, or "" if there
// is none.
func lastOf(values []string) string {
	if n := len(values); n > 0 {
		return values[n-1]
	}
	return ""
}

// setDirect sets the field that part leads to in the struct at base to the
// values of key, as decode does, once part.setScalar did not set it to the last of
// them. The part has to be settable. used is what the call has allocated, as
// growTracker counts it.
func (d *Decoder) setDirect(part *pathPart, base unsafe.Pointer, key string, values []string, used *int) error {
	at, kind := unsafe.Add(base, part.offset), reflect.Kind(part.kind)
	if part.way >= wayCustom {
		if part.way == wayFar {
			far := part.hops[0].far
			base, err := far.reach(base, used)
			if err != nil {
				return err
			}
			if far.part.setScalar(base, lastOf(values)) {
				return nil
			}
			return d.setDirect(&far.part, base, key, values, used)
		}
		return d.setCustom(at, part, key, values, used)
	}
	if elems := reflect.Kind(part.elems); elems != reflect.Invalid {
		t := part.field.typ
		if part.pointee != uint8(reflect.Invalid) { // to the slice
			t = t.Elem()
			ptr := (*unsafe.Pointer)(at)
			if err := allocate(ptr, t, used); err != nil {
				return err
			}
			at = *ptr
		}
		return d.setSlice(at, t, elems, key, values, used)
	}
	if kind == reflect.Invalid {
		// A nil pointer gets a scalar to point to whatever the value is.
		kind = reflect.Kind(part.pointee)
		field := (*unsafe.Pointer)(at)
		if *field == nil {
			if err := charge(used, 1, builtinKindSize[kind]); err != nil {
				return err
			}
			*field = newScalar(kind)
		}
		at = *field
	}
	val := lastOf(values)
	switch {
	case val == "":
		if d.zeroEmpty {
			setZero(at, kind)
		}
	case part.kind != uint8(reflect.Invalid), !setScalar(at, kind, val): // the first has been tried
		return ConversionError{Key: key, Type: indirectType(part.field.typ), Index: -1}
	}
	return nil
}

// allocate makes ptr, if it is nil, point to a new value of type t, which counts in
// used.
func allocate(ptr *unsafe.Pointer, t reflect.Type, used *int) error {
	if *ptr != nil {
		return nil
	}
	return pointToNew(ptr, t, used)
}

// pointToNew is allocate for a nil pointer. Apart from it, allocate can be inlined.
func pointToNew(ptr *unsafe.Pointer, t reflect.Type, used *int) error {
	if err := charge(used, 1, t.Size()); err != nil {
		return err
	}
	*ptr = reflect.New(t).UnsafePointer()
	return nil
}

// setCustom is setDirect for a field that a converter or an UnmarshalText fills,
// which lies at at.
func (d *Decoder) setCustom(at unsafe.Pointer, part *pathPart, key string, values []string, used *int) error {
	t := part.field.typ
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
		ptr := (*unsafe.Pointer)(at)
		if err := allocate(ptr, t, used); err != nil {
			return err
		}
		at = *ptr
	}
	if part.way != wayText || !isZeroAt(at, t.Size()) {
		return d.decodeValue(part.field.valueAt(at), key, part, values, used)
	}
	// In place, as decodeValue does for a zero value.
	if err := part.field.unmarshalText(at, lastOf(values)); err != nil {
		part.field.valueAt(at).SetZero()
		return ConversionError{Key: key, Type: t, Index: -1, Err: err}
	}
	return nil
}

// valueAt returns the value at p, of the type that f.ptr points to.
func (f *fieldInfo) valueAt(p unsafe.Pointer) reflect.Value {
	return valueAt(f.ptr, p)
}

// zeroes is what isZeroAt compares with.
var zeroes [128]byte

// isZeroAt reports whether the size bytes at p are zero, as those of a zero value
// are. It reports false for more bytes than zeroes has.
func isZeroAt(p unsafe.Pointer, size uintptr) bool {
	return size <= uintptr(len(zeroes)) && unsafe.String((*byte)(p), size) == unsafe.String(&zeroes[0], size)
}

// destination returns the structInfo, with its metadata, and the address of the
// struct dst points to. The structInfo is nil if there is an error.
func (d *Decoder) destination(dst any) (*structInfo, *structMeta, unsafe.Pointer, error) {
	// An interface that holds a pointer is the pointer's type and the pointer, or
	// getRoot has left out the type.
	word := (*[2]unsafe.Pointer)(unsafe.Pointer(&dst))
	if d != nil && d.cache != nil {
		if r := d.cache.types.find(uintptr(word[0])); r != nil && r.meta != nil && word[1] != nil {
			return r.info, r.meta, word[1], nil
		}
	}
	return d.newDestination(dst)
}

// newDestination is destination for a type that is not in cache.types. It
// builds the metadata if need be. A Decoder that NewDecoder did not make has no
// cache, which becomes an error here.
func (d *Decoder) newDestination(dst any) (info *structInfo, meta *structMeta, base unsafe.Pointer, err error) {
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return nil, nil, nil, errNotPointerToStruct
	}
	defer recoverError(&err)
	info = d.cache.getRoot(v.Type())
	return info, info.structMeta, v.UnsafePointer(), nil
}

// recoverError, when deferred, catches a panic from the decoder and stores it in
// err as an error. This is needed because the decoder calls reflect and reflect
// panics, as the code of a converter or a TextUnmarshaler can.
func recoverError(err *error) {
	if r := recover(); r != nil {
		if e, ok := r.(error); ok {
			*err = e
		} else {
			*err = fmt.Errorf("schema: panic while decoding: %v", r)
		}
	}
}

// maxPooledPairs is the most pairs DecodeValues resolves, or groups, in an array
// of indexPool. For more it allocates one.
const maxPooledPairs = 256

// indexPool holds arrays that index up to maxPooledPairs pairs. Calls with more
// than maxInlinePairs pairs use them, and would otherwise allocate one each.
var indexPool = sync.Pool{New: func() any { return new([3 * maxPooledPairs]int32) }}

// acquireIndex returns an array of indexPool.
func acquireIndex() *[3 * maxPooledPairs]int32 {
	a, _ := indexPool.Get().(*[3 * maxPooledPairs]int32)
	return a
}

// maxPooledValues is the most values of a key that gather collects in an array of
// valuesPool. For more it allocates one.
const maxPooledValues = 64

// valuesPool holds arrays for the values of keys whose pairs lie apart, in calls with more
// than maxInlinePairs pairs. They hold nothing, as it would keep the texts of a request.
var valuesPool = sync.Pool{New: func() any { return new([maxPooledValues]string) }}

// maxInlineFilePairs is how many pairs, files' keys included, DecodeValues lays
// out for files in arrays on its own stack. More go in slices allocated for the
// call.
const maxInlineFilePairs = 16

// withFileKeys returns the pairs that DecodeValues decodes when it is given
// files, appended to keyBuf and valueBuf. The files' keys come first, sorted,
// and then the pairs whose key no file has.
func withFileKeys(files map[string][]*multipart.FileHeader, keys, values, keyBuf, valueBuf []string) ([]string, []string) {
	if n := len(files) + len(keys); n > cap(keyBuf) {
		keyBuf, valueBuf = make([]string, 0, n), make([]string, 0, n)
	}
	allKeys := slices.AppendSeq(keyBuf, maps.Keys(files))
	slices.Sort(allKeys)
	allValues := append(valueBuf, make([]string, len(allKeys))...)
	for i, key := range keys {
		if _, ok := files[key]; !ok {
			allKeys, allValues = append(allKeys, key), append(allValues, values[i])
		}
	}
	return allKeys, allValues
}

// decodeSource decodes the map Decode was given, or the pairs DecodeValues was
// given if p is not nil, with the files, into the struct at base, which dst points
// to and info describes. errs holds the errors of the pairs decoded already.
func (d *Decoder) decodeSource(dst any, info *structInfo, base unsafe.Pointer, m map[string][]string, p *pairs, files map[string][]*multipart.FileHeader, errs MultiError) (err error) {
	defer recoverError(&err)

	c := decodeCall{dst: dst, base: base, info: info}
	if len(info.requiredGroups) > requiredBitWords*64 {
		c.provided.more = make([]uint64, (len(info.requiredGroups)+63)>>6)
	}
	// Kept beside c and not in it: what c points to escapes, as the compiler
	// sees it, and the fields recorded are to stay on the stack.
	var grow growTracker
	if info.needsDefaultsWalk {
		// Declared here so a struct with no defaults never pays to zero it.
		var provided providedFields
		grow.provided = &provided
	}
	switch {
	case p == nil:
		errs = d.decodeMap(&c, &grow, m, files)
	case p.apart:
		errs = d.decodeGrouped(&c, &grow, p, files)
	default:
		c.provided.inline[0], c.named, grow.used = p.provided, p.named, p.used
		errs = d.decodeInOrder(&c, &grow, p, files, errs)
	}
	if info.needsDefaultsWalk {
		grow.provided.settle()
		if !info.defaults.placed.set(c.base, grow.provided, c.named) {
			errs = d.walkDefaults(&c, &grow, errs)
		}
	}
	if !c.provided.full(info.structMeta) {
		errs = c.provided.missing(info.structMeta, c.v(), errs)
	}
	if c.elems != nil {
		errs = c.elems.missing(d.cache, info, c.v(), errs, &grow)
		c.elems.release()
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// walkDefaults runs the setDefaults walk of the destination, and returns errs
// with the errors it met added.
func (d *Decoder) walkDefaults(c *decodeCall, grow *growTracker, errs MultiError) MultiError {
	// The walk starts in the destination, which a pointer can lead back to. It
	// counts on from what the keys allocated, in a tracker of its own (see
	// defaultsWalk).
	w := defaultsWalk{root: c.info, n: 1, grow: growTracker{used: grow.used}}
	w.walked[0] = structAt(c.base, c.info.typ)
	if w.byOffset(d.cache, &c.info.defaults) {
		errs = mergeErrors(errs, d.walkPlaced(c.info, c.base, c.named, &w, grow.provided))
	} else {
		c.info.record(c.base, c.named, grow.provided)
		errs = mergeErrors(errs, d.setDefaults(c.info, c.v(), &w, grow.provided))
	}
	// What the walk allocated counts toward what the errors of elements may take.
	grow.used = w.grow.used
	return errs
}

// decodeCall is the state that decodeSource carries from key to key.
type decodeCall struct {
	dst  any            // the destination, a pointer to a struct
	base unsafe.Pointer // the address of that
	info *structInfo
	// provided holds the required groups the keys provided.
	provided requiredSet
	// named is tally.named. The other fields with a default option that keys
	// named are in growTracker.provided.
	named uint64
	// elems is the required state of the slice elements that keys name, see
	// markElements.
	elems *elementChecks
	// entries is the map that a key set an entry of, see mapEntries.
	entries mapEntries
	// marked is the last key of a pair for which markElements settled the elements on the
	// way through several lists. No later pair takes back what it provided there, as only a
	// key without a value could.
	marked string
}

// v returns the struct that c.dst points to. Most keys are decoded without it.
func (c *decodeCall) v() reflect.Value { return reflect.ValueOf(c.dst).Elem() }

// decodeMap decodes the keys of m, which has the keys of files too. It returns the
// errors it met.
func (d *Decoder) decodeMap(c *decodeCall, grow *growTracker, m map[string][]string, files map[string][]*multipart.FileHeader) (errs MultiError) {
	info := c.info.structMeta
	x := &info.directIndex
	for key, values := range m {
		slot := int32(-1)
		if x.lens&lenBit(len(key)) != 0 { // as in resolve
			slot = x.lookup(info.direct, key)
		}
		if slot < 0 {
			if !info.leadsOn(key) {
				slot = keyUnknown
			} else if e := &c.entries; e.has(key) {
				errs = appendError(errs, key, d.setEntry(e.part, e.base, key, len(e.name), values, grow))
				continue
			} else if l, index, at, path := c.info.findList(key); l != nil {
				if path == nil {
					if !l.elem.leadsOn(key[at:]) && l.depth <= maxPathDepth {
						errs = d.unresolved(key, errInvalidPath, errs)
						continue
					}
				} else if path.settable && l.plain && index <= d.maxSize {
					elem := l.element(c.base, index)
					if elem == nil {
						elem = l.extend(c.base, index, grow)
					}
					if elem != nil {
						if !path.part.setScalar(elem, lastOf(values)) {
							errs = appendError(errs, key, d.setDirect(&path.part, elem, key, values, &grow.used))
						}
						continue
					}
				}
				_, errs = d.decodeThrough(c, grow, nil, 0, l, index, at, path, key, values, files, errs)
				continue
			} else {
				slot = info.missedAhead(key)
			}
		} else if info.exact && d.cache.refuses(info, key, slot) {
			slot = keyUnknown
		}
		switch {
		case slot == keyUnknown && d.ignoreUnknownKeys:
		case slot == keyParsed:
			errs = d.decodeParsed(c, grow, nil, 0, key, values, files[key], errs)
		default:
			errs = d.decodeKey(c, grow, slot, key, values, files[key], errs)
		}
	}
	return errs
}

// decodeInOrder decodes pairs from p.done on, each key with all its values where the
// first of its pairs is. It returns errs with the errors it met added.
func (d *Decoder) decodeInOrder(c *decodeCall, grow *growTracker, p *pairs, files map[string][]*multipart.FileHeader, errs MultiError) MultiError {
	info, slots := c.info.structMeta, p.slots
	for i := p.done; i < len(slots); {
		slot := slots[i]
		if slot == keyTaken || slot == keyUnknown && d.ignoreUnknownKeys {
			i++
			continue
		}
		if slot >= 0 && i >= p.files && info.plain && info.direct[slot].settable && !grow.provided.pending() {
			// As if there had been no other keys before.
			p.done, p.tally = i, tally{provided: c.provided.inline[0], named: c.named, used: grow.used}
			errs, _ = d.decodeDirect(info, c.base, p, errs)
			c.provided.inline[0], c.named, grow.used = p.provided, p.named, p.used
			i = p.done
			continue
		}
		if (slot == keyParsed || slot == keyApart) && i >= p.files {
			i, errs = d.decodeNested(c, grow, p, i, errs)
			continue
		}
		key := p.keys[i]
		values, next := p.values[i:i+1:i+1], i+1
		if !p.oneValue(i) {
			values, next = p.valuesAt(i)
		}
		if slot <= keyApart {
			slot = apartSlot(slot)
		}
		var fhs []*multipart.FileHeader
		isFile := i < p.files
		i = next
		if isFile {
			fhs = files[key]
			values = valuesOfFileKey(fhs)
			if slot == keyParsed {
				if l, index, at, path := c.info.findList(key); l != nil {
					_, errs = d.decodeThrough(c, grow, nil, 0, l, index, at, path, key, values, files, errs)
					continue
				}
			}
		}
		if errs = d.decodeKey(c, grow, slot, key, values, fhs, errs); isFile {
			c.entries.part = nil // as decodeNested takes any map there for that of its key
		}
	}
	return errs
}

// decodeNested decodes the pairs from the i-th on whose keys go on below a field, as
// those that go through a list do. It returns the place of the first other pair, and
// errs with the errors it met added.
func (d *Decoder) decodeNested(c *decodeCall, grow *growTracker, p *pairs, i int, errs MultiError) (int, MultiError) {
	slots := p.slots
	var l *listPath
	var index, at int // at is 0 for a key that findList has yet to look at
	var path *directPath
	for i < len(slots) && (slots[i] == keyParsed || slots[i] == keyApart) {
		first, key := i, p.keys[i]
		if at == 0 {
			l, index, at, path = c.info.findList(key)
		}
		if path != nil && (l.plain || l.checked) {
			if i, index, at, path = d.setRows(c, grow, p, l, index, at, path, i); i > first {
				continue
			}
		}
		values, next := p.values[i:i+1:i+1], i+1
		if !p.oneValue(i) {
			values, next = p.valuesAt(i)
		}
		i = next
		if l != nil { // as in decodeMap
			if path == nil {
				if !l.elem.leadsOn(key[at:]) && l.depth <= maxPathDepth {
					errs, at = d.unresolved(key, errInvalidPath, errs), 0
					continue
				}
			} else if path.settable {
				if elem, provided := d.rowOf(c, l, index, grow); elem != nil {
					if at = 0; !path.part.setScalar(elem, lastOf(values)) {
						errs = d.setOther(path, elem, provided, key, values, grow, errs)
					} else if provided != nil {
						*provided |= path.provides
					}
					continue
				}
			}
			var in element
			if in, errs = d.decodeThrough(c, grow, p, next, l, index, at, path, key, values, nil, errs); in.field > 0 {
				i, errs = d.decodeElement(c, in, key[:in.field], grow, p, i, errs)
			}
		} else {
			errs = d.decodeParsed(c, grow, p, next, key, values, nil, errs)
		}
		if at = 0; c.entries.part != nil {
			i, errs = d.decodeEntries(c, grow, p, first, i, errs)
		}
	}
	return i, errs
}

// setRows sets the fields that the pairs from the i-th on name in elements of l, a plain or
// checked list, for as long as each is a scalar that takes the one value of its key, and the
// element is there or has room. So it is for most keys of a table, and with no more to do
// than that, this takes less for each than decodeNested. index, at and path are what
// findList returns for the i-th key. setRows returns the place of the first pair that it
// leaves, and the like for that, with 0 for at if its key goes through another list.
func (d *Decoder) setRows(c *decodeCall, grow *growTracker, p *pairs, l *listPath, index, at int, path *directPath, i int) (int, int, int, *directPath) {
	row := -1 // the index of the element at elem
	var elem unsafe.Pointer
	var provided *uint64 // as in element
	for {
		if path == nil {
			if !d.ignoreUnknownKeys || l.elem.leadsOn(p.keys[i][at:]) || !p.oneValue(i) {
				break
			} // else it is a column that the struct leaves out
		} else {
			if index != row {
				if elem, provided = d.rowOf(c, l, index, grow); elem == nil {
					break
				}
				row = index
			}
			if !p.oneValue(i) || !path.part.setScalar(elem, p.values[i]) {
				break
			}
			if provided != nil {
				*provided |= path.provides
			}
		}
		if i++; i == len(p.slots) {
			break
		}
		key := p.keys[i]
		if p.slots[i] != keyParsed && p.slots[i] != keyApart || len(key) < swar.WordLen || swar.Load8(key, 0)&l.mask != l.start {
			return i, 0, 0, nil
		}
		if index, at, path = l.find(key); at == 0 {
			break
		}
	}
	return i, index, at, path
}

// rowOf returns the address of the element with the index of l, and what holds its required
// checks, as in element, if l is plain or checked and the element is there or has room. Or
// else it returns nil.
func (d *Decoder) rowOf(c *decodeCall, l *listPath, index int, grow *growTracker) (elem unsafe.Pointer, provided *uint64) {
	if !l.plain && !l.checked || index > d.maxSize {
		return nil, nil
	}
	if l.checked {
		if provided = c.elems.addRow(l, index, grow); provided == nil {
			return nil, nil
		}
	}
	if elem = l.element(c.base, index); elem == nil {
		elem = l.extend(c.base, index, grow)
	}
	return elem, provided
}

// decodeElement decodes the pairs from the i-th on for as long as they name fields of
// in, the element that the key before them led to, as most keys of a form do. name is
// what those keys start with. It returns the place of the first other pair, and errs
// with the errors it met added.
func (d *Decoder) decodeElement(c *decodeCall, in element, name string, grow *growTracker, p *pairs, i int, errs MultiError) (int, MultiError) {
	elem, info, provided := in.at, in.info.structMeta, in.provided
	for i < len(p.slots) && (p.slots[i] == keyParsed || p.slots[i] == keyApart) {
		key := p.keys[i]
		if len(key) <= len(name) || key[len(name)-2] != name[len(name)-2] || key[:len(name)] != name {
			break
		}
		path := info.pathOf(key[len(name):])
		if path == nil {
			entries, start := d.cache.entriesOf(info, key[len(name):])
			if entries == nil && info.missed(key[len(name):]) != keyUnknown {
				break
			}
			values, next := p.valuesAt(i)
			if entries == nil {
				i, errs = next, d.unresolved(key, errInvalidPath, errs)
				continue
			}
			errs = appendError(errs, key, d.enterMap(c, p, next, entries, elem, key, len(name)+start, values, grow))
			i, errs = d.decodeEntries(c, grow, p, i, next, errs)
			continue
		}
		if !path.settable || info.exact && d.cache.refusesPath(info, key[len(name):], path) {
			break
		}
		values, next := p.values[i:i+1:i+1], i+1
		if !p.oneValue(i) {
			values, next = p.valuesAt(i)
		}
		i = next
		if !path.part.setScalar(elem, lastOf(values)) {
			errs = d.setOther(path, elem, provided, key, values, grow, errs)
			if path.part.runsCode() {
				break // that can have replaced the element
			}
		} else if provided != nil {
			*provided |= path.provides
		}
	}
	return i, errs
}

// setOther sets the field of the element at elem that path leads to to the values of
// key, if setScalar did not. provided is as in element.
func (d *Decoder) setOther(path *directPath, elem unsafe.Pointer, provided *uint64, key string, values []string, grow *growTracker, errs MultiError) MultiError {
	if provided != nil {
		path.settle(provided, values, d.zeroEmpty)
	}
	return appendError(errs, key, d.setDirect(&path.part, elem, key, values, &grow.used))
}

// decodeGrouped is decodeInOrder for pairs of which some with the same key may lie
// apart.
func (d *Decoder) decodeGrouped(c *decodeCall, grow *growTracker, p *pairs, files map[string][]*multipart.FileHeader) MultiError {
	var x pairIndex // set up field by field, see decodePairs
	x.keys = p.keys
	grouped := *p // storing the arrays through p would move them to the heap
	n := len(p.keys)
	if n <= maxScanPairs {
		var next [maxScanPairs]int32
		var buf [maxScanPairs]string
		x.next, grouped.buf = next[:n], buf[:n]
	} else if n <= maxInlinePairs {
		var table [2 * maxInlinePairs]int32
		var next [maxInlinePairs]int32
		var buf [maxInlinePairs]string
		x.table, x.next, grouped.buf = table[:indexSize(n)], next[:n], buf[:n]
	} else {
		// One array holds both, a pooled one for up to maxPooledPairs:
		// the request chooses how many pairs there are.
		size := indexSize(n)
		var index []int32
		if n <= maxPooledPairs {
			pooled := acquireIndex()
			defer indexPool.Put(pooled)
			index = pooled[:size+n]
			clear(index)
		} else {
			index = make([]int32, size+n)
		}
		x.table, x.next = index[:size:size], index[size:]
	}
	x.index(d.cache, c.info.structMeta, p.slots, p.resolved)
	grouped.next = x.next
	if n <= maxInlinePairs {
		return d.decodeInOrder(c, grow, &grouped, files, nil)
	}
	buf, _ := valuesPool.Get().(*[maxPooledValues]string)
	grouped.buf = buf[:]
	errs := d.decodeInOrder(c, grow, &grouped, files, nil)
	clear(buf[:min(n, len(buf))]) // no key has more values than there are pairs
	valuesPool.Put(buf)
	return errs
}

// decodeKey decodes the values, or the files, of one key, which resolved to
// slot (see cache.find). It returns errs with any error it met added. The
// required groups that the key settles it settles in c.
func (d *Decoder) decodeKey(c *decodeCall, grow *growTracker, slot int32, key string, values []string, files []*multipart.FileHeader, errs MultiError) MultiError {
	switch slot {
	case keyUnknown:
		return d.unresolved(key, errInvalidPath, errs)
	case keyParsed:
		return d.decodeParsed(c, grow, nil, 0, key, values, files, errs)
	}
	p := &c.info.direct[slot]
	for _, h := range p.hits {
		h.settle(c.provided.word(h.group), 1<<(h.group&63), values, d.zeroEmpty)
	}
	if p.settable {
		if p.defaulted {
			// The field named before this one counts as it is now, as in decode: a later
			// key can still zero it from below, which leaves it to its default.
			grow.provided.settle()
		}
		c.named |= p.names
		if p.part.setScalar(c.base, lastOf(values)) {
			return errs
		}
		return appendError(errs, key, d.setDirect(&p.part, c.base, key, values, &grow.used))
	}
	return appendError(errs, key, d.decode(c.v(), key, p.parts(), values, files, grow, false))
}

// unresolved adds to errs what a key reports that did not resolve because of err.
//
// A key that names no field is by far the most common failure, and
// parsePathInfo returns its sentinels unwrapped; the others are limits.
func (d *Decoder) unresolved(key string, err error, errs MultiError) MultiError {
	if err == errInvalidPath { //nolint:errorlint // see above
		if d.ignoreUnknownKeys {
			return errs
		}
		return appendUnknown(errs, key)
	}
	return appendError(errs, key, err)
}

// decodeParsed is decodeKey for a key that parsePathInfo has to parse. If it is
// the key of a pair of p, next is the place of the pair after it.
func (d *Decoder) decodeParsed(c *decodeCall, grow *growTracker, p *pairs, next int, key string, values []string, files []*multipart.FileHeader, errs MultiError) MultiError {
	parts, err := d.cache.partsOf(key, c.info, 0)
	if err != nil {
		return d.unresolved(key, err, errs)
	}
	last := &parts[len(parts)-1]
	if parts[0].required {
		c.provided.settle(c.info.structMeta, &parts[0], len(parts) == 1, values, d.zeroEmpty)
	}
	// Only a path through an index, which names an element, has more than one part.
	if len(parts) == 1 {
		switch {
		case last.namesEntry():
			err = d.enterMap(c, p, next, last, c.base, key, last.entryStart(key), values, grow)
		case !last.settable() || last.field.def != nil && grow.provided != nil: // decode records that a key names it
			err = d.decode(c.v(), key, parts, values, files, grow, false)
		case !last.setScalar(c.base, lastOf(values)):
			err = d.setDirect(last, c.base, key, values, &grow.used)
		}
		return appendError(errs, key, err)
	}
	var buf [2 * maxKnownSteps]step
	steps, placed := buf[:0], true
	for i := range parts[:len(parts)-1] {
		part := &parts[i]
		steps = append(steps, step{part: part, index: part.index, at: int(part.keyStart)})
		placed = placed && part.stride != 0 && part.index <= d.maxSize
	}
	if parts[0].checks != 0 {
		elem, err := d.markElements(c, grow, key, steps, values)
		if err != nil {
			return appendError(errs, key, err)
		}
		if elem >= 0 {
			c.elems.settle(elem, last, true, values, d.zeroEmpty)
		}
	}
	if !placed { // a list that enter does not get to, or an index that decode refuses
		return appendError(errs, key, d.decode(c.v(), key, parts, values, files, grow, false))
	}
	elem, err := d.enter(c.base, steps, 0, key, p, next, grow)
	switch {
	case err != nil || last.setScalar(elem, lastOf(values)):
	case last.settable():
		err = d.setDirect(last, elem, key, values, &grow.used)
	case last.namesEntry():
		err = d.enterMap(c, p, next, last, elem, key, last.entryStart(key), values, grow)
	default:
		v := reflect.NewAt(steps[len(steps)-1].part.field.elemStruct, elem).Elem()
		err = d.decode(v, key, unsafe.Slice(last, 1), values, files, grow, true)
	}
	return appendError(errs, key, err)
}

// maxKnownSteps is how many lists a key can go through for decodeThrough to decode it.
const maxKnownSteps = 4

// decodeThrough decodes the values of key, which goes through l, a list that the
// destination keeps. index is the one in key, and path the direct path of what
// follows it, from at on, in the struct of the elements, or nil if that has none. p and
// next are those of decodeParsed, which decodes the keys that not all is known of. It
// returns errs with any error it met added, and the element that key led to if the next
// key is decoded for less from there.
func (d *Decoder) decodeThrough(c *decodeCall, grow *growTracker, p *pairs, next int, l *listPath, index, at int, path *directPath, key string, values []string, files map[string][]*multipart.FileHeader, errs MultiError) (in element, _ MultiError) {
	if l.checked && path != nil && path.settable && index <= d.maxSize {
		if elem := l.element(c.base, index); elem != nil {
			if provided := c.elems.ofRow(l, index); provided != nil {
				if !path.part.setScalar(elem, lastOf(values)) {
					return in, d.setOther(path, elem, provided, key, values, grow, errs)
				}
				*provided |= path.provides
				return in, errs
			}
		}
	}
	known := index <= d.maxSize && l.depth <= maxPathDepth
	// base is what the first entered steps lead to: elements that are there, in plain lists.
	base, entered := c.base, 0
	if known && l.plain {
		if elem := l.element(base, index); elem != nil {
			base, entered = elem, 1
		}
	}
	var buf [maxKnownSteps]step
	buf[0] = step{part: &l.part, index: index, at: len(l.name)}
	steps, depth := buf[:1], len(l.part.hops)
	var last *pathPart
	for known && path == nil {
		rest := key[at:]
		sub, index, start, found := l.elem.findList(rest)
		if sub == nil {
			if entered == len(steps) {
				if entries, start := d.cache.entriesOf(l.elem.structMeta, rest); entries != nil {
					return in, appendError(errs, key, d.enterMap(c, p, next, entries, base, key, at+start, values, grow))
				}
			}
			if l.elem.missed(rest) == keyUnknown {
				return in, d.unresolved(key, errInvalidPath, errs)
			}
			parts, err := d.cache.partsOf(rest, l.elem, depth)
			if err != nil {
				return in, d.unresolved(key, err, errs)
			}
			for i := range parts[:len(parts)-1] {
				part := &parts[i]
				depth += len(part.hops)
				if known = known && part.stride != 0 && part.index <= d.maxSize && len(steps) < maxKnownSteps; known {
					steps = append(steps, step{part: part, index: part.index, at: at + int(part.keyStart)})
				}
			}
			last = &parts[len(parts)-1]
			known = known && depth+len(last.hops) <= maxPathDepth
			break
		}
		if known = index <= d.maxSize && depth+sub.depth <= maxPathDepth && len(steps) < maxKnownSteps; known {
			if entered == len(steps) && sub.plain {
				if elem := sub.element(base, index); elem != nil {
					base, entered = elem, entered+1
				}
			}
			steps = append(steps, step{part: &sub.part, index: index, at: at + len(sub.name)})
			l, depth, at, path = sub, depth+len(sub.part.hops), at+start, found
		}
	}
	if !known {
		return in, d.decodeParsed(c, grow, p, next, key, values, files[key], errs)
	}
	if path != nil {
		if l.elem.exact && d.cache.refusesPath(l.elem.structMeta, key[at:], path) {
			return in, d.unresolved(key, errInvalidPath, errs)
		}
		last = &path.part
	}
	if entered < len(steps) {
		first := steps[0].part
		if first.required {
			c.provided.settle(c.info.structMeta, first, false, values, d.zeroEmpty)
		}
		var provided *uint64
		// The next key can go on from what this one finds, if a row of a plain list is not
		// found as easily.
		again := p != nil && path != nil && (!l.plain || len(steps) > 1) && !last.runsCode()
		if first.checks != 0 {
			state, err := d.markElements(c, grow, key, steps, values)
			if err != nil {
				return in, appendError(errs, key, err)
			}
			if p != nil && len(steps) > 1 {
				c.marked = key
			}
			if state >= 0 {
				if path != nil {
					provided = c.elems.provided(state, l.elem.structMeta)
				}
				if provided != nil {
					path.settle(provided, values, d.zeroEmpty)
				} else {
					c.elems.settle(state, last, true, values, d.zeroEmpty)
					again = false
				}
			}
		}
		var err error
		if base, err = d.enter(base, steps, entered, key, p, next, grow); err != nil {
			return in, appendError(errs, key, err)
		}
		if again {
			in = element{at: base, info: l.elem, field: at, provided: provided}
		}
	}
	if last.setScalar(base, lastOf(values)) {
		return in, errs
	}
	if last.settable() {
		return in, appendError(errs, key, d.setDirect(last, base, key, values, &grow.used))
	}
	if last.namesEntry() {
		return in, appendError(errs, key, d.enterMap(c, p, next, last, base, key, at+last.entryStart(key[at:]), values, grow))
	}
	if last.field.mapValue != nil {
		part := *last                                         // for decode, which is given the whole key
		part.keyStart = int32(at + part.entryStart(key[at:])) //nolint:gosec // G115 - no key is that long
		last = &part
	}
	v := reflect.NewAt(steps[len(steps)-1].part.field.elemStruct, base).Elem()
	return in, appendError(errs, key, d.decode(v, key, unsafe.Slice(last, 1), values, files[key], grow, true))
}

// enter returns the address of the element that steps, the steps of key, lead to. The
// first entered of them lead to the struct at base, which is the destination if there are
// none. It makes the elements that are not there. p and next are those of decodeParsed.
func (d *Decoder) enter(base unsafe.Pointer, steps []step, entered int, key string, p *pairs, next int, grow *growTracker) (elem unsafe.Pointer, err error) {
	for i := entered; i < len(steps); i++ {
		part, index := steps[i].part, steps[i].index
		f, list, way := part.field, unsafe.Add(base, part.offset), part.way
		if way == wayFar {
			if list, way, err = part.follow(base, &grow.used); err != nil {
				return nil, err
			}
		}
		// The slice as one of bytes. Its length and capacity still count elements.
		elems := (*[]byte)(list)
		array := unsafe.Pointer(unsafe.SliceData(*elems))
		if index >= len(*elems) {
			have := 0
			if grow.owns(array) {
				have = cap(*elems)
			}
			if index < have {
				*elems = (*elems)[:index+1] // into the room this call made, as lengthen does
			} else {
				room := d.roomFor(p, next, key[:steps[i].at], part, index, have, i == 0, i == len(steps)-1, grow)
				if err := d.lengthen(f.valueAt(list), f, index+1, room, grow); err != nil {
					return nil, err
				}
				array = unsafe.Pointer(unsafe.SliceData(*elems))
			}
		}
		base = unsafe.Add(array, uintptr(index)*uintptr(part.stride))
		switch way {
		case wayDefaults:
			if !grow.defaulted.took(array, index) {
				if err := d.defaultElement(f.valueAt(list), index, f, grow); err != nil {
					return nil, err
				}
			}
		case wayPointer:
			elem := (*unsafe.Pointer)(base)
			if *elem == nil {
				if err := d.allocElement(elem, list, index, f, grow); err != nil {
					return nil, err
				}
			}
			base = *elem
		}
	}
	return base, nil
}

// oneValue reports whether the key whose first pair is i has no other pair, and the
// next pair is the first of another key. Mostly that is so, and valuesAt, which would
// return values[i:i+1:i+1] and i+1, need not be called.
func (p *pairs) oneValue(i int) bool {
	slots, next := p.slots, i+1
	return slots[i] > keyApart && (next == len(slots) || slots[next] != keyAgain && slots[next] != keyTaken)
}

// valuesAt returns the values of the key whose first pair is i, and the place of the
// next first pair of a key.
func (p *pairs) valuesAt(i int) (values []string, next int) {
	slots := p.slots
	for next = i + 1; next < len(slots) && slots[next] == keyAgain; next++ {
	}
	values = p.values[i:next:next]
	for ; next < len(slots) && slots[next] == keyTaken; next++ {
	}
	if slots[i] <= keyApart {
		values = p.gather(i)
	}
	return values, next
}

// elementIndex returns the index in a key that names an element of slice, which is how
// the keys of its elements start, or a field below one, and where the name of the field
// starts. If there is none, that is the end of the key, or the dot that ends it. The index
// is -1 for any other key, and for an index that is not written in plain digits or that the
// parser refuses.
func elementIndex(key, slice string) (index, field int) {
	start := len(slice)
	if len(key) <= start || key[0] != slice[0] || key[:start] != slice {
		return -1, 0
	}
	i := start
	for ; i < len(key) && key[i]-'0' <= 9; i++ {
		if index = 10*index + int(key[i]-'0'); index > maxParserIndex || i > start && key[start] == '0' {
			return -1, 0
		}
	}
	switch {
	case i == start || i < len(key) && key[i] != '.':
		return -1, 0
	case i+1 < len(key):
		i++
	}
	return index, i
}

// roomFor returns the capacity for the slice that part leads to, to grow to because a
// key names the element with the index, past its end. slice is what the keys of all its
// elements start with, and next the place of the pair after that of the key. have is
// how many elements the slice has room for in an array that this call made. outer
// tells whether it is the first slice that the key goes through, and inner whether it
// is the last.
//
// The pairs to come can tell how long the slice gets. Room for just that saves
// the arrays between, and what growing from one index to the next leaves unused.
// The keys before the last index draw on the budget too, so more than the slice
// would grow to by itself is only given if it is a small part of what is left.
func (d *Decoder) roomFor(p *pairs, next int, slice string, part *pathPart, index, have int, outer, inner bool, grow *growTracker) int {
	ofRoot := outer && part.soleIndex >= 0 // the slice is a field of the destination itself
	if p != nil && next == len(p.keys) && part.way != wayFar {
		return index + 1
	}
	c := d.growCap(index+1, ofRoot || have > 0)
	if p == nil || part.way == wayFar || !grow.takes(index+1-have, part.stride) {
		return c // a list behind a pointer grows as it does in Decode
	}
	at, last, field := 0, -1, "" // at is the place of the last pair of slice, if last is from that
	switch {
	case ofRoot:
		if have == 0 {
			at, last, field = p.lastElement(slice, next)
			if last == 0 && index == 0 {
				return 1 // a list of one element, or in an order that is rare
			}
		}
		if last <= index && index > 0 {
			// The list is in another order, or other pairs lie between.
			at = 0
			last, field = grow.highestElement(p, slice, index, next, d.maxSize)
			if bit := uint64(1) << (part.soleIndex & 63); last >= index && last < c && grow.fitted&bit == 0 {
				grow.fitted |= bit
				return last + 1
			}
		}
	case inner && have == 0 && grow.looked <= len(p.keys):
		last, field = grow.highestOfRun(p, slice, index, next, d.maxSize)
	}
	for back := at - maxUnknownColumns; ; {
		switch {
		case last <= index:
			return c
		case last < c:
			return last + 1
		case last > d.maxSize || !grow.takes(8*(last+1-have), part.stride):
			return c
		case d.addsElement(part, field):
			return last + 1
		}
		// The last columns of a table can be ones that the elements have no field for.
		if at--; at < next || at < back {
			return c
		}
		start := 0
		if last, start = elementIndex(p.keys[at], slice); last >= 0 {
			field = p.keys[at][start:]
		}
	}
}

// maxUnknownColumns is how many pairs at the end of a list roomFor passes over
// because they name no field.
const maxUnknownColumns = 4

// lastElement returns the place of the last pair of slice, the index of the element
// that it names, and the rest of its key, if the pairs of slice follow one another
// from the one before next on. A form sends a list in order, mostly, so that is the
// last index of the list. It is -1 if the key names no field of an element.
func (p *pairs) lastElement(slice string, next int) (at, index int, field string) {
	// The pair at lo is one of slice, and none from hi on is.
	lo, hi := next-1, len(p.keys)-1
	if index, start := elementIndex(p.keys[hi], slice); index >= 0 {
		return hi, index, p.keys[hi][start:]
	} else if strings.HasPrefix(p.keys[hi], slice) {
		return hi, -1, ""
	}
	for at := (lo + hi) / 2; at > lo; at = (lo + hi) / 2 {
		if strings.HasPrefix(p.keys[at], slice) {
			lo = at
		} else {
			hi = at
		}
	}
	index, start := elementIndex(p.keys[lo], slice)
	return lo, index, p.keys[lo][start:]
}

// highestElement returns the highest index, up to maxSize, that the pairs name in
// slice, a slice of the destination, and the rest of the first key that does. index
// is that of the pair before next. It reads the pairs only once for each slice, so
// the key it found can lie before next. It returns -1 if it has no place left to
// remember one, or if elementIndex reads no index in it.
func (g *growTracker) highestElement(p *pairs, slice string, index, next, maxSize int) (highest int, field string) {
	for i := range g.highest {
		at := int(g.highest[i]) - 1
		if at < 0 {
			at = p.placeOfHighest(slice, index, next, maxSize)
			g.highest[i] = int32(at + 1) //nolint:gosec // G115 - no call has that many pairs
		} else if !strings.HasPrefix(p.keys[at], slice) {
			continue
		}
		highest, start := elementIndex(p.keys[at], slice)
		return highest, p.keys[at][start:]
	}
	return -1, ""
}

// placeOfHighest returns the place of the first pair from i on that names the
// highest index of slice up to maxSize, or i-1 if none names one above index.
func (p *pairs) placeOfHighest(slice string, index, i, maxSize int) int {
	highest := i - 1
	for i = p.nextAbove(slice, index, i); i < len(p.keys); i = p.nextAbove(slice, index, i+1) {
		if at, _ := elementIndex(p.keys[i], slice); at > index && at <= maxSize {
			index, highest = at, i
		}
	}
	return highest
}

// nextAbove returns the place of the first pair from i on that can name an index of
// slice above index, or how many pairs there are. It only rules others out, which
// takes less than to read them all with elementIndex.
func (p *pairs) nextAbove(slice string, index, i int) int {
	first, start := slice[0], len(slice)
	keys, slots := p.keys, p.slots[:len(p.keys)]
	for ; i < len(keys); i++ {
		key := keys[i]
		if slots[i] > keyParsed || len(key) <= start || key[0] != first {
			continue
		}
		at := 0
		for j := start; j < len(key) && key[j]-'0' <= 9; j++ {
			if at = 10*at + int(key[j]-'0'); at > index {
				return i
			}
		}
	}
	return i
}

// highestOfRun is highestElement for a slice in an element. The pairs of such a
// slice mostly follow one another, and end long before the others do, so it stops
// at the first pair that names no element of slice.
func (g *growTracker) highestOfRun(p *pairs, slice string, index, next, maxSize int) (highest int, field string) {
	highest = index
	i := next
	for ; i < len(p.keys); i++ {
		at, start := elementIndex(p.keys[i], slice)
		if at < 0 {
			break
		}
		if at > highest && at <= maxSize {
			highest, field = at, p.keys[i][start:]
		}
	}
	g.looked += i - next
	return highest, field
}

// addsElement reports whether a key makes the element that it names of the slice
// that part leads to. It does if field, the rest of it, names a field. This tells
// only of fields of the element itself and of the entries of its maps, and looks
// at no more of the key than a name is long.
func (d *Decoder) addsElement(part *pathPart, field string) bool {
	if part.field.elem != nil {
		return field == ""
	}
	elem := d.cache.get(part.field.elemStruct).structMeta
	if slot := elem.directIndex.lookup(elem.direct, field); slot >= 0 {
		return !elem.exact || !d.cache.refuses(elem, field, slot)
	}
	entry, _ := elem.entryOf(field)
	return entry != nil && (!elem.exact || d.cache.spelledExactly(field, elem))
}

// allocElement points elem, the element with the index of the slice at list, which field
// f holds, to a new struct.
func (d *Decoder) allocElement(elem *unsafe.Pointer, list unsafe.Pointer, index int, f *fieldInfo, grow *growTracker) error {
	if f.elemDefaults != elemDefaultsNone {
		return d.defaultElement(f.valueAt(list), index, f, grow)
	}
	t := f.elemStruct
	if f.elem != nil {
		t = f.elem.direct[0].part.field.typ
	}
	if err := grow.charge(1, t.Size()); err != nil {
		return err
	}
	*elem = reflect.New(t).UnsafePointer()
	return nil
}

// The errors setDefaults reports for a field whose default option cannot be
// used.
var (
	errUnsupportedDefault = errors.New("default option is supported only on: bool, float variants, string, unit variants types or their corresponding pointers or slices")
	errRequiredDefault    = errors.New("required fields cannot have a default value")
)

// resolveDefault converts the field's default option once, when the struct
// metadata is built, so that setDefaults assigns a resolved value on every call
// without converting the string again. The option is supported on basic types,
// and on pointers to and slices of them. Slice and pointer defaults are still
// created per call, so no two decoded values share one.
func (f *fieldInfo) resolveDefault() {
	if f.defaultValue == "" {
		return
	}
	def := &fieldDefault{}
	f.def = def
	switch f.typ.Kind() {
	case reflect.Slice:
		elemT := f.typ.Elem()
		conv := getBuiltinConverter(elemT.Kind())
		if conv == nil {
			def.unsupported = true
			return
		}
		tmpl := reflect.MakeSlice(f.typ, 0, strings.Count(f.defaultValue, "|")+1)
		for val := range strings.SplitSeq(f.defaultValue, "|") {
			v := conv(val)
			if !v.IsValid() {
				def.err = fmt.Errorf("failed setting default: %s is not compatible with field %s type", val, f.name)
				break
			}
			// Builtin converters return the underlying kind; convert to the
			// (possibly named) element type, else Append panics for []MyInt.
			tmpl = reflect.Append(tmpl, v.Convert(elemT))
		}
		def.slice = tmpl
		def.value = valueOf(tmpl, false)
	case reflect.Pointer:
		t1 := f.typ.Elem()
		def.unsupported = t1.Kind() == reflect.Struct || t1.Kind() == reflect.Slice
		if conv := getBuiltinConverter(t1.Kind()); conv != nil {
			if v := conv(f.defaultValue); v.IsValid() {
				def.val = v.Convert(t1)
				def.value = valueOf(def.val, true)
			}
		}
	default:
		conv := getBuiltinConverter(f.typ.Kind())
		def.unsupported = conv == nil
		if conv != nil {
			if v := conv(f.defaultValue); v.IsValid() {
				def.val = v.Convert(f.typ)
				def.value = valueOf(def.val, false)
			}
		}
	}
}

// size returns what the default allocates for a field of type t, which is nothing for a
// scalar. The capacity is the number of values in the tag, so the product is small.
func (def *fieldDefault) size(t reflect.Type) uintptr {
	switch {
	case def.slice.IsValid():
		return uintptr(def.slice.Cap()) * t.Elem().Size()
	case t.Kind() == reflect.Pointer:
		return t.Elem().Size()
	}
	return 0
}

// setDefault sets the default of the field f in v, a zero field that can be
// set, if it has one. A slice or pointer is made fresh, so that no two decoded
// values share one, and counts toward grow as at least floor bytes. When grow
// refuses that, setDefault sets nothing and reports false.
func setDefault(f *fieldInfo, v reflect.Value, grow *growTracker, floor uintptr) bool {
	def := f.def
	switch {
	case def.slice.IsValid():
		if grow.charge(1, max(def.size(f.typ), floor)) != nil {
			return false
		}
		// v is zero, so nil: Grow gives it an array of its own in place,
		// where MakeSlice would allocate a slice header besides. The
		// capacity is the tag's, as MakeSlice's would be, not the one the
		// allocator rounded it to.
		v.Grow(def.slice.Cap())
		v.SetLen(def.slice.Len())
		v.SetCap(def.slice.Cap())
		reflect.Copy(v, def.slice)
	case !def.val.IsValid():
		// A value that does not convert sets nothing.
	case f.typ.Kind() == reflect.Pointer:
		if grow.charge(1, max(def.size(f.typ), floor)) != nil {
			return false
		}
		// *elem is assignable to the field even when the field's type is
		// itself a named pointer type (type MyIntPtr *MyInt), where
		// converting a *int directly would panic.
		p := reflect.New(f.typ.Elem())
		p.Elem().Set(def.val)
		v.Set(p)
	default:
		// The kind's own setter skips the checks Set makes; def.val is of
		// v's type already.
		switch v.Kind() {
		case reflect.String:
			v.SetString(def.val.String())
		case reflect.Bool:
			v.SetBool(def.val.Bool())
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			v.SetInt(def.val.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			v.SetUint(def.val.Uint())
		default: // a float, the last of the kinds that take a default
			v.SetFloat(def.val.Float())
		}
	}
	return true
}

// defaultsWalk is the state of one setDefaults walk: the structs walked so far.
//
// A destination the caller filled can hold a struct in several places, under
// two pointers, or under a pointer and by value in another struct. It can also
// hold a pointer back to a struct the walk is inside. Each struct is walked
// once, by the walk that reaches it first. A second walk would find nothing
// left to do, and around a cycle it would recurse until the stack ran out, a
// fatal error no recover catches.
//
// The walk reaches a struct through a pointer it follows, or from the struct
// that holds it by value or behind an embedded pointer. In the second case it
// claims the struct when the walk of the holder starts, so that no pointer
// followed from there takes it first.
//
// The record of the fields that keys named is not part of defaultsWalk. The
// structs recorded go to the heap when there are many, and the compiler takes
// what is kept beside them to go there as well. That would move the record off
// the stack Decode keeps it on.
type defaultsWalk struct {
	// root describes the destination, for pointed.
	root *structInfo
	// tracking is set once a struct can be reached a second time. That is from
	// the first pointer the walk follows, or from the start for a plan in which
	// two structs can be one (see defaultsPlan.aliases). Until then only the
	// destination is recorded, which is what nearly every walk does.
	tracking bool
	// pointed holds the types of the structs a pointer can lead to, once the
	// walk has asked for them (see cache.pointedTypes).
	pointed *pointedSet
	// walked holds the first structs walked. When there are more than fit, all
	// of them move to more. Every set pointer to a struct with something to
	// default takes a place, so there is room for those of a wide destination.
	walked [16]walkedStruct
	n      int
	more   walkedSet
	// grow counts what the walk allocates in the structs it reaches through a
	// pointer toward maxAllocBytes, on top of what the keys allocated. The keys
	// choose how many such structs there are, and the walk allocates in each.
	//
	// It counts in every such struct, even one that was in the destination
	// before the call. The walk cannot tell who made a struct, and one that the
	// caller filled from the same request, with another decoder, is the
	// client's choice as much as one a key made. What the walk allocates in the
	// destination itself is bounded by the type and not counted.
	//
	// The tracker is held here by value, so that neither it nor the walk moves
	// to the heap.
	grow growTracker
	// depth is the number of pointers the walk followed to the struct it is in.
	depth int
	// refused is set once the budget refused the walk an allocation.
	refused bool
}

// tracker returns what the walk's allocations in its current struct count
// toward. For the destination that is nothing.
func (w *defaultsWalk) tracker() *growTracker {
	if w.depth == 0 {
		return nil
	}
	return &w.grow
}

// refuse reports, the first time only, that the budget leaves no room for what
// the default of the field name allocates. From then on the walk follows no
// pointer and allocates nothing in the structs it reached through one. It still
// sets the defaults that allocate nothing there, and all those of the
// destination itself.
func (w *defaultsWalk) refuse(errs MultiError, name string) MultiError {
	if w.refused {
		return errs
	}
	w.refused = true
	w.grow.used = maxAllocBytes
	return appendError(errs, "default-"+name, errAllocLimit)
}

// walkedStruct is a struct by address and type, since a struct and its first
// field share an address. Structs of size zero can share one too, but hold
// nothing a default can be set in. The address stays a pointer, which the
// runtime keeps right if the struct lies on a stack that moves. The type is
// kept in one word, as typeAddr gives it, because type descriptors stay where
// they are.
type walkedStruct struct {
	p unsafe.Pointer
	t uintptr
}

// structAt returns the walkedStruct of the struct of type t at p.
func structAt(p unsafe.Pointer, t reflect.Type) walkedStruct {
	return walkedStruct{p: p, t: typeAddr(t)}
}

// walkedSet is a set of structs for a walk that has many. A destination that
// another decoder filled can be thousands of structs deep, and each is one
// insertion. The slots are probed from the one the address hashes to, and the
// set doubles when three quarters of them are taken.
type walkedSet struct {
	slots []walkedStruct // a power of two long; the zero value is a free slot
	n     int
}

// add puts s in the set and reports whether it was not in it.
func (set *walkedSet) add(s walkedStruct) bool {
	if 4*(set.n+1) > 3*len(set.slots) {
		old := set.slots
		set.slots, set.n = make([]walkedStruct, max(2*len(old), 64)), 0
		for _, moved := range old {
			if moved != (walkedStruct{}) {
				set.put(moved)
			}
		}
	}
	return set.put(s)
}

// put is add for a set with a free slot.
func (set *walkedSet) put(s walkedStruct) bool {
	i := set.slot(s)
	if set.slots[i] == s {
		return false
	}
	set.slots[i] = s
	set.n++
	return true
}

// has reports whether s is in the set.
func (set *walkedSet) has(s walkedStruct) bool {
	return set.slots != nil && set.slots[set.slot(s)] == s
}

// slot returns the slot that holds s, or the free one it goes to, in a set
// with a free slot.
func (set *walkedSet) slot(s walkedStruct) int {
	mask := len(set.slots) - 1
	// Structs lie words apart, so the low bits of an address say little
	// about it; the product spreads them over the high ones.
	for i := int(uint64(uintptr(s.p))*0x9E3779B97F4A7C15>>32) & mask; ; i = (i + 1) & mask {
		if set.slots[i] == s || set.slots[i] == (walkedStruct{}) {
			return i
		}
	}
}

// enter marks s walked, and reports whether it had not been.
func (w *defaultsWalk) enter(s walkedStruct) bool {
	if w.more.slots != nil {
		return w.more.add(s)
	}
	if slices.Contains(w.walked[:w.n], s) {
		return false
	}
	if w.n < len(w.walked) {
		w.walked[w.n] = s
		w.n++
		return true
	}
	for _, moved := range w.walked {
		w.more.add(moved)
	}
	return w.more.add(s)
}

// providedFields records the fields with a default option that a key of the
// call named and left zero. The setDefaults walk finds them zero and has to
// leave them so.
//
// The decoder resolves the key, so the record follows every spelling the
// decoder accepts, whichever embedded structs the key names on the way and
// through any pointer. It holds no key the decoder refused. A field is recorded
// by address and type, as a walkedStruct is, because a struct and its first
// field share an address but not a type.
//
// Few keys send a zero to a field that has a default, so the first ones are
// kept inline and an ordinary call allocates nothing for them. The fields that
// setDirect sets are not recorded here at first. They have a bit in tally.named,
// and record adds those left zero if the walk is needed after all.
type providedFields struct {
	// named is the field the last such key named. It is named before its key is
	// decoded, so whether the key left it zero shows only later, when the next
	// field is named or the walk starts.
	named reflect.Value
	zero  [16]walkedStruct
	n     int
	more  walkedSet
}

// name notes that a key names the field v, before the key is decoded.
func (p *providedFields) name(v reflect.Value) {
	p.settle()
	p.named = v
}

// pending reports whether settle has something to do. p can be nil.
func (p *providedFields) pending() bool {
	return p != nil && p.named.IsValid()
}

// settle records the field named last if its key left it zero.
func (p *providedFields) settle() {
	if v := p.named; v.IsValid() {
		if v.IsZero() {
			p.add(structAt(unsafe.Pointer(v.UnsafeAddr()), v.Type()))
		}
		p.named = reflect.Value{}
	}
}

// add records a field that a key left zero.
func (p *providedFields) add(s walkedStruct) {
	switch {
	case p.more.slots != nil:
		p.more.add(s)
	case slices.Contains(p.zero[:p.n], s):
		// Recorded for another key of the field.
	case p.n < len(p.zero):
		p.zero[p.n] = s
		p.n++
	default:
		for _, moved := range p.zero {
			p.more.add(moved)
		}
		p.more.add(s)
	}
}

// has reports whether a key named s, a field the walk found zero. Nearly every call has
// nothing recorded, which it tells without a call of its own.
func (p *providedFields) has(s walkedStruct) bool {
	return p.n != 0 && p.recorded(s)
}

func (p *providedFields) recorded(s walkedStruct) bool {
	if p.more.slots != nil {
		return p.more.has(s)
	}
	return slices.Contains(p.zero[:p.n], s)
}

// claims reports whether the plan holds a struct that the walk has to claim,
// which is one of a type that a pointer leads to somewhere in the destination.
// Most structs are of other types, and no other walk can reach those.
func (w *defaultsWalk) claims(c *cache, plan *defaultsPlan) bool {
	if w.pointed == nil {
		w.pointed = c.pointedTypes(w.root)
	}
	return plan.types&w.pointed.bits != 0 && slices.ContainsFunc(plan.structs, func(s planStruct) bool {
		return slices.Contains(w.pointed.types, s.typ)
	})
}

// claim marks the structs the plan reaches in v without a pointer step as
// walked. It returns the ones that were walked already as a set of bits, bit
// i&63 of word i>>6 for plan.structs[i], or nil when there are none. Their
// steps are left to the walk that reached them first. So are the steps of the
// structs they hold, which that walk reached with them.
func (w *defaultsWalk) claim(plan *defaultsPlan, v reflect.Value) []uint64 {
	var taken []uint64
	for i := range plan.structs {
		s := &plan.structs[i]
		if s.parent < 0 || taken == nil || taken[s.parent>>6]&(1<<(s.parent&63)) == 0 {
			if !slices.Contains(w.pointed.types, s.typ) {
				continue
			}
			held, err := walkIndexChain(v, s.index, w.tracker())
			if err != nil || !held.IsValid() || s.ptr && held.IsNil() {
				// Behind a nil pointer that cannot be set, or that the budget
				// refuses, where no step finds anything either.
				continue
			}
			p := held
			if !s.ptr {
				p = held.Addr()
			}
			if w.enter(walkedStruct{p: p.UnsafePointer(), t: s.typ}) {
				continue
			}
		}
		if taken == nil {
			taken = make([]uint64, (len(plan.structs)+63)>>6)
		}
		taken[i>>6] |= 1 << (i & 63)
	}
	return taken
}

// setDefaults runs the planned walk of v, the struct struc describes. A zero
// field in provided keeps its zero, because a key of the call named it. The
// caller has checked that the walk can have an effect. It skips the walk where
// struc.needsDefaultsWalk is unset, which means no default tags and no
// anonymous embedded pointers to allocate anywhere in the tree. That is by far
// the most common case.
func (d *Decoder) setDefaults(struc *structInfo, v reflect.Value, w *defaultsWalk, provided *providedFields) MultiError {
	plan := &struc.defaults
	if v.CanSet() && w.byOffset(d.cache, plan) {
		return d.walkPlaced(struc, unsafe.Pointer(v.UnsafeAddr()), 0, w, provided)
	}
	var errs MultiError
	grow := w.tracker()

	// Allocate nil anonymous embedded pointer fields so their promoted
	// fields stay reachable. One that cannot be set, as in a struct held by
	// an unexported named field, stays nil: Set would panic.
	for _, chain := range plan.allocs {
		field, err := walkIndexChain(v, chain, grow)
		if err == nil && field.IsValid() && field.IsNil() && field.CanSet() {
			err = grow.alloc(field, field.Type().Elem())
		}
		if err != nil {
			errs = w.refuse(errs, v.Type().FieldByIndex(chain).Name)
		}
	}

	// The structs of the plan that another walk reached first. A plan that
	// holds no struct has none, which is asked here to spare most walks a
	// call.
	var taken []uint64
	if plan.types != 0 && (w.tracking || plan.aliases) {
		if w.tracking = true; w.claims(d.cache, plan) {
			taken = w.claim(plan, v)
		}
	}

	for i := range plan.steps {
		s := &plan.steps[i]
		if taken != nil && s.in >= 0 && taken[s.in>>6]&(1<<(s.in&63)) != 0 {
			continue
		}
		f := s.field
		vCurrent, err := walkIndexChain(v, s.index, grow)
		if err != nil {
			errs = w.refuse(errs, f.name)
			continue
		}
		if !vCurrent.IsValid() {
			// Unreachable behind an unsettable nil embedded pointer.
			continue
		}

		def := f.def
		if def == nil {
			if vCurrent.IsNil() || w.refused {
				continue
			}
			// A struct the walk can do nothing in is neither walked nor
			// recorded: only a struct that is walked can be walked twice.
			elem := f.typ.Elem()
			next := d.cache.get(elem)
			if !next.needsDefaultsWalk {
				continue
			}
			if !w.tracking {
				// The first pointer followed: what this walk holds is its
				// own from here on. A walk that starts later claims what it
				// holds as it starts.
				if w.tracking = true; plan.types != 0 && w.claims(d.cache, plan) {
					taken = w.claim(plan, v)
				}
			}
			if w.enter(structAt(vCurrent.UnsafePointer(), elem)) {
				w.depth++
				errs = mergeErrors(errs, d.setDefaults(next, vCurrent.Elem(), w, provided))
				w.depth--
			}
			continue
		}
		if f.isRequired {
			errs = appendError(errs, "default-"+f.name, errRequiredDefault)
			continue
		}
		if !vCurrent.IsZero() || provided.has(structAt(unsafe.Pointer(vCurrent.UnsafeAddr()), f.typ)) {
			continue
		}
		// The default itself was resolved when the metadata was built; see
		// resolveDefault. Only the per-call parts remain: the errors of a
		// default its kind does not take or whose value does not convert,
		// and a fresh pointer or slice so no two decoded values share one.
		if def.unsupported {
			errs = appendError(errs, "default-"+f.name, errUnsupportedDefault)
		}
		if def.err != nil {
			errs = appendError(errs, "default-"+f.name, def.err)
		}
		// A field that cannot be set, as an unexported one, or one of a
		// struct held by an unexported named field, keeps its zero value, as
		// it does when a key names it: Set would panic. Only the errors of
		// its default are reported.
		if vCurrent.CanSet() && !setDefault(f, vCurrent, grow, 0) {
			errs = w.refuse(errs, f.name)
		}
	}

	return errs
}

// defaultElement sets the defaults of the element idx of v, the slice field f
// holds, when a key first names an element the call made. It does so before the
// keys below the element are decoded, so they win. An element no key names
// stays zero, as one key can add a thousand of them.
func (d *Decoder) defaultElement(v reflect.Value, idx int, f *fieldInfo, grow *growTracker) error {
	e := v.Index(idx)
	if f.elemDefaults == elemDefaultsByPointer {
		if !e.IsNil() || !e.CanSet() {
			return nil
		}
		if err := grow.alloc(e, f.elemStruct); err != nil {
			return err
		}
		e = e.Elem()
	} else if !grow.defaulted.take(v.UnsafePointer(), idx) {
		return nil
	}
	def := d.cache.get(f.elemStruct).elementDefaults()
	if def.filled.IsValid() {
		e.Set(def.filled)
	}
	return def.allocate(e, grow)
}

// defaultedElements records, for each array of a slice the call grew, the
// elements that took their defaults. Holding the arrays keeps their addresses
// unique.
type defaultedElements struct {
	inline [2]defaultedArray
	n      int
	more   map[unsafe.Pointer]*defaultedArray
}

// defaultedArray is the record of one array, with bit i for element i. The bits
// past the first 64 are made only once an index goes there.
type defaultedArray struct {
	array unsafe.Pointer
	low   uint64
	high  *[maxParserIndex / 64]uint64
}

// defaultedBytes is what each array recorded counts toward maxAllocBytes. It is
// the same whether or not the record is kept inline, so that the count does not
// depend on the order of the keys.
const defaultedBytes = unsafe.Sizeof(defaultedArray{}) + unsafe.Sizeof([maxParserIndex / 64]uint64{}) + elementIndexBytes

// word returns the word that holds the bit of element i.
func (a *defaultedArray) word(i int) *uint64 {
	if i < 64 {
		return &a.low
	}
	if a.high == nil {
		a.high = new([maxParserIndex / 64]uint64)
	}
	return &a.high[i/64-1]
}

// find returns the record of the array, or nil if it has none.
func (r *defaultedElements) find(array unsafe.Pointer) *defaultedArray {
	for i := range r.n {
		if r.inline[i].array == array {
			return &r.inline[i]
		}
	}
	return r.more[array]
}

// grew follows a slice that grew from the array was to now. On the slice's
// first growth, its first fresh elements are the caller's and count as done.
func (r *defaultedElements) grew(was, now unsafe.Pointer, fresh int) {
	for i := range r.n {
		if r.inline[i].array == was {
			r.inline[i].array = now
			return
		}
	}
	if a, ok := r.more[was]; ok {
		delete(r.more, was)
		r.more[now] = a
		return
	}
	if r.n < len(r.inline) {
		r.inline[r.n].array = now
		r.inline[r.n].markFirst(fresh)
		r.n++
		return
	}
	if r.more == nil {
		r.more = make(map[unsafe.Pointer]*defaultedArray)
	}
	// Kept apart from the inline records, which would otherwise be taken to
	// go to the heap with it; its words past 64 come in the same allocation.
	m := new(struct {
		defaultedArray
		words [maxParserIndex / 64]uint64
	})
	m.high = &m.words
	m.markFirst(fresh)
	r.more[now] = &m.defaultedArray
}

// markFirst sets the bits of the first n elements.
func (a *defaultedArray) markFirst(n int) {
	for i := 0; i < n; i += 64 {
		*a.word(i) = ^uint64(0) >> max(64-(n-i), 0)
	}
}

// take reports whether the element idx of the array is one the call added
// that has not taken its defaults yet, and records that it has.
func (r *defaultedElements) take(array unsafe.Pointer, idx int) bool {
	a := r.find(array)
	if a == nil {
		return false // a slice the call did not grow
	}
	w, bit := a.word(idx), uint64(1)<<(idx%64)
	if *w&bit != 0 {
		return false
	}
	*w |= bit
	return true
}

// took reports whether the element idx of the array has no defaults to take. It
// took them, or the call did not add it.
func (r *defaultedElements) took(array unsafe.Pointer, idx int) bool {
	a := r.find(array)
	switch {
	case a == nil:
		return true
	case idx < 64:
		return a.low&(1<<idx) != 0
	}
	return a.high != nil && a.high[idx/64-1]&(1<<(idx%64)) != 0
}

// elemAllocFloor is the least that an allocation made in a new slice element
// counts toward maxAllocBytes, whether it is the value behind an embedded
// pointer or the slice or pointer a default sets. An allocation of a few bytes
// costs far more than its bytes do.
const elemAllocFloor = 64

// elementDefaults is what a struct takes as a slice element the decoder makes:
// the defaults setDefaults would set in a zero struct of its type, and the
// embedded pointers it would allocate. A named struct pointer in a new element
// is nil, so no struct is reached through one. A default that setDefaults
// reports an error for is left unset, as there is no key to report it under.
type elementDefaults struct {
	info *structMeta
	// filled is an element holding the defaults that allocate nothing and lie
	// behind no pointer, which every element shares. It is invalid if there are
	// none.
	filled reflect.Value
	// allocs lists the embedded pointers an element allocates, each before
	// those behind it. steps lists the defaults that are made fresh in each
	// element, slices and pointers, as indexes into the plan's steps. Both hold
	// only what an element can take, so an element they are run for makes, and
	// counts, every allocation listed.
	allocs []elementAlloc
	steps  []int
}

// elementAlloc is an embedded pointer that a new element allocates.
type elementAlloc struct {
	chain []int        // to the pointer, from the element
	typ   reflect.Type // what it points to
	// filled is what the new value starts as. It holds the defaults in the
	// value that allocate nothing and lie behind no further pointer, set once
	// and copied in with the value. It is invalid if there are none.
	filled reflect.Value
}

// elementDefaults returns what info's struct takes as a slice element. It is
// worked out when first asked.
func (info *structMeta) elementDefaults() *elementDefaults {
	if d := info.asElementDefaults.Load(); d != nil {
		return d
	}
	plan := &info.defaults
	d := &elementDefaults{info: info}
	// Worked out on two elements of its own: one given what every element
	// shares, which becomes filled, and one that allocates as an element
	// would, which tells the pointers and fields that can be set at all.
	shared, probe := reflect.New(info.typ).Elem(), reflect.New(info.typ).Elem()

	// The pointers an element allocates are the plan's, and any other on the
	// way to one of its steps, which the walk allocates as it comes to it
	// (see setDefaults): each is listed, so that none is left to be allocated
	// on the way, and a pointer comes before those behind it.
	chains := slices.Clone(plan.allocs)
	for i := range plan.steps {
		for _, prefix := range pointerPrefixes(info.typ, plan.steps[i].index) {
			if !slices.ContainsFunc(chains, func(chain []int) bool { return slices.Equal(chain, prefix) }) {
				chains = append(chains, prefix)
			}
		}
	}
	slices.SortStableFunc(chains, func(a, b []int) int { return len(a) - len(b) })
	for _, chain := range chains {
		if field, _ := walkIndexChain(probe, chain, nil); field.IsValid() && field.IsNil() && field.CanSet() { //nolint:errcheck // nothing refuses without a tracker
			t := field.Type().Elem()
			field.Set(reflect.New(t))
			d.allocs = append(d.allocs, elementAlloc{chain: chain, typ: t})
		}
	}

	fills, fill := false, make([]bool, len(d.allocs))
	for i := range plan.steps {
		s := &plan.steps[i]
		f := s.field
		if f.def == nil || f.isRequired || f.def.unsupported || f.def.err != nil ||
			!f.def.slice.IsValid() && !f.def.val.IsValid() { // a value that does not convert sets nothing
			continue
		}
		// The field lies in the element, or in the value behind the last
		// pointer on the way to it, which is one of those the element
		// allocates if the field can be reached at all.
		rest, behind := s.index, -1
		if prefixes := pointerPrefixes(info.typ, s.index); len(prefixes) > 0 {
			last := prefixes[len(prefixes)-1]
			rest = s.index[len(last):]
			behind = slices.IndexFunc(d.allocs, func(a elementAlloc) bool { return slices.Equal(a.chain, last) })
		}
		field, _ := walkIndexChain(probe, s.index, nil) //nolint:errcheck // nothing refuses without a tracker
		if !field.IsValid() || !field.CanSet() || len(rest) < len(s.index) && behind < 0 {
			continue // no element can take it
		}
		if f.def.slice.IsValid() || f.typ.Kind() == reflect.Pointer {
			d.steps = append(d.steps, i) // fresh in each element
			continue
		}
		// A default that allocates nothing is set once, in what its field
		// lies in. No pointer lies on what is left of the way to it.
		into := shared
		if behind >= 0 {
			if !d.allocs[behind].filled.IsValid() {
				d.allocs[behind].filled = reflect.New(d.allocs[behind].typ).Elem()
			}
			into = d.allocs[behind].filled
		}
		own, _ := walkIndexChain(into, rest, nil) //nolint:errcheck // no pointer lies on the way
		setDefault(f, own, nil, 0)
		if behind >= 0 {
			fill[behind] = fill[behind] || !own.IsZero()
		} else {
			fills = fills || !own.IsZero()
		}
	}
	for j := range d.allocs {
		if !fill[j] {
			d.allocs[j].filled = reflect.Value{} // nothing but zeros to copy
		}
	}
	if fills {
		d.filled = shared
	}
	info.asElementDefaults.Store(d)
	return d
}

// pointerPrefixes returns the prefixes, shortest first, of the field index
// chain from the struct t that end at a pointer the chain passes through.
func pointerPrefixes(t reflect.Type, chain []int) [][]int {
	var prefixes [][]int
	for j, fi := range chain[:len(chain)-1] {
		if t = t.Field(fi).Type; t.Kind() == reflect.Pointer {
			prefixes = append(prefixes, chain[:j+1])
			t = t.Elem()
		}
	}
	return prefixes
}

// allocate allocates the embedded pointers of v, a new element, each with the
// defaults its value shares with every other. It then sets the defaults that
// are made fresh in each element. Everything counts toward grow, an allocation
// as at least elemAllocFloor. Every pointer on the way to one of them is among
// those the element allocates, and comes before it, so the walks themselves
// allocate nothing.
func (d *elementDefaults) allocate(v reflect.Value, grow *growTracker) error {
	for i := range d.allocs {
		a := &d.allocs[i]
		field, err := walkIndexChain(v, a.chain, grow)
		if err == nil && field.IsValid() && field.IsNil() && field.CanSet() {
			if err = grow.charge(1, max(a.typ.Size(), elemAllocFloor)); err == nil {
				p := reflect.New(a.typ)
				if a.filled.IsValid() {
					p.Elem().Set(a.filled)
				}
				field.Set(p)
			}
		}
		if err != nil {
			return err
		}
	}
	for _, i := range d.steps {
		s := &d.info.defaults.steps[i]
		field, err := walkIndexChain(v, s.index, grow)
		if err == nil && field.IsValid() && field.CanSet() && field.IsZero() && !setDefault(s.field, field, grow, elemAllocFloor) {
			err = errAllocLimit
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// lengthen makes v, a slice that field f holds, n elements long, because a key
// names the last of them. If v has no room for them that is this call's own, it
// grows into an array with room for c, or as many as the budget takes.
func (d *Decoder) lengthen(v reflect.Value, f *fieldInfo, n, c int, grow *growTracker) error {
	elems := (*[]byte)(unsafe.Pointer(v.UnsafeAddr()))                  // the slice as enter has it
	fresh, was := len(*elems), unsafe.Pointer(unsafe.SliceData(*elems)) // the elements from fresh on are new
	if f.elemDefaults == elemDefaultsByValue && grow.defaulted.find(was) == nil {
		// The slice's first growth makes its record, charged first so that a
		// refusal leaves the slice as it was.
		if err := grow.charge(1, defaultedBytes); err != nil {
			return err
		}
	}
	// A slice is typically grown several times per call. Extending one this call
	// allocated is free: the room past its length is ours and freshly zeroed.
	ours := grow.owns(was)
	if ours && n <= cap(*elems) {
		*elems = (*elems)[:n]
	} else {
		// Otherwise grow into a fresh array, as the caller may still alias the old one.
		// Every array counts, the room it reserves too. An array this call
		// allocated was charged already, so its successor counts only the room
		// it adds, and reserves no more than the budget still takes.
		size, have := uintptr(f.elemStride), 0
		if size == 0 {
			size = v.Type().Elem().Size()
		}
		if ours {
			have = cap(*elems)
		}
		if grow.charge(c-have, size) != nil {
			if c = have + grow.room(size); c < n || grow.charge(c-have, size) != nil {
				return errAllocLimit
			}
		}
		if fresh == 0 {
			// Nothing to carry over: v grows in place from nil, into an array of
			// its own, where MakeSlice would allocate a slice header besides. A
			// caller's empty slice may have room, so it is dropped first.
			if was != nil {
				v.SetZero()
			}
			v.Grow(c)
			*elems = (*elems)[:n:c] // the room charged, as MakeSlice would leave it
		} else {
			value := reflect.MakeSlice(v.Type(), n, c)
			reflect.Copy(value, v)
			v.Set(value)
		}
		grow.grew(was, unsafe.Pointer(unsafe.SliceData(*elems)))
	}
	if f.elemDefaults == elemDefaultsByValue {
		grow.defaulted.grew(was, unsafe.Pointer(unsafe.SliceData(*elems)), fresh)
	}
	return nil
}

// growCap is the capacity to give a slice being grown to n elements. When the
// slice reserves ahead, that has room for another doubling, so later indices
// mostly land inside it. When it does not, the capacity is exactly n, since the
// extra could go unused.
func (d *Decoder) growCap(n int, ahead bool) int {
	if !ahead {
		return n
	}
	// maxSize admits maxSize+1 elements, a sum that wraps when maxSize is
	// math.MaxInt. The doubling is therefore held against it as c-1 > maxSize,
	// and max keeps n where the sum wrapped.
	c := 2 * n
	if c < n || c-1 > d.maxSize { // overflow, or past what maxSize admits
		c = max(n, d.maxSize+1)
	}
	return c
}

// The set of required fields (including those of nested structs) is
// precomputed once per struct type in structMeta.requiredGroups, and so is what
// the direct paths settle in it, so the code below only keeps, per request,
// which of them the keys provided.
//
// A group is provided by a value for its field, or by any key below the field
// ("d.e" provides required "d"). What counts is the field that a key leads to
// and not how the key spells it, so every spelling the decoder accepts does.

// requiredBitWords sizes the inline requiredSet for 256 required keys. Past
// that, it is allocated.
const requiredBitWords = 4

// requiredGroup is one required field. Its position in
// structMeta.requiredGroups is its index in a requiredSet.
type requiredGroup struct {
	key   string // names the field in the error; two fields can share one
	index []int  // the field's index chain from the struct the groups belong to
	field *fieldInfo
	// ends and below are how a key that ends at the field, or one below it,
	// counts as empty: by its last value, by having no file, or only by having
	// no value at all. A key below a map field gives one entry, judged as the
	// map's value type is.
	ends, below emptiness
	// assigns is set if a key can end at the field, as it can for all but a map
	// field.
	assigns bool
}

func newRequiredGroup(key string, index []int, f *fieldInfo) requiredGroup {
	g := requiredGroup{key: key, index: index, field: f, ends: emptinessOf(f.typ), assigns: f.mapValue == nil}
	if !g.assigns {
		g.below = emptinessOf(f.typ.Elem())
	}
	return g
}

// emptiness is how to tell that a value of a type is empty. A scalar decodes
// the last of its values, so that one is judged.
type emptiness uint8

const (
	emptyWithoutValues emptiness = iota // only when there is no value
	emptyLastValue                      // when the last value is empty: a scalar
	emptyWithoutFile                    // unless the value is a file
)

// emptinessOf returns how to tell that a value of t is empty.
func emptinessOf(t reflect.Type) emptiness {
	switch {
	case isMultipartField(t):
		return emptyWithoutFile
	case getBuiltinConverter(t.Kind()) != nil:
		return emptyLastValue
	}
	return emptyWithoutValues
}

// empty reports whether values are empty for a type that m describes.
func (m emptiness) empty(values []string) bool {
	switch {
	case len(values) == 0:
		return true
	case m == emptyLastValue:
		return values[len(values)-1] == ""
	case m == emptyWithoutFile:
		return !isFileValue(values)
	}
	return false
}

// isFileValue reports whether value is the fileKeyValues a file's key decodes with.
func isFileValue(value []string) bool {
	return len(value) > 0 && &value[0] == &fileKeyValues[0]
}

// requiredHit is a group that a key settles, because it ends at the group's
// field or leads through it.
type requiredHit struct {
	group int32
	ends  bool      // the key ends at the field, and so assigns it
	as    emptiness // how the key's values count as empty
}

// hit returns what a key settles of the required group at the field that the n-th
// of hops ends at, if there is one. hops is the key's way, or the part of it up to
// the first index, and final tells whether that is the whole key. A field promoted
// from a struct that has a group is below it only for a key that names the struct
// as well, so no hop ends at the struct for any other.
func (info *structMeta) hit(hops []pathHop, n int, final bool) (h requiredHit, ok bool) {
	groups := info.requiredGroups
	for lo, hi := 0, len(groups); lo < hi; {
		mid := (lo + hi) / 2
		switch c := compareWay(groups[mid].index, hops[:n+1]); {
		case c < 0:
			lo = mid + 1
		case c > 0:
			hi = mid
		default:
			h = groups[mid].settledBy(final && n == len(hops)-1)
			h.group = int32(mid) //nolint:gosec // G115 - a type has fewer fields
			return h, true
		}
	}
	return h, false
}

// compareWay compares the place of the field at the index chain, among all fields
// of a struct and of the structs in it, with that of the field that hops lead to.
// What is below a field comes before the field.
func compareWay(chain []int, hops []pathHop) int {
	i := 0
	for n := range hops {
		for _, x := range hops[n].index {
			if i == len(chain) {
				return 1
			}
			if c := chain[i] - x; c != 0 {
				return c
			}
			i++
		}
	}
	return i - len(chain)
}

// settledBy returns what a key settles of g that ends at g's field, if ends is
// set, or leads through it.
func (g *requiredGroup) settledBy(ends bool) requiredHit {
	if ends && g.assigns {
		return requiredHit{ends: true, as: g.ends}
	}
	return requiredHit{as: g.below}
}

// hopsLeadTo reports whether hops lead to the field at the index chain, or
// through it. named tells whether a hop ends there, as one does if the key names
// the field, and whole whether the last one does.
func hopsLeadTo(hops []pathHop, chain []int) (leads, named, whole bool) {
	i := 0
	for n, h := range hops {
		for j, x := range h.index {
			if x != chain[i] {
				return false, false, false
			}
			if i++; i == len(chain) {
				named = j == len(h.index)-1
				return true, named, named && n == len(hops)-1
			}
		}
	}
	return false, false, false
}

// settle settles the group, which is bit of word, by the values of the key.
// Values that are not empty provide it. With ZeroEmpty, an empty one that is
// assigned to the field zeroes it, so that the last such key decides whether the
// field is provided. A key without a file assigns nothing to a file field.
func (h requiredHit) settle(word *uint64, bit uint64, values []string, zeroEmpty bool) {
	if !h.as.empty(values) {
		*word |= bit
	} else if zeroEmpty && h.ends && h.as != emptyWithoutFile {
		*word &^= bit
	}
}

// requires reports whether hops, the way of a key up to its first index, lead to
// a field of one of info's required groups or through it.
func (info *structMeta) requires(hops []pathHop) bool {
	for n := range hops {
		if _, ok := info.hit(hops, n, false); ok {
			return true
		}
	}
	return false
}

// providedBelow is requires for the way to a map. An entry of that can also provide an
// embedded struct that the key leads through without naming it, though only in an element
// of a list.
func (info *structMeta) providedBelow(hops []pathHop) bool {
	if info.requires(hops) {
		return true
	}
	promoted := func(h pathHop) bool { return len(h.index) > 1 }
	return slices.ContainsFunc(hops, promoted) && slices.ContainsFunc(info.requiredGroups, func(g requiredGroup) bool {
		leads, _, _ := hopsLeadTo(hops, g.index)
		return leads
	})
}

// requiredSet is a set of required groups, the ones provided. Group g is bit
// g&63 of word g>>6.
type requiredSet struct {
	inline [requiredBitWords]uint64
	more   []uint64 // used instead of inline when there are more groups than fit
}

// word returns the word that holds group g.
func (s *requiredSet) word(g int32) *uint64 {
	if s.more != nil {
		return &s.more[g>>6]
	}
	return &s.inline[g>>6]
}

// settle settles the groups of info that a key settles by its values. part is what the
// key parsed to up to the first index, and ends tells whether that is all.
func (s *requiredSet) settle(info *structMeta, part *pathPart, ends bool, values []string, zeroEmpty bool) {
	hops := part.hops
	if len(hops) == 1 {
		if g := part.field.group - 1; g >= 0 {
			info.requiredGroups[g].settledBy(ends).settle(s.word(g), 1<<(g&63), values, zeroEmpty)
		}
		return
	}
	for n := range hops {
		if h, ok := info.hit(hops, n, ends); ok {
			h.settle(s.word(h.group), 1<<(h.group&63), values, zeroEmpty)
		}
	}
}

// full reports whether all of info's required groups are in the set, so that missing
// has none to add. It does not tell for more groups than a word holds, nor if the
// decoder cannot set the field of one.
func (s *requiredSet) full(info *structMeta) bool {
	return s.inline[0] == info.allRequired && len(info.requiredGroups) <= 64 && !info.requiredUnexported
}

// missing adds to errs the required groups of info that are not in the set. So
// is a group whose field the decoder cannot set in v, the destination. The
// decoder passes over a key that names such a field (see walkHops), so the field
// is missing whether or not a key named it.
func (s *requiredSet) missing(info *structMeta, v reflect.Value, errs MultiError) MultiError {
	for i := range info.requiredGroups {
		g := &info.requiredGroups[i]
		if *s.word(int32(i))&(1<<(i&63)) != 0 && //nolint:gosec // G115 - a type has fewer fields
			(!info.requiredUnexported || fieldReachable(v, g.index, g.field.whole)) {
			continue
		}
		errs = appendError(errs, g.key, EmptyFieldError{Key: g.key})
	}
	return errs
}

// fieldReachable reports whether the decoder can apply a key to the field whose
// index chain from the struct v is chain.
//
// Every nil pointer on the way must be settable, as walkHops allocates those.
// No field on the way may be unexported unless it is an embedded struct, as
// nothing below such a field can be set.
//
// The field itself must be settable, with one exception. An embedded struct
// that keys fill through its fields may be of an unexported type, held by value
// or behind a pointer the caller set, because its fields can still be set.
// whole tells that the field is not filled that way.
//
// A value or index that is no struct field is left to the normal decode path
// and reported reachable.
func fieldReachable(v reflect.Value, chain []int, whole bool) bool {
	throughFields := false
	for _, i := range chain {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return false
				}
				v = reflect.New(v.Type().Elem()).Elem()
			} else {
				v = v.Elem()
			}
		}
		if v.Kind() != reflect.Struct || i < 0 || i >= v.NumField() {
			return true
		}
		f := v.Type().Field(i)
		if !f.IsExported() && !f.Anonymous {
			return false
		}
		throughFields = !whole && f.Anonymous && indirectType(f.Type).Kind() == reflect.Struct
		v = v.Field(i)
	}
	return v.CanSet() || throughFields && (v.Kind() != reflect.Pointer || !v.IsNil())
}

// mayBeUnreachable reports whether fieldReachable can find the field index
// chain from the struct t unreachable in some destination. It can if a field on
// the chain is unexported. An embedded struct held by value does not count when
// the chain goes on through its fields or, unless whole is set, when keys fill
// it through them.
func mayBeUnreachable(t reflect.Type, chain []int, whole bool) bool {
	for n, fi := range chain {
		f := t.Field(fi)
		if !f.IsExported() && (!f.Anonymous || f.Type.Kind() != reflect.Struct || whole && n == len(chain)-1) {
			return true
		}
		t = indirectType(f.Type)
	}
	return false
}

var (
	multipartFileHeaderPointerType      = reflect.TypeFor[*multipart.FileHeader]()
	sliceMultipartFileHeaderPointerType = reflect.TypeFor[[]*multipart.FileHeader]()
)

// handleMultipartField sets field from files if it has one of the types
// isMultipartField accepts, and reports whether it does. An empty files sets
// nothing. A *multipart.FileHeader takes the first file.
func handleMultipartField(field reflect.Value, files []*multipart.FileHeader) bool {
	fieldType := field.Type()
	if !isMultipartField(fieldType) {
		return false
	}

	// Skip if files are empty and field is multipart
	if len(files) == 0 {
		return true
	}

	// Check for *multipart.FileHeader
	if fieldType == multipartFileHeaderPointerType {
		field.Set(reflect.ValueOf(files[0]))
		return true
	}

	// Check for []*multipart.FileHeader
	if fieldType == sliceMultipartFileHeaderPointerType {
		field.Set(reflect.ValueOf(files))
		return true
	}

	// Check for *[]*multipart.FileHeader
	if fieldType.Kind() == reflect.Pointer {
		fieldType = fieldType.Elem()

		if field.IsNil() {
			field.Set(reflect.New(fieldType))
		}

		if fieldType == sliceMultipartFileHeaderPointerType {
			field.Elem().Set(reflect.ValueOf(files))
			return true
		}
	}

	return false
}

// isMultipartField reports whether typ is one of the multipart file header
// types a field can have: *multipart.FileHeader, []*multipart.FileHeader or
// *[]*multipart.FileHeader.
func isMultipartField(typ reflect.Type) bool {
	// Check for *multipart.FileHeader
	if typ == multipartFileHeaderPointerType {
		return true
	}

	// Check for []*multipart.FileHeader
	if typ == sliceMultipartFileHeaderPointerType {
		return true
	}

	// Check for *[]*multipart.FileHeader
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()

		if typ == sliceMultipartFileHeaderPointerType {
			return true
		}
	}

	return false
}

// walkHops follows a path to the target field, dereferencing pointers and
// allocating the embedded pointers that promoted fields need on the way. It
// returns the zero Value when a nil pointer that cannot be set, named or
// embedded, blocks the walk. It returns an error once the call's allocation
// budget is spent.
func walkHops(v reflect.Value, hops []pathHop, grow *growTracker) (reflect.Value, error) {
	var err error
	for _, hop := range hops {
		// A previous hop may have been blocked by an unsettable nil
		// embedded pointer; the field is unreachable then.
		if !v.IsValid() {
			return v, nil
		}
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				// An unexported struct pointer cannot be allocated: Set would
				// panic, so what a key names below it is unreachable.
				if !v.CanSet() {
					return reflect.Value{}, nil
				}
				if err = grow.alloc(v, v.Type().Elem()); err != nil {
					return v, err
				}
			}
			v = v.Elem()
		}

		// Allocate embedded anonymous pointers required for promoted fields.
		if hop.ensure != nil {
			for _, idx := range *hop.ensure {
				if f := v.Field(idx); f.IsNil() {
					// Below an unexported named pointer the caller set, nothing is settable.
					if !f.CanSet() {
						return reflect.Value{}, nil
					}
					if err = grow.alloc(f, f.Type().Elem()); err != nil {
						return v, err
					}
				}
			}
		}

		// A field of v itself needs none of the chain's pointer handling.
		if len(hop.index) == 1 {
			v = v.Field(hop.index[0])
		} else if v, err = walkIndexChain(v, hop.index, grow); err != nil {
			return v, err
		}
	}
	return v, nil
}

// walkIndexChain walks v along a struct field index chain. Chains longer than
// one element go through embedded structs, and nil pointers on the way are
// allocated so promoted fields stay reachable. It returns the zero Value when a
// nil pointer that cannot be set (an unexported embedded pointer) blocks the
// chain, which callers treat as an unreachable field. It returns an error once
// the call's allocation budget is spent.
func walkIndexChain(v reflect.Value, chain []int, grow *growTracker) (reflect.Value, error) {
	for j, fi := range chain {
		if j > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, nil
				}
				if err := grow.alloc(v, v.Type().Elem()); err != nil {
					return v, err
				}
			}
			v = v.Elem()
		}
		v = v.Field(fi)
	}
	return v, nil
}

// growTracker counts what a Decode call allocates toward maxAllocBytes. It also
// records the arrays the call grows slices into by index. Those then grow
// geometrically, because the room past the length of one is the call's own.
type growTracker struct {
	arrays [8]unsafe.Pointer
	n      int
	// more holds the arrays past the first eight, as a slice below an index
	// grows in each element that keys name.
	more map[unsafe.Pointer]struct{}
	used int
	// highest holds the places, plus one, of the pairs that highestElement found
	// for the first eight slices it was asked about.
	highest [8]int32
	// fitted has a bit set for each slice of the destination, by the index of its
	// field modulo 64, that highestElement kept from growing to twice its size. That
	// happens once: keys that spell the slice's name in many ways could otherwise
	// have all elements copied to make room for one more, again and again.
	fitted uint64
	// looked counts the pairs that highestOfRun went through. That is each of them
	// once at most, unless the budget refuses a slice its room, as every key of the
	// slice then asks again.
	looked int
	// provided takes the fields with a default option that keys name, for the
	// setDefaults walk. It is nil for a destination that has no walk.
	provided *providedFields
	// defaulted takes the slice elements that took their defaults.
	defaulted defaultedElements
}

// charge adds the size of n values of size sz to used, or refuses them if that
// takes it past maxAllocBytes. The check comes before adding, so the count cannot
// wrap and what is refused costs nothing. The product is taken in full, and a
// high word means it cannot fit. A division would cost more than the rest of the
// check, and a slice of pointers charges once per element.
func charge(used *int, n int, sz uintptr) error {
	hi, lo := bits.Mul(uint(n), uint(sz))
	if hi != 0 || lo > uint(maxAllocBytes-*used) {
		return errAllocLimit
	}
	*used += int(lo)
	return nil
}

// charge counts n values of size sz toward maxAllocBytes. A nil g, as the
// setDefaults walk has in the destination itself, counts nothing.
func (g *growTracker) charge(n int, sz uintptr) error {
	if g == nil {
		return nil
	}
	return charge(&g.used, n, sz)
}

// room returns how many more values of size sz the budget takes. sz must not be
// 0.
func (g *growTracker) room(sz uintptr) int {
	return (maxAllocBytes - g.used) / int(sz)
}

// takes reports whether the budget takes n more values of size sz, for an n of a few
// thousand at most. Unlike room it does not divide.
func (g *growTracker) takes(n int, sz uint32) bool {
	return int64(n)*int64(sz) <= int64(maxAllocBytes-g.used)
}

// alloc points the nil pointer v at a new t, counted toward maxAllocBytes. A
// nil g, as the setDefaults walk has in the destination itself, counts nothing.
func (g *growTracker) alloc(v reflect.Value, t reflect.Type) error {
	if err := g.charge(1, t.Size()); err != nil {
		return err
	}
	v.Set(reflect.New(t))
	return nil
}

// owns reports whether this call grew a slice into the array p.
func (g *growTracker) owns(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	for i := range g.n {
		if g.arrays[i] == p {
			return true
		}
	}
	_, ok := g.more[p]
	return ok
}

// grew records that a slice grew from the array was into now, which this
// call allocated.
func (g *growTracker) grew(was, now unsafe.Pointer) {
	if was != nil {
		for i := range g.n {
			if g.arrays[i] == was {
				g.arrays[i] = now
				return
			}
		}
		if _, ok := g.more[was]; ok {
			delete(g.more, was)
			g.more[now] = struct{}{}
			return
		}
	}
	if g.n < len(g.arrays) {
		g.arrays[g.n] = now
		g.n++
		return
	}
	if g.more == nil {
		g.more = make(map[unsafe.Pointer]struct{})
	}
	g.more[now] = struct{}{}
}

// decode fills a struct field using a parsed path. nested is set below a key's
// first index, where a slice is no field of the destination.
func (d *Decoder) decode(v reflect.Value, path string, parts []pathPart, values []string, files []*multipart.FileHeader, grow *growTracker, nested bool) error {
	// Get the field walking the struct fields by index.
	if p := &parts[0]; p.placed && v.Kind() == reflect.Struct && v.CanSet() {
		// A plain scalar field that the value sets is set in place, without a
		// reflect.Value of the field and its setter.
		if p.kind != uint8(reflect.Invalid) && len(values) > 0 && values[len(values)-1] != "" &&
			(grow.provided == nil || nested || p.field.def == nil) {
			if !setScalar(unsafe.Add(unsafe.Pointer(v.UnsafeAddr()), p.offset), reflect.Kind(p.kind), values[len(values)-1]) {
				return ConversionError{
					Key:   path,
					Type:  p.field.typ,
					Index: -1,
				}
			}
			return nil
		}
	}
	// Almost every path is one hop into a field of v, which needs none of the
	// loop's bookkeeping.
	if idx := parts[0].soleIndex; idx >= 0 && v.Kind() == reflect.Struct {
		v = v.Field(int(idx))
	} else {
		var err error
		if v, err = walkHops(v, parts[0].hops, grow); err != nil || !v.IsValid() {
			// Past the budget, or unreachable behind a nil pointer that cannot be set.
			return err
		}
	}

	// Don't even bother for unexported fields.
	if !v.CanSet() {
		return nil
	}

	// The setDefaults walk leaves a zero in a field with a default option
	// that a key names. Not below an index: the walk enters no slice element.
	if grow.provided != nil && !nested && len(parts) == 1 && parts[0].field.def != nil {
		grow.provided.name(v)
	}

	// Fast path: plain builtin scalar fields skip the converter/unmarshaler
	// dispatch below; fastKind was validated at cache-build time.
	if k := parts[0].field.fastKind; k != reflect.Invalid && len(parts) == 1 && !parts[0].elem {
		val := ""
		if len(values) > 0 {
			val = values[len(values)-1]
		}
		if val == "" {
			if d.zeroEmpty {
				v.SetZero()
			}
			return nil
		}
		if _, ok := setBuiltinKind(v, k, val); !ok {
			return ConversionError{
				Key:   path,
				Type:  parts[0].field.typ,
				Index: -1,
			}
		}
		return nil
	}

	// Check multipart files
	if parts[0].field.isMultipart && handleMultipartField(v, files) {
		return nil
	}

	if parts[0].field.mapValue != nil {
		return d.decodeMapEntry(v, parts[0].field, path, parts[0].entryStart(path), values, grow)
	}

	// Dereference if needed.
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
		if v.IsNil() {
			if err := grow.alloc(v, t); err != nil {
				return err
			}
		}
		v = v.Elem()
	}

	// A slice of a builtin kind that nothing else converts decodes straight
	// into a slice of its own, as the field's metadata says it does.
	if parts[0].field.nativeSlice && len(parts) == 1 {
		return d.decodeBuiltinSlice(v, t, path, values, grow)
	}

	// Slice of structs. Let's go recursive.
	if len(parts) > 1 {
		idx := parts[0].index
		// a defensive check to avoid creating a large slice based on user input index
		if idx > d.maxSize {
			return fmt.Errorf("%v index %d is larger than the configured maxSize %d", v.Kind(), idx, d.maxSize)
		}
		f := parts[0].field
		if v.Len() <= idx {
			// A field of the destination reserves room from its first growth, any
			// other slice from its second.
			ahead := !nested && parts[0].soleIndex >= 0 || grow.owns(v.UnsafePointer())
			if err := d.lengthen(v, f, idx+1, d.growCap(idx+1, ahead), grow); err != nil {
				return err
			}
		}
		if f.elemDefaults != elemDefaultsNone {
			if err := d.defaultElement(v, idx, f, grow); err != nil {
				return err
			}
		}
		return d.decode(v.Index(idx), path, parts[1:], values, files, grow, true)
	}
	return d.decodeValue(v, path, &parts[0], values, &grow.used)
}

// decodeValue decodes values into v, which is the field that part ends at, or
// what that points to. used is growTracker.used.
func (d *Decoder) decodeValue(v reflect.Value, path string, part *pathPart, values []string, used *int) error {
	t := v.Type()
	// Get the converter early in case there is one for a slice type.
	conv := d.cache.converter(t)
	// The encoding.TextUnmarshaler facts for v's type are precomputed per
	// field; instances are bound to live values where needed below. For an
	// elem part (path terminated at a slice index) v is an element of the
	// slice field, so the element type's facts apply.
	m := part.field.derefUnmarshaler
	if part.elem {
		m = part.field.elemUnmarshaler
	}
	if conv == nil && t.Kind() == reflect.Slice && m.IsSliceElement {
		elemT := t.Elem()
		isPtrElem := elemT.Kind() == reflect.Pointer
		if isPtrElem {
			elemT = elemT.Elem()
		}

		// Try to get a converter for the element type.
		customConv := d.cache.converter(elemT)
		var conv valueConverter
		if customConv != nil {
			conv = *customConv
			// A registered converter takes priority over the element's
			// encoding.TextUnmarshaler, as it does for a single value below.
			m.IsValid = false
		} else if builtin := getBuiltinConverter(elemT.Kind()); builtin != nil {
			conv.plain = builtin
		} else if !m.IsValid {
			// An element that unmarshals itself, such as an array type, needs
			// no converter: the unmarshaler paths below never consult conv.
			return converterNotFoundError{Type: elemT}
		}

		// A slice of a builtin kind with no unmarshaler or converter went to
		// decodeBuiltinSlice above, as its field's metadata says. One gets
		// here only in a call that runs while the decoder is reconfigured:
		// its metadata was built with a converter for the slice or its
		// elements that has been dropped since. decodeBoxedSlice decodes it
		// as well.
		if m.IsValid {
			return d.decodeUnmarshalerSlice(v, t, path, part.field, values, used)
		}
		sl, err := d.decodeBoxedSlice(t, elemT, path, values, conv, isPtrElem, used)
		if err == nil {
			v.Set(sl)
		}
		return err
	} else {
		val := ""
		// Use the last value provided if any values were provided
		if len(values) > 0 {
			val = values[len(values)-1]
		}

		if conv != nil {
			value, err := conv.convert(val)
			if err != nil || !value.IsValid() {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: -1,
					Err:   err,
				}
			}
			v.Set(value.Convert(t))
		} else if m.IsValid {
			if m.IsPtr {
				// A zero v is what reflect.New would hand UnmarshalText, so
				// decode into it in place and save the allocation; a failed
				// call leaves it zero again, as it found it.
				inPlace := v.IsZero()
				u := v.Addr()
				if !inPlace {
					u = reflect.New(v.Type())
				}
				if err := part.field.unmarshalText(u.UnsafePointer(), val); err != nil {
					if inPlace {
						v.SetZero()
					}
					return ConversionError{
						Key:   path,
						Type:  t,
						Index: -1,
						Err:   err,
					}
				}
				if !inPlace {
					v.Set(reflect.Indirect(u))
				}
			} else {
				// If the value implements the encoding.TextUnmarshaler interface
				// apply UnmarshalText as the converter, binding it to the
				// live value. As above, a failed call leaves a zero v zero.
				wasZero := v.IsZero()
				if err := allocPromoting(v, used); err != nil {
					return err
				}
				um, _ := reflect.TypeAssert[encoding.TextUnmarshaler](v)
				if err := um.UnmarshalText([]byte(val)); err != nil {
					if wasZero {
						v.SetZero()
					}
					return ConversionError{
						Key:   path,
						Type:  t,
						Index: -1,
						Err:   err,
					}
				}
			}
		} else if val == "" {
			// Clear only what a value could set: a struct's own key must not
			// reach the fields no key names.
			if d.zeroEmpty && getBuiltinConverter(t.Kind()) != nil {
				v.Set(reflect.Zero(t))
			}
		} else if handled, ok := setBuiltinKind(v, t.Kind(), val); handled {
			if !ok {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: -1,
				}
			}
		} else {
			return converterNotFoundError{Type: t}
		}
	}
	return nil
}

var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

// allocPromoting allocates the nil embedded pointers that a struct v can have
// its UnmarshalText from, which would be called on nil otherwise. outer are the
// types v is embedded in: one met again promotes nothing more.
func allocPromoting(v reflect.Value, used *int, outer ...reflect.Type) error {
	t := v.Type()
	if t.Kind() != reflect.Struct || slices.Contains(outer, t) {
		return nil
	}
	for i := range t.NumField() {
		field, embedded := t.Field(i), v.Field(i)
		if !field.Anonymous || !field.Type.Implements(textUnmarshalerType) {
			continue
		}
		if embedded.Kind() == reflect.Pointer {
			if embedded.IsNil() {
				if !embedded.CanSet() {
					continue
				}
				if err := charge(used, 1, field.Type.Elem().Size()); err != nil {
					return err
				}
				embedded.Set(reflect.New(field.Type.Elem()))
			}
			embedded = embedded.Elem()
		}
		if err := allocPromoting(embedded, used, append(outer, t)...); err != nil {
			return err
		}
	}
	return nil
}

// decodeBoxedSlice decodes values into a new slice of type t whose elements have
// to round-trip through a reflect.Value, because of a custom converter or pointer
// elements. Each growth of the slice counts toward used, as growTracker counts
// it, before it is allocated, and so does the value behind each pointer element.
func (d *Decoder) decodeBoxedSlice(t, elemT reflect.Type, path string, values []string, conv valueConverter, isPtrElem bool, used *int) (reflect.Value, error) {
	limit := len(values) // a value yields at most one item more than it has commas
	for _, value := range values {
		limit += strings.Count(value, ",")
	}
	var sl reflect.Value
	var base unsafe.Pointer // sl's first element, where pointer elements are stored
	room, n := 0, 0
	// slot returns the index of the next slot, growing sl when it is full, once
	// extra bytes, the value a pointer element is about to point to, count
	// toward used too.
	slot := func(extra uintptr) (int, error) {
		if n == room {
			if n == limit {
				// Full, and growSlice would add no room: the values changed
				// under the loop, and the index would be past the end, where
				// storePointer would write unchecked.
				return 0, errValuesChanged
			}
			var err error
			if sl, err = growSlice(sl, t, limit, used); err != nil {
				return 0, err
			}
			room = sl.Len()
			if isPtrElem {
				base = sl.UnsafePointer()
			}
		}
		if extra != 0 {
			if err := charge(used, 1, extra); err != nil {
				return 0, err
			}
		}
		n++
		return n - 1, nil
	}
	var pointee uintptr // the size of what a pointer element points to
	if isPtrElem {
		pointee = elemT.Size()
	}

	for key, value := range values {
		if value == "" {
			if d.zeroEmpty {
				if _, err := slot(0); err != nil { // stays zero
					return reflect.Value{}, err
				}
			}
			continue
		}
		// conv.convert, spelled out: it is too big to inline, and this
		// runs once per element.
		var item reflect.Value
		var err error
		if conv.withErr == nil {
			item = conv.plain(value)
		} else {
			item, err = conv.withErr(value)
		}
		if err == nil && item.IsValid() {
			i, err := slot(pointee)
			if err != nil {
				return reflect.Value{}, err
			}
			setConvertedItem(sl, base, i, item, elemT, isPtrElem)
			continue
		}
		if strings.IndexByte(value, ',') == -1 {
			return reflect.Value{}, ConversionError{
				Key:   path,
				Type:  elemT,
				Index: key,
				Err:   err,
			}
		}
		// The value did not convert as a whole, so it is retried as a
		// comma-separated list; the whole value's error is dropped, and an
		// item that fails reports its own.
		for value := range strings.SplitSeq(value, ",") {
			if value == "" {
				if d.zeroEmpty {
					if _, err := slot(0); err != nil {
						return reflect.Value{}, err
					}
				}
			} else if item, err := conv.convert(value); err == nil && item.IsValid() {
				i, err := slot(pointee)
				if err != nil {
					return reflect.Value{}, err
				}
				setConvertedItem(sl, base, i, item, elemT, isPtrElem)
			} else {
				return reflect.Value{}, ConversionError{
					Key:   path,
					Type:  elemT,
					Index: key,
					Err:   err,
				}
			}
		}
	}
	if room == 0 {
		sl = reflect.MakeSlice(t, 0, 0)
	} else if n < room {
		sl = sl.Slice(0, n)
	}
	return sl, nil
}

// setConvertedItem converts the result of a builtin or custom converter to the
// slice element type and stores it as element i of sl, whose first element is
// at base. For a pointer-element slice it wraps the item in a freshly allocated
// pointer. The conversion must happen before the wrap. Builtin converters
// return the underlying kind (e.g. int for a named `type MyInt int`), which is
// not assignable to the named element type, so setting it into a *MyInt
// unconverted panics.
func setConvertedItem(sl reflect.Value, base unsafe.Pointer, i int, item reflect.Value, elemT reflect.Type, isPtrElem bool) {
	if item.Type() != elemT {
		item = item.Convert(elemT)
	}
	if !isPtrElem {
		setValue(sl.Index(i), item)
		return
	}
	ptr := reflect.New(elemT)
	setValue(ptr.Elem(), item)
	storePointer(base, i, ptr)
}

// setValue stores item in dst, a settable value of the same type. A scalar goes
// through its kind's setter, which skips the assignability checks that Set
// repeats for every element. Everything else goes through Set.
//
// So does a value read through an unexported field, which Set refuses, as it
// does for a field. A float32 does too, because SetFloat would take it through
// float64 and back, which quiets a signaling NaN, where Set copies its bits.
func setValue(dst, item reflect.Value) {
	if !item.CanInterface() {
		dst.Set(item)
		return
	}
	switch item.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		dst.SetInt(item.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		dst.SetUint(item.Uint())
	case reflect.Float64:
		dst.SetFloat(item.Float())
	case reflect.String:
		dst.SetString(item.String())
	case reflect.Bool:
		dst.SetBool(item.Bool())
	default:
		dst.Set(item)
	}
}

// storePointer stores p, a pointer to a slice's element type, as element i of
// the slice of pointers whose first element is at base. Index and Set would
// only check again what the caller knows, that a word-sized pointer fits the
// slot. The store through *unsafe.Pointer keeps the write barrier the garbage
// collector needs.
func storePointer(base unsafe.Pointer, i int, p reflect.Value) {
	*(*unsafe.Pointer)(unsafe.Add(base, uintptr(i)*unsafe.Sizeof(base))) = p.UnsafePointer()
}

// sliceBudget bounds the first allocation, as the client chooses how many
// values arrive.
const sliceBudget = 4 << 10

// decodeUnmarshalerSlice unmarshals each value into an element of a detached
// slice, or into a new value for a pointer element to point to. The slice is set
// on v, the slice of type t that f describes, only if all succeed. Empty values
// are skipped unless ZeroEmpty is set. What is allocated counts toward used as
// in decodeBoxedSlice.
func (d *Decoder) decodeUnmarshalerSlice(v reflect.Value, t reflect.Type, path string, f *fieldInfo, values []string, used *int) error {
	var base unsafe.Pointer // the first element
	elemT := t.Elem()
	size, isPtrElem := elemT.Size(), elemT.Kind() == reflect.Pointer
	if isPtrElem {
		elemT = elemT.Elem()
	}
	var texts textCopies
	for _, value := range values {
		texts.left += len(value)
	}
	room, i := 0, 0
	for key, value := range values {
		if value == "" && !d.zeroEmpty {
			continue
		}
		if i == room {
			var err error
			if base, room, err = growArray(v, t, base, room, len(values), used); err != nil {
				return err
			}
		}
		if value != "" { // an empty value kept for ZeroEmpty leaves its slot zero
			at := unsafe.Add(base, uintptr(i)*size)
			if isPtrElem {
				if err := charge(used, 1, elemT.Size()); err != nil {
					return err
				}
				u := reflect.New(elemT)
				storePointer(base, i, u)
				at = u.UnsafePointer()
			}
			if err := f.textAt(at).UnmarshalText(texts.copy(value)); err != nil {
				return ConversionError{
					Key:   path,
					Type:  t,
					Index: key,
					Err:   err,
				}
			}
		}
		i++
	}
	if room == 0 {
		v.Set(reflect.MakeSlice(t, 0, 0))
		return nil
	}
	*(*unsafeSlice)(unsafe.Pointer(v.UnsafeAddr())) = unsafeSlice{base, i, room}
	return nil
}

// roomAfter returns how many elements of the given size a slice gets room for when it needs
// more than for n of them: as many as the budget holds at first, and then twice as many, up
// to limit. The client chooses how far that goes.
func roomAfter(n, limit int, size uintptr) int {
	switch {
	case n > 0:
		return min(2*n, limit)
	case size == 0:
		return limit
	}
	return min(max(1, sliceBudget/int(size)), limit)
}

// growArray returns the array of a slice of type t with more room than the one at base, which
// has room for n elements and is nil at first, and how many it has room for, see roomAfter.
// That counts toward used before it is allocated. v is a slice of that type, which stays as it
// is.
func growArray(v reflect.Value, t reflect.Type, base unsafe.Pointer, n, limit int, used *int) (unsafe.Pointer, int, error) {
	room := roomAfter(n, limit, t.Elem().Size())
	if err := charge(used, room, t.Elem().Size()); err != nil {
		return nil, 0, err
	}
	// Grow allocates nothing else, where reflect.MakeSlice does so for the slice.
	s := (*unsafeSlice)(unsafe.Pointer(v.UnsafeAddr()))
	before := *s
	*s = unsafeSlice{}
	v.Grow(room)
	array := s.data
	if n > 0 {
		old := reflect.New(t)
		*(*unsafeSlice)(old.UnsafePointer()) = unsafeSlice{base, n, n}
		v.SetLen(n)
		reflect.Copy(v, old.Elem())
	}
	*s = before
	return array, room, nil
}

// growSlice returns sl with more room, the budget at first and then doubled, up
// to limit. Each growth counts toward used before it is allocated, as the
// client chooses how far it goes.
func growSlice(sl reflect.Value, t reflect.Type, limit int, used *int) (reflect.Value, error) {
	n, size := 0, t.Elem().Size()
	if sl.IsValid() {
		n = sl.Len()
	}
	n = roomAfter(n, limit, size)
	if err := charge(used, n, size); err != nil {
		return sl, err
	}
	grown := reflect.MakeSlice(t, n, n)
	if sl.IsValid() {
		reflect.Copy(grown, sl)
	}
	return grown, nil
}

// decodeBuiltinSlice decodes values into the slice field v of type t whose
// elements are of a builtin-convertible kind, or point to such (see
// setPointers). It parses directly into a slice of the unnamed type of that
// kind, which has t's layout whatever t and its elements are named, and so
// avoids boxing every element in a reflect.Value. The slice is built detached
// and assigned to v only when every value parsed, matching the all-or-nothing
// behavior of the generic path.
//
// A value that fails to parse as a whole is retried as a comma-separated list.
// For non-string kinds a value containing a comma can never parse as a whole,
// because no builtin syntax admits commas (a test pins this), and string values
// always parse. So the commas tell where the items end, and that every value is
// one item needs no look at them if all parse. The slice is sized by the number
// of commas and values, an upper bound since empty items may be skipped, and
// truncated to the filled length at the end. When at least half of it, and more
// than sliceBudget, is left unfilled, it is copied to a slice of the filled
// length, so that the result does not pin the rest.
//
// The client chooses that count, so what it reserves counts toward grow before
// it is allocated, and so does such a copy.
func (d *Decoder) decodeBuiltinSlice(v reflect.Value, t reflect.Type, path string, values []string, grow *growTracker) error {
	// v is settable (decode returns before reaching here for a field it cannot
	// set), so its address will do.
	return d.setSlice(unsafe.Pointer(v.UnsafeAddr()), t, t.Elem().Kind(), path, values, &grow.used)
}

// setSlice is decodeBuiltinSlice for the slice of type t at the address at, with
// elements of kind k. used is growTracker.used.
func (d *Decoder) setSlice(at unsafe.Pointer, t reflect.Type, k reflect.Kind, path string, values []string, used *int) error {
	if k == reflect.Pointer {
		return d.setPointers(at, t, path, values, used)
	}

	// If neither the first value nor the last holds a comma, most likely none does. Then
	// each is taken for one item, and those between are looked at only if one does not
	// parse.
	n, split := len(values), false
	if n > 0 && k != reflect.String {
		commas := commasIn(values[0])
		if n > 1 {
			commas += commasIn(values[n-1])
		}
		if commas > 0 {
			n, split = n+commas+commasBetween(values), true
		}
	}
	if err := charge(used, n, builtinKindSize[k]); err != nil {
		return err
	}
	for {
		// The budget and the field stay out of the loops, which measured slower
		// for every parameter they carried.
		z, bad := d.zeroEmpty, 0
		switch k {
		case reflect.String:
			if z || !slices.Contains(values, "") {
				// Every value is an element as it is.
				out := make([]string, n)
				copy(out, values)
				*(*[]string)(at) = out
				return nil
			}
			out, _ := decodeNativeSlice(z, values, n, false, parseNativeString)
			return storeNativeSlice(at, out, n, used)
		case reflect.Int:
			var out []int
			if out, bad = decodeIntegers[int](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Int8:
			var out []int8
			if out, bad = decodeIntegers[int8](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Int16:
			var out []int16
			if out, bad = decodeIntegers[int16](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Int32:
			var out []int32
			if out, bad = decodeIntegers[int32](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Int64:
			var out []int64
			if out, bad = decodeIntegers[int64](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Uint:
			var out []uint
			if out, bad = decodeIntegers[uint](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Uint8:
			var out []uint8
			if out, bad = decodeIntegers[uint8](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Uint16:
			var out []uint16
			if out, bad = decodeIntegers[uint16](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Uint32:
			var out []uint32
			if out, bad = decodeIntegers[uint32](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Uint64:
			var out []uint64
			if out, bad = decodeIntegers[uint64](z, values, n, split); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Float32:
			var out []float32
			if out, bad = decodeNativeSlice(z, values, n, split, parseNativeFloat32); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Float64:
			var out []float64
			if out, bad = decodeNativeSlice(z, values, n, split, parseNativeFloat64); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		case reflect.Bool:
			var out []bool
			if out, bad = decodeNativeSlice(z, values, n, split, parseNativeBool); bad < 0 {
				return storeNativeSlice(at, out, n, used)
			}
		default:
			// No kind without a builtin converter is dispatched here.
			return converterNotFoundError{Type: t.Elem()}
		}
		if !split {
			if commas := commasBetween(values); commas > 0 {
				// What the first try allocated stays counted, also if there is no room for the rest.
				if err := charge(used, commas, builtinKindSize[k]); err != nil {
					return err
				}
				n, split = n+commas, true
				continue
			}
		}
		return ConversionError{Key: path, Type: t.Elem(), Index: bad}
	}
}

// commasBetween returns the number of commas in the values between the first and the last.
func commasBetween(values []string) (n int) {
	for i := 1; i < len(values)-1; i++ {
		n += commasIn(values[i])
	}
	return n
}

// commasIn returns the number of commas in value.
func commasIn(value string) (n int) {
	if len(value) > 8 {
		return strings.Count(value, ",")
	}
	// Most are this short, and done with before strings.Count has begun.
	for i := range len(value) {
		if value[i] == ',' {
			n++
		}
	}
	return n
}

// setPointers is setSlice for a slice of pointers to scalars. It lays numbers and
// bools out in one array, where decodeBoxedSlice allocates each on its own. It
// does not do so for strings: a caller that keeps one of the pointers would keep
// the text of all of them.
//
// decodeBoxedSlice still decodes the lists whose length only their content
// tells, as they hold commas or empty values, and those it takes in steps
// because they are long or the budget is nearly spent.
func (d *Decoder) setPointers(at unsafe.Pointer, t reflect.Type, path string, values []string, used *int) error {
	const word = unsafe.Sizeof(at)
	elemT := t.Elem().Elem()
	k, n := elemT.Kind(), len(values)
	size := builtinKindSize[k]
	if n > sliceBudget/int(word) ||
		slices.ContainsFunc(values, func(value string) bool { return value == "" || strings.IndexByte(value, ',') != -1 }) ||
		charge(used, n, word+size) != nil {
		sl, err := d.decodeBoxedSlice(t, elemT, path, values, valueConverter{plain: getBuiltinConverter(k)}, true, used)
		if err == nil {
			*(*[]unsafe.Pointer)(at) = unsafe.Slice((*unsafe.Pointer)(sl.UnsafePointer()), sl.Cap())[:sl.Len()]
		}
		return err
	}
	out := make([]unsafe.Pointer, n)
	if k == reflect.String {
		for i, value := range values {
			out[i] = unsafe.Pointer(&value)
		}
	} else {
		// Words align every such kind, and hold no pointers, as none of them does.
		scalars := unsafe.Pointer(unsafe.SliceData(make([]uint64, (uintptr(n)*size+7)/8)))
		for i, value := range values {
			p := unsafe.Add(scalars, uintptr(i)*size)
			if !setScalar(p, k, value) {
				return ConversionError{Key: path, Type: elemT, Index: i}
			}
			out[i] = p
		}
	}
	*(*[]unsafe.Pointer)(at) = out
	return nil
}

// builtinKindSize is the size of a scalar of each kind that has a builtin
// converter. A named type has the size of its kind, so no type has to be asked.
var builtinKindSize = [...]uintptr{
	reflect.Bool:    unsafe.Sizeof(false),
	reflect.Int:     unsafe.Sizeof(int(0)),
	reflect.Int8:    unsafe.Sizeof(int8(0)),
	reflect.Int16:   unsafe.Sizeof(int16(0)),
	reflect.Int32:   unsafe.Sizeof(int32(0)),
	reflect.Int64:   unsafe.Sizeof(int64(0)),
	reflect.Uint:    unsafe.Sizeof(uint(0)),
	reflect.Uint8:   unsafe.Sizeof(uint8(0)),
	reflect.Uint16:  unsafe.Sizeof(uint16(0)),
	reflect.Uint32:  unsafe.Sizeof(uint32(0)),
	reflect.Uint64:  unsafe.Sizeof(uint64(0)),
	reflect.Float32: unsafe.Sizeof(float32(0)),
	reflect.Float64: unsafe.Sizeof(float64(0)),
	reflect.String:  unsafe.Sizeof(""),
}

// isNativeSlice reports whether t is a slice whose elements, or what they point
// to, are of a kind with a builtin converter, named or not. decodeBuiltinSlice
// decodes into the unnamed type of that kind, as the two share a layout.
func isNativeSlice(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && getBuiltinConverter(indirectType(t.Elem()).Kind()) != nil
}

// decodeNativeSlice decodes values for a slice field whose elements are of T's
// kind. It parses into a native slice and returns it only if every value parsed
// (all-or-nothing), for storeNativeSlice to set, with an index of -1. Otherwise
// it returns the index of the first value that did not. n is the precomputed
// upper bound on the elements, and split tells whether a value can hold more
// than one.
func decodeNativeSlice[T any](zeroEmpty bool, values []string, n int, split bool, parse func(string) (T, bool)) ([]T, int) {
	out := make([]T, 0, n)
	var zero T
	for i, value := range values {
		switch {
		case value == "":
			if zeroEmpty {
				out = append(out, zero)
			}
		case split:
			// Items are short, mostly, so a plain loop finds their ends soonest.
			for start, end := 0, 0; start <= len(value); start = end + 1 {
				for end = start; end < len(value) && value[end] != ','; end++ {
				}
				item := value[start:end]
				if item == "" {
					if zeroEmpty {
						out = append(out, zero)
					}
					continue
				}
				ev, ok := parse(item)
				if !ok {
					return nil, i
				}
				out = append(out, ev)
			}
		default:
			ev, ok := parse(value)
			if !ok {
				return nil, i
			}
			out = append(out, ev)
		}
	}
	return out, -1
}

// decodeIntegers is decodeNativeSlice for integers. Between commas they are a few digits,
// mostly, which the loop that finds the end of an item reads as it goes. All others are left
// to utils, and so are values that are one item each: its parsers take about as long for any
// number of digits, where the end of a loop would be mispredicted.
func decodeIntegers[T integer](zeroEmpty bool, values []string, n int, split bool) ([]T, int) {
	out := make([]T, 0, n)
	for at, value := range values {
		if !split && value != "" {
			// This is parseInteger, which is too big for the compiler to inline.
			var number T
			ok := false
			if T(0)-1 > 0 {
				u, err := utils.ParseUint(value)
				number = T(u)
				ok = err == nil && uint64(number) == u
			} else {
				i, err := utils.ParseInt(value)
				number = T(i)
				ok = err == nil && int64(number) == i
			}
			if !ok {
				return nil, at
			}
			out = append(out, number)
			continue
		}
		for i := 0; i <= len(value); i++ {
			start, digits := i, uint64(0)
			for ; i < len(value) && value[i]-'0' <= 9; i++ {
				digits = digits*10 + uint64(value[i]-'0')
			}
			// A uint64 holds any 19 digits.
			if number := T(digits); i > start && i-start <= 19 && (i == len(value) || value[i] == ',') &&
				number >= 0 && uint64(number) == digits {
				out = append(out, number)
				continue
			}
			for ; i < len(value) && value[i] != ','; i++ {
			}
			if i == start {
				if zeroEmpty {
					out = append(out, 0)
				}
				continue
			}
			number, ok := parseInteger[T](value[start:i])
			if !ok {
				return nil, at
			}
			out = append(out, number)
		}
	}
	return out, -1
}

// storeNativeSlice stores out in the field at the address at, a slice of T's
// kind. out is what decodeNativeSlice kept of the n elements the counts
// reserved. As in decodeBuiltinSlice, a list that leaves at least half of the
// reservation, and more than sliceBudget, unfilled is set as a copy that used
// counts, because a truncation would pin the whole array. An empty one is copied
// too, and stays non-nil while holding no array.
func storeNativeSlice[T any](at unsafe.Pointer, out []T, n int, used *int) error {
	if size := unsafe.Sizeof(*new(T)); len(out) == 0 || len(out) <= n/2 && uintptr(n-len(out))*size > sliceBudget {
		if err := charge(used, len(out), size); err != nil {
			return err
		}
		kept := make([]T, len(out))
		copy(kept, out)
		out = kept
	}
	// The field's type is []T, or a slice type of the same layout: a named slice
	// type, or one of a named type of T's kind (the dispatch switch guarantees
	// it). So assign through a typed pointer to it: no reflect.ValueOf escape
	// and no Set assignability checks.
	*(*[]T)(at) = out
	return nil
}

func isTextUnmarshaler(v reflect.Value) unmarshaler {
	// Create a new unmarshaller instance
	m := unmarshaler{}
	if _, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](v); m.IsValid {
		return m
	}
	// As the UnmarshalText function should be applied to the pointer of the
	// type, we check that type to see if it implements the necessary
	// method.
	if _, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.New(v.Type())); m.IsValid {
		m.IsPtr = true
		return m
	}

	// if v is []T or *[]T create new T
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice {
		// The slice type itself cannot implement encoding.TextUnmarshaler
		// here: the value-level assert above already covered it. Check
		// whether the elements do.
		m.IsSliceElement = true
		if t = t.Elem(); t.Kind() == reflect.Pointer {
			t = reflect.PointerTo(t.Elem())
			m.IsSliceElementPtr = true
			_, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.Zero(t))
			return m
		}
	}

	_, m.IsValid = reflect.TypeAssert[encoding.TextUnmarshaler](reflect.New(t))
	return m
}

// TextUnmarshaler helpers ----------------------------------------------------

// unmarshaler describes how a type relates to encoding.TextUnmarshaler. It
// carries type-level facts only, as the decoder binds instances to live values
// at the point of use.
type unmarshaler struct {
	// IsValid indicates whether the resolved type indicated by the other
	// flags implements the encoding.TextUnmarshaler interface.
	IsValid bool
	// IsPtr indicates that the resolved type is the pointer of the original
	// type.
	IsPtr bool
	// IsSliceElement indicates that the resolved type is a slice element of
	// the original type.
	IsSliceElement bool
	// IsSliceElementPtr indicates that the resolved type is a pointer to a
	// slice element of the original type.
	IsSliceElementPtr bool
}

// Errors ---------------------------------------------------------------------

// ConversionError stores information about a failed conversion.
type ConversionError struct {
	Key   string       // key from the source map.
	Type  reflect.Type // expected type of elem
	Index int          // index for multi-value fields; -1 for single-value fields.
	Err   error        // low-level error (when it exists)
}

// Error assembles the message by concatenation, as the other errors below do.
// %q is strconv.Quote and %d is utils.FormatInt, so the message is
// byte-identical to that of fmt.Sprintf without the reflection-based formatter.
func (e ConversionError) Error() string {
	var output string

	if e.Index < 0 {
		output = "schema: error converting value for " + strconv.Quote(e.Key)
	} else {
		output = "schema: error converting value for index " +
			utils.FormatInt(int64(e.Index)) + " of " + strconv.Quote(e.Key)
	}

	if e.Err != nil {
		output += ". Details: " + e.Err.Error()
	}

	return output
}

// Unwrap returns Err, so errors.Is and errors.As reach the converter's error.
func (e ConversionError) Unwrap() error {
	return e.Err
}

// converterNotFoundError reports a value of a type that nothing converts. Like
// ConversionError it keeps the type and not its text, which spells out every
// field and tag of an anonymous struct. A client can raise one of these errors
// per key, and each would otherwise hold its own copy of the text.
type converterNotFoundError struct {
	Type reflect.Type // type no converter, unmarshaler or builtin kind sets.
}

func (e converterNotFoundError) Error() string {
	return "schema: converter not found for " + e.Type.String()
}

// UnknownKeyError stores information about an unknown key in the source map.
type UnknownKeyError struct {
	Key string // key from the source map.
}

func (e UnknownKeyError) Error() string {
	return "schema: invalid path " + strconv.Quote(e.Key)
}

// EmptyFieldError stores information about an empty required field.
type EmptyFieldError struct {
	Key string // required key in the source map.
}

func (e EmptyFieldError) Error() string {
	return e.Key + " is empty"
}

// MultiError stores multiple decoding errors.
//
// Borrowed from the App Engine SDK.
type MultiError map[string]error

func (e MultiError) Error() string {
	s := ""
	for _, err := range e {
		s = err.Error()
		break
	}
	switch len(e) {
	case 0:
		return "(0 errors)"
	case 1:
		return s
	case 2:
		return s + " (and 1 other error)"
	}
	return s + " (and " + utils.FormatInt(int64(len(e)-1)) + " other errors)"
}

func appendError(m MultiError, key string, err error) MultiError {
	if err == nil {
		return m
	}
	if m == nil {
		m = make(MultiError)
	}
	if m[key] == nil {
		m[key] = err
	}
	return m
}

// appendUnknown adds to m that key names no field. A key can come any number of
// times, but only the first takes an error.
func appendUnknown(m MultiError, key string) MultiError {
	if m == nil {
		m = make(MultiError)
	}
	if m[key] == nil {
		m[key] = UnknownKeyError{Key: key}
	}
	return m
}

// mergeErrors adds the errors in src to dst, other than for keys that have one there,
// and returns that. With nothing in dst it returns src itself, which the caller has
// no more use for.
func mergeErrors(dst, src MultiError) MultiError {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		return src
	}
	for key, err := range src {
		if dst[key] == nil {
			dst[key] = err
		}
	}
	return dst
}
