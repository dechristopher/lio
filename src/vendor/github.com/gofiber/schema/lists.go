package schema

import (
	"strings"
	"unsafe"

	"github.com/gofiber/utils/v2/swar"
)

// A key like "rows.3.name" goes through a list, which is a slice of structs, to a
// field of one of its elements. Its name up to the index is the same for all
// elements. So the parser resolves that once, and the struct with the list keeps it.
// The rest of each key is then looked up in the struct of the elements, or parsed there,
// once for all elements.

const (
	// maxKeptLists is how many lists a structInfo keeps. Keys through any other are
	// parsed.
	maxKeptLists = 8
	// maxSteadyHops is how many fields can lead to a list whose place no other takes.
	maxSteadyHops = 3
)

// listPath is what the keys that go through a list have in common.
type listPath struct {
	// name is what the keys start with, up to the index. start has its first 8 bytes,
	// or all, and mask the bits set that those take.
	name        string
	start, mask uint64
	part        pathPart    // the way to the list, whose index is of no meaning
	elem        *structInfo // the struct of the elements, or as fieldInfo.elem
	depth       int         // how many hops a key through the list takes at most, as far as direct paths go
	// plain is set if a key for a field of an element that is there does nothing but
	// set the field. checked is set if it settles the required checks of the element
	// too, but nothing else.
	plain, checked bool
	// whole is set if the elements are decoded as a whole.
	whole bool
	// steady is set if the list keeps its place, see placeFor.
	steady bool
}

// wholeElement returns what stands for the struct that f describes in a list whose
// elements are decoded as a whole. Keys end at such an element, so the only path in it has
// the empty key and leads to the element itself.
func wholeElement(f *fieldInfo) *structInfo {
	info := &structMeta{direct: []directPath{{part: startPlace.part(f), settable: true}}}
	info.directIndex = newFoldIndex(info.direct)
	return &structInfo{structMeta: info}
}

// findList returns the list that key goes through, of those the struct keeps, the index in
// it, and where in key the name of a field of the element starts, with the direct path that
// this has in the element, or nil if it has none. If the elements are decoded as a whole,
// that is the end of the key. It returns no list if key goes through none of them, or if the
// parser has to judge the rest.
func (info *structInfo) findList(key string) (l *listPath, index, field int, path *directPath) {
	lists := info.keptLists()
	if len(lists) == 0 {
		return nil, 0, 0, nil
	}
	var start uint64
	if len(key) >= swar.WordLen {
		start = swar.Load8(key, 0)
	} else {
		for i := len(key) - 1; i >= 0; i-- {
			start = start<<8 | uint64(key[i])
		}
	}
	for i := range lists {
		if l = &lists[i]; start&l.mask == l.start {
			if index, field, path = l.find(key); field > 0 {
				return l, index, field, path
			}
		}
	}
	return nil, 0, 0, nil
}

// find is findList for one list, if key starts as start and mask tell. It returns 0 for field
// if key goes through another.
func (l *listPath) find(key string) (index, field int, path *directPath) {
	at := len(l.name)
	if len(key) <= at {
		return 0, 0, nil
	}
	for from := swar.WordLen; from < at; from += swar.WordLen {
		if from := min(from, at-swar.WordLen); swar.Load8(key, from) != swar.Load8(l.name, from) {
			return 0, 0, nil
		}
	}
	if index = int(key[at] - '0'); index > 9 {
		return 0, 0, nil
	}
	for at++; ; at++ {
		if at == len(key) {
			if l.whole {
				break
			}
			return 0, 0, nil
		}
		if key[at] == '.' {
			if at+1 < len(key) || !l.whole { // else the dot stays, as a key with one names nothing
				at++
			}
			break
		}
		digit := int(key[at] - '0')
		if digit > 9 || index == 0 {
			return 0, 0, nil
		}
		if index = 10*index + digit; index > maxParserIndex {
			return 0, 0, nil
		}
	}
	// The slot that foldIndex.lookup starts from settles most names, without a call of it.
	info, name := l.elem.structMeta, key[at:]
	x, n := &info.directIndex, len(name)
	if x.lens&lenBit(n) == 0 {
		return index, at, nil
	}
	if n <= 16 {
		var a, b uint64 // as keyWords gives them
		if n >= 8 {
			a, b = swar.Load8(name, 0), swar.Load8(name, n-8)
		} else if n >= 4 {
			a = load4(name, 0) | load4(name, n-4)<<32
		} else if n > 0 {
			a = uint64(name[0]) | uint64(name[n>>1])<<8 | uint64(name[n-1])<<16
		}
		s := &x.slots[foldHash(a, b, n, x.mult)>>(x.shift&63)]
		if s.a == a && s.b == b && int(s.n) == n {
			return index, at, &info.direct[s.path]
		}
	}
	return index, at, info.pathOf(name)
}

