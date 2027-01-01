package schema

import (
	"encoding"
	"time"
	"unsafe"
)

// textAt returns the value at p, of the type that f.text points to, as an
// encoding.TextUnmarshaler. With reflect, each value would take a look for the
// type's method.
func (f *fieldInfo) textAt(p unsafe.Pointer) encoding.TextUnmarshaler {
	text := f.text
	(*[2]unsafe.Pointer)(unsafe.Pointer(&text))[1] = p // as in valueAt
	return text
}

// unmarshalText hands text to the UnmarshalText of the value at p, of the type that f.text
// points to. That of a time.Time neither keeps nor changes the text it is given. The compiler
// sees that in a call of it by name, and does not copy the text.
func (f *fieldInfo) unmarshalText(p unsafe.Pointer, text string) error {
	if _, ok := f.text.(*time.Time); ok {
		return (*time.Time)(p).UnmarshalText([]byte(text))
	}
	made := make([]byte, len(text)) // for less than a conversion costs
	copy(made, text)
	return f.textAt(p).UnmarshalText(made)
}

// maxSharedText is how long an allocation for several texts can be. Whoever keeps one of
// them keeps all of it.
const maxSharedText = 512

// textCopies makes copies of texts, several of which share an allocation.
type textCopies struct {
	room []byte // what is left of the last allocation
	left int    // how long the texts are that are yet to be copied
}

func (c *textCopies) copy(text string) []byte {
	n := len(text)
	if n > len(c.room) {
		c.room = make([]byte, max(n, min(c.left, maxSharedText)))
	}
	made := c.room[:n:n]
	copy(made, text)
	c.room = c.room[n:]
	c.left -= n
	return made
}
