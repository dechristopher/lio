package schema

import "sync/atomic"

// minTypeSlots is how many slots a typeTable has for its first type, a power of two.
const minTypeSlots = 8

// typeTable finds what is known of a type by the address of the type's descriptor. It
// grows with the types in it, so a lookup takes about as long among hundreds of them as
// with one, and it takes no lock.
type typeTable[T any] struct {
	slots atomic.Pointer[typeSlots[T]]
}

// typeSlots is a hash table. A type has the first slot, from the one that its address leads
// to, that is not another's.
type typeSlots[T any] struct {
	// entries has a power of two slots. At least half are free, so a search ends.
	entries []typeEntry[T]
	taken   int
}

// typeEntry is a slot. Once a type has it, it does not change.
type typeEntry[T any] struct {
	addr  atomic.Uintptr // typeAddr of the type, stored after what is known of it, or 0
	known T
}

// find returns what is known of the type at addr, or nil if it is not in t. It is written
// as the compiler inlines it.
func (t *typeTable[T]) find(addr uintptr) *T {
	s := t.slots.Load()
	if s == nil {
		return nil
	}
	// Descriptors are aligned, so the last bits of their addresses are mostly the same.
	for i := addr >> 4; ; i++ {
		e := &s.entries[i&uintptr(len(s.entries)-1)]
		switch e.addr.Load() {
		case addr:
			return &e.known
		case 0:
			return nil
		}
	}
}

// add puts in what is known of the type at addr, if the type is not in t yet. It returns
// what t has for the type, and whether that is new. No other call of add or clear may run
// meanwhile.
func (t *typeTable[T]) add(addr uintptr, known T) (has *T, added bool) {
	if has := t.find(addr); has != nil {
		return has, false
	}
	s := t.slots.Load()
	switch {
	case s == nil:
		s = &typeSlots[T]{entries: make([]typeEntry[T], minTypeSlots)}
	case s.taken == len(s.entries)/2:
		grown := &typeSlots[T]{entries: make([]typeEntry[T], 2*len(s.entries))}
		for i := range s.entries {
			if e := &s.entries[i]; e.addr.Load() != 0 {
				grown.put(e.addr.Load(), e.known)
			}
		}
		s = grown
	}
	has = s.put(addr, known)
	t.slots.Store(s)
	return has, true
}

// put gives the type at addr, which has none, a slot.
func (s *typeSlots[T]) put(addr uintptr, known T) *T {
	i, last := addr>>4, uintptr(len(s.entries)-1)
	for s.entries[i&last].addr.Load() != 0 {
		i++
	}
	e := &s.entries[i&last]
	e.known = known
	e.addr.Store(addr)
	s.taken++
	return &e.known
}

// clear empties t.
func (t *typeTable[T]) clear() {
	t.slots.Store(nil)
}
