package schema

import (
	"reflect"
	"unsafe"
)

// setDefaults asks reflect for every field with a default option. In most structs
// each has a fixed place. placedDefaults sets the defaults of such a struct there.

// placedDefaults is what the setDefaults walk of a struct comes to, by the offsets
// of the fields.
type placedDefaults struct {
	fields []placedDefault
	// pointers holds the named struct pointers that the walk goes through where they
	// are set.
	pointers []placedPointer
	// ok is set if this is all of the walk. It is not if the walk has an embedded
	// pointer to allocate, or an error to report.
	ok bool
	// follows is set if the walk can go on by offsets through the pointers. It cannot
	// through an unexported one, below which nothing can be set.
	follows bool
}

// placedDefault is a field that takes its default when it is zero.
type placedDefault struct {
	offset uintptr
	typ    uintptr // the field's type, as typeAddr gives it
	names  uint64  // the bits of the direct paths to the field, see finishDirect
	name   string
	size   uintptr // what a pointer or slice allocates for the default
	fieldValue
}

// placedPointer is a pointer to a struct with something to default.
type placedPointer struct {
	offset uintptr
	elem   reflect.Type
	after  int // how many of the fields the walk gets to before it
}

// fieldValue is a value that a default option gives a field.
type fieldValue struct {
	at    unsafe.Pointer // the scalar itself, or the slice
	shape uint8          // what the field makes of it, such as shapePointer
	kind  uint8          // the reflect.Kind of the scalar, or of the slice's elements
}

// valueOf returns v, a scalar or a slice of them, as a fieldValue. A scalar is
// for a field that points to one if pointer is set.
func valueOf(v reflect.Value, pointer bool) fieldValue {
	p := reflect.New(v.Type())
	p.Elem().Set(v)
	value := fieldValue{at: p.UnsafePointer(), kind: uint8(v.Kind())} //nolint:gosec // G115 - a kind fits
	if v.Kind() == reflect.Slice {
		value.shape, value.kind = shapeSlice, uint8(v.Type().Elem().Kind()) //nolint:gosec // G115 - a kind fits
	} else if pointer {
		value.shape = shapePointer
	}
	return value
}

// place works out the placedDefaults of p, the plan of the struct type t.
func (p *defaultsPlan) place(c *cache, t reflect.Type, tag string) (placed placedDefaults) {
	if len(p.allocs) > 0 {
		return placed
	}
	placed.follows = true
	for i := range p.steps {
		s := &p.steps[i]
		offset, settable, ok := fieldPlace(t, s.index)
		if !ok {
			return placedDefaults{}
		}
		f, def := s.field, s.field.def
		switch {
		case def == nil:
			// One to a struct that has nothing to default leads the walk nowhere.
			if elem := f.typ.Elem(); c.needsDefaultsWalk(elem, tag, map[reflect.Type]bool{}) {
				placed.pointers = append(placed.pointers, placedPointer{offset: offset, elem: elem, after: len(placed.fields)})
				placed.follows = placed.follows && settable
			}
		case f.isRequired || def.unsupported || def.err != nil:
			return placedDefaults{}
		case settable && def.value.at != nil:
			placed.fields = append(placed.fields, placedDefault{offset: offset, typ: typeAddr(f.typ), name: f.name, size: def.size(f.typ), fieldValue: def.value})
		}
	}
	placed.ok = true
	return placed
}

// fieldPlace returns the offset of the field at the index chain in the struct
// type t, and whether it can be set through a pointer to the struct. It can if
// it is exported and lies in no named field that is not. ok is false if there is
// a pointer on the way.
func fieldPlace(t reflect.Type, chain []int) (offset uintptr, settable, ok bool) {
	settable = true
	for n, i := range chain {
		if t.Kind() != reflect.Struct {
			return 0, false, false
		}
		f := t.Field(i)
		offset += f.Offset
		settable = settable && (f.IsExported() || f.Anonymous && n < len(chain)-1)
		t = f.Type
	}
	return offset, settable, true
}

// finishDirect tells which direct paths lead to a field that setDirect sets. That
// is one at a known offset that is a scalar, a pointer to one or a slice of them,
// or that setCustom sets. If it has a default option, it also takes a bit that
// tells that a key named it. The placed default of the field gets the bits of all
// the paths that lead there. There are 64 bits. finishDirect reports whether that
// was enough, and leaves the paths that got none to decode.
func (info *structMeta) finishDirect() (enough bool) {
	enough = true
	bit := uint64(1)
	for i := range info.direct {
		p := &info.direct[i]
		p.settable = p.part.settable()
		info.custom = info.custom || p.part.runsCode()
		if !p.settable || !p.defaulted {
			continue
		}
		if p.part.way == wayFar {
			p.settable = false // no bit stands for a field elsewhere
			continue
		}
		if bit == 0 {
			p.settable, enough = false, false
			continue
		}
		p.names = bit
		bit <<= 1
		typ := typeAddr(p.part.field.typ)
		for j := range info.defaults.placed.fields {
			if f := &info.defaults.placed.fields[j]; f.offset == uintptr(p.part.offset) && f.typ == typ {
				f.names |= p.names
			}
		}
	}
	return enough
}

// record adds the zero ones of the fields that named has the bits of to
// provided. base is the address of the struct.
func (info *structMeta) record(base unsafe.Pointer, named uint64, provided *providedFields) {
	if named == 0 {
		return
	}
	for i := range info.direct {
		p := &info.direct[i]
		if named&p.names == 0 {
			continue
		}
		if v := reflect.NewAt(p.part.field.typ, unsafe.Add(base, p.part.offset)).Elem(); v.IsZero() {
			provided.add(structAt(unsafe.Pointer(v.UnsafeAddr()), v.Type()))
		}
	}
}

