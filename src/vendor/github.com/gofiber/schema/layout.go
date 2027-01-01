package schema

import (
	"reflect"
	"unsafe"
)

// The shapes in which a field can hold scalars of a builtin kind.
const (
	shapeScalar  = iota // one, of a named type or not
	shapePointer        // a pointer to one
	shapeSlice          // a slice of them
)

// unsafeSlice is the layout of a slice.
type unsafeSlice struct {
	data     unsafe.Pointer
	len, cap int
}

// dataWord returns the data word of the interface at i: the value that i holds if
// heldAsItself says so of its type, as of pointers, and otherwise a pointer to the value.
func dataWord(i *any) unsafe.Pointer {
	return (*[2]unsafe.Pointer)(unsafe.Pointer(i))[1]
}

// heldAsItself reports whether an interface holds a value of type t itself in its data
// word, and not a pointer to it. It does if a pointer is all of the value, unless that is
// one to a type that is never on Go's heap, as cgo makes those of C that it does not know in
// full.
func heldAsItself(t reflect.Type) bool {
	if t.Size() != unsafe.Sizeof(uintptr(0)) {
		return false
	}
	zero := reflect.Zero(t).Interface()
	return dataWord(&zero) == nil
}

// withData returns an interface of the type that i holds, with p as its data word.
func withData(i any, p unsafe.Pointer) any {
	(*[2]unsafe.Pointer)(unsafe.Pointer(&i))[1] = p
	return i
}

// valueAt returns the value at p, of the type that ptr is a nil pointer to, as
// reflect.NewAt(t, p).Elem() does. That looks up the type of pointers to t each time.
func valueAt(ptr any, p unsafe.Pointer) reflect.Value {
	return reflect.ValueOf(withData(ptr, p)).Elem()
}

// zeroScalar reports whether the scalar of the builtin kind k at p is zero.
func zeroScalar(p unsafe.Pointer, k reflect.Kind) bool {
	switch k {
	case reflect.String:
		return *(*string)(p) == ""
	case reflect.Float32:
		return *(*float32)(p) == 0 // so is a negative zero
	case reflect.Float64:
		return *(*float64)(p) == 0
	}
	switch builtinKindSize[k] {
	case 1:
		return *(*uint8)(p) == 0
	case 2:
		return *(*uint16)(p) == 0
	case 4:
		return *(*uint32)(p) == 0
	}
	return *(*uint64)(p) == 0
}