// extend returns the address of the element with the index of the list l, which is plain or
// checked, in the struct at base, if element does not find it but this call gave the list the room
// for it. It returns nil if there is more to do.
func (l *listPath) extend(base unsafe.Pointer, index int, grow *growTracker) unsafe.Pointer {
	elems := (*[]byte)(unsafe.Add(base, l.part.offset)) // as in enter
	array := unsafe.Pointer(unsafe.SliceData(*elems))
	if index >= cap(*elems) || l.part.way == wayPointer || !grow.owns(array) {
		return nil
	}
	*elems = (*elems)[:index+1]
	return unsafe.Add(array, uintptr(index)*uintptr(l.part.stride))
}

// element returns the address of the element with the index of the list l, which is
// plain or checked, in the struct at base. It returns nil if the element is not there.
func (l *listPath) element(base unsafe.Pointer, index int) unsafe.Pointer {
	elems := (*[]byte)(unsafe.Add(base, l.part.offset)) // as in enter
	if index >= len(*elems) {
		return nil
	}
	elem := unsafe.Add(unsafe.Pointer(unsafe.SliceData(*elems)), uintptr(index)*uintptr(l.part.stride))
	if l.part.way == wayPointer {
		return *(*unsafe.Pointer)(elem)
	}
	return elem
}

// keptLists returns the lists that the struct keeps.
func (info *structInfo) keptLists() []listPath {
	if lists := info.lists.Load(); lists != nil {
		return *lists
	}
	return nil
}

// keepList keeps the list that part leads to for the keys that start with name, unless
// it is kept already or there is no room. elem is the struct of its elements, and steady
// as in listPath.
func (info *structInfo) keepList(name string, part *pathPart, elem *structInfo, steady bool) {
	info.paths.mu.Lock()
	defer info.paths.mu.Unlock()
	kept := info.keptLists()
	place, found := placeFor(kept, name, steady)
	if found || place < 0 {
		return
	}
	l := listPath{name: strings.Clone(name), part: *part, elem: elem, whole: part.field.elem != nil, steady: steady}
	for i := range min(len(name), swar.WordLen) {
		l.start |= uint64(name[i]) << (8 * i)
		l.mask |= 0xff << (8 * i)
	}
	l.depth = len(part.hops) + elem.segments
	if part.way <= wayPointer && !part.required && !elem.exact && l.depth <= maxPathDepth {
		l.checked = part.checks&checksHere != 0
		l.plain = !l.checked
	}
	lists := make([]listPath, max(len(kept), place+1)) // calls may be reading the kept ones
	copy(lists, kept)
	lists[place] = l
	info.lists.Store(&lists)
}

// placeFor returns where in lists the one with the name is, or if it is not there, where it
// goes. That can be at the end, or -1 if there is no room for it. If there are too many, one
// that is steady takes the place of one that is not. A client chooses how to spell the
// names, and how many there are if a struct leads back to itself. The names that it makes up
// are not to keep out the lists that others name.
func placeFor(lists []listPath, name string, steady bool) (place int, found bool) {
	place = -1
	if len(lists) < maxKeptLists {
		place = len(lists)
	}
	for i := range lists {
		if lists[i].name == name {
			return i, true
		}
		if place < 0 && steady && !lists[i].steady {
			place = i
		}
	}
	return place, false
}

// element is an element that a key led into, for the next keys to go on from.
type element struct {
	at    unsafe.Pointer // its address
	info  *structInfo    // the struct it is
	field int            // where in the key the name of a field starts, or 0 if this is no element
	// provided holds the required checks of the element that keys provided, see
	// elementChecks.provided. It is nil if there are none.
	provided *uint64
}

// step is a step of a key into an element of a list.
type step struct {
	part  *pathPart // the way to the list
	index int
	at    int // where in the key the index starts
}