// set sets the defaults in the struct at base, and reports whether that was all
// of the walk. If it was not, nothing is set. A zero field that provided has,
// which can be nil, or named the bit of, keeps its zero.
func (p *placedDefaults) set(base unsafe.Pointer, provided *providedFields, named uint64) bool {
	if !p.ok {
		return false
	}
	for i := range p.pointers {
		if *(*unsafe.Pointer)(unsafe.Add(base, p.pointers[i].offset)) != nil {
			return false
		}
	}
	for i := range p.fields {
		f := &p.fields[i]
		at := unsafe.Add(base, f.offset)
		if named&f.names == 0 && f.zero(at) && (provided == nil || !provided.has(walkedStruct{p: at, t: f.typ})) {
			f.set(at)
		}
	}
	return true
}

// byOffset reports whether walkPlaced can walk a struct that plan is for. It does not claim
// the structs that this holds.
func (w *defaultsWalk) byOffset(c *cache, plan *defaultsPlan) bool {
	return plan.placed.ok && plan.placed.follows && (plan.types == 0 || !w.claims(c, plan))
}

// walkPlaced is setDefaults for the struct at base, if byOffset allows that. A zero field
// that named has the bit of keeps its zero, as one in provided does.
func (d *Decoder) walkPlaced(struc *structInfo, base unsafe.Pointer, named uint64, w *defaultsWalk, provided *providedFields) (errs MultiError) {
	placed := &struc.defaults.placed
	done := 0
	for i := range placed.pointers {
		p := &placed.pointers[i]
		to := *(*unsafe.Pointer)(unsafe.Add(base, p.offset))
		if to == nil {
			continue
		}
		errs = w.setPlaced(errs, placed.fields[done:p.after], base, named, provided)
		done = p.after
		if w.refused {
			continue
		}
		w.tracking = true
		if !w.enter(structAt(to, p.elem)) {
			continue
		}
		w.depth++
		if next := d.cache.get(p.elem); w.byOffset(d.cache, &next.defaults) {
			errs = mergeErrors(errs, d.walkPlaced(next, to, 0, w, provided))
		} else {
			errs = mergeErrors(errs, d.setDefaults(next, reflect.NewAt(p.elem, to).Elem(), w, provided))
		}
		w.depth--
	}
	return w.setPlaced(errs, placed.fields[done:], base, named, provided)
}

// setPlaced sets the defaults of fields, some of those of the struct at base, as
// setDefaults does. It returns errs with the error it met added.
func (w *defaultsWalk) setPlaced(errs MultiError, fields []placedDefault, base unsafe.Pointer, named uint64, provided *providedFields) MultiError {
	for i := range fields {
		f := &fields[i]
		at := unsafe.Add(base, f.offset)
		if named&f.names != 0 || !f.zero(at) || provided.has(walkedStruct{p: at, t: f.typ}) {
			continue
		}
		if f.shape != shapeScalar && w.tracker().charge(1, f.size) != nil {
			errs = w.refuse(errs, f.name)
			continue
		}
		f.set(at)
	}
	return errs
}

// zero reports whether the field at p is zero, as reflect.Value.IsZero does.
func (f *fieldValue) zero(p unsafe.Pointer) bool {
	if f.shape != shapeScalar {
		return *(*unsafe.Pointer)(p) == nil // the pointer, or the slice's
	}
	return zeroScalar(p, reflect.Kind(f.kind))
}

// setZero zeroes the scalar of the builtin kind k at p.
func setZero(p unsafe.Pointer, k reflect.Kind) {
	if k == reflect.String {
		*(*string)(p) = ""
		return
	}
	switch builtinKindSize[k] {
	case 1:
		*(*uint8)(p) = 0
	case 2:
		*(*uint16)(p) = 0
	case 4:
		*(*uint32)(p) = 0
	default:
		*(*uint64)(p) = 0
	}
}

// newScalar returns a new scalar of the builtin kind k. A named type has the
// layout of its kind's own, and a number that of any other of its size.
func newScalar(k reflect.Kind) unsafe.Pointer {
	if k == reflect.String {
		return unsafe.Pointer(new(string))
	}
	switch builtinKindSize[k] {
	case 1:
		return unsafe.Pointer(new(uint8))
	case 2:
		return unsafe.Pointer(new(uint16))
	case 4:
		return unsafe.Pointer(new(uint32))
	}
	return unsafe.Pointer(new(uint64))
}

// set gives the field at p the value, with a pointer or a slice of its own. A
// named type has the layout of its kind's own, and a number, which holds no
// pointer, that of any other of its size.
func (f *fieldValue) set(p unsafe.Pointer) {
	if reflect.Kind(f.kind) == reflect.String {
		setAs[string](f, p)
		return
	}
	switch builtinKindSize[f.kind] {
	case 1:
		setAs[uint8](f, p)
	case 2:
		setAs[uint16](f, p)
	case 4:
		setAs[uint32](f, p)
	default:
		setAs[uint64](f, p)
	}
}

// setAs is set for scalars, or elements, that have the layout of T.
func setAs[T any](f *fieldValue, p unsafe.Pointer) {
	switch f.shape {
	case shapeScalar:
		*(*T)(p) = *(*T)(f.at)
	case shapePointer:
		v := new(T)
		*v = *(*T)(f.at)
		*(**T)(p) = v
	case shapeSlice:
		from := *(*[]T)(f.at)
		to := make([]T, len(from)) // and no more room, as the walk leaves it
		copy(to, from)
		*(*[]T)(p) = to
	}
}
