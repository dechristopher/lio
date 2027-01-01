package schema

import (
	"encoding/binary"
	"math/bits"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	utils "github.com/gofiber/utils/v2"
)

// The required groups of a struct stop at a slice of structs, because the keys
// choose which elements it has. Each element that a key names must satisfy the
// required groups of its own struct instead. The keys below the element settle
// those as they are decoded, by the fields parsePathInfo resolved them to, so
// every spelling the decoder accepts counts, as it does for the destination.
// The groups no key provided are reported at the end under the element's name.
//
// An element that no key names, such as one a higher index leaves in between,
// is not checked.

// elementPlan is what a struct must satisfy as a slice element: its required
// groups, less those that no finite input could provide.
type elementPlan struct {
	info   *structMeta
	checks []requiredGroup
	// direct is set if the hits of info's direct paths are what their keys settle
	// of the checks, and elementState.provided holds them all.
	direct bool
	// all is what elementState.provided is for an element that misses nothing. It is 0
	// if that does not tell, because there are more than 64 checks, or because a
	// field that cannot be set stays missing whatever the keys say.
	all uint64
}

// elementPlan returns the plan of info's struct as a slice element. The plan
// looks at the structs of the slices that the required fields hold, and one of
// those can be info's own, so it is worked out when first asked for and not
// when the metadata is built.
func (info *structMeta) elementPlan() *elementPlan {
	if p := info.asElement.Load(); p != nil {
		return p
	}
	// A required slice of structs that leads back to the element's own struct
	// would require an element of it in turn, without end.
	endless := func(g requiredGroup) bool {
		elem := g.field.elemStruct
		return elem != nil && info.by.requiresBack(elem, info.typ, map[reflect.Type]bool{})
	}
	p := &elementPlan{info: info, checks: info.requiredGroups, direct: len(info.requiredGroups) <= 64}
	if slices.ContainsFunc(p.checks, endless) {
		p.checks, p.direct = slices.DeleteFunc(slices.Clone(p.checks), endless), false
	}
	// A key can lead through an embedded struct that it does not name. That
	// provides the struct in an element, but not in the destination, for which the
	// hits were made.
	for i := range info.direct {
		for g := range p.checks {
			if leads, named, _ := hopsLeadTo(info.direct[i].part.hops, p.checks[g].index); leads && !named {
				p.direct = false
			}
		}
	}
	if n := len(p.checks); 0 < n && n <= 64 && !info.requiredUnexported {
		p.all = ^uint64(0) >> (64 - n)
	}
	info.asElement.Store(p)
	return p
}

// requiresBack reports whether t is to, or requires, through required slices of
// structs, an element of a struct that is.
func (c *cache) requiresBack(t, to reflect.Type, seen map[reflect.Type]bool) bool {
	if t == to {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	info := c.get(t)
	for gi := range info.requiredGroups {
		if elem := info.requiredGroups[gi].field.elemStruct; elem != nil && c.requiresBack(elem, to, seen) {
			return true
		}
	}
	return false
}

// The bits of pathPart.checks.
const (
	checksHere  = 1 << iota // the element's plan holds a check
	checksBelow             // a key below the element can name one whose plan does
)

// elementChecksAt returns the pathPart.checks of a part through the slice field
// f. It has none where no key goes below an element.
func (c *cache) elementChecksAt(f *fieldInfo) uint8 {
	if f.elemStruct == nil {
		return 0
	}
	info := c.get(f.elemStruct)
	var checks uint8
	if len(info.elementPlan().checks) > 0 {
		checks |= checksHere
	}
	if info.checksElements() {
		checks |= checksBelow
	}
	return checks
}

// checksElements reports whether a key can name, from info, an element whose
// plan holds a check. It is worked out when first asked.
func (info *structMeta) checksElements() bool {
	switch info.elementsChecked.Load() {
	case 1:
		return false
	case 2:
		return true
	}
	found := info.by.reachesCheckedElements(info, map[reflect.Type]bool{})
	if found {
		info.elementsChecked.Store(2)
	} else {
		info.elementsChecked.Store(1)
	}
	return found
}

// reachesCheckedElements is checksElements for the structs not yet in seen. It
// follows the fields a path continues through, as parsePathInfo does.
func (c *cache) reachesCheckedElements(info *structMeta, seen map[reflect.Type]bool) bool {
	if seen[info.typ] {
		return false
	}
	seen[info.typ] = true
	for _, f := range info.fields {
		if f.whole || f.mapValue != nil {
			continue
		}
		t := indirectType(f.typ)
		if f.takesIndex() {
			if t = f.elemStruct; t == nil {
				continue
			}
			if len(c.get(t).elementPlan().checks) > 0 {
				return true
			}
		}
		if t.Kind() == reflect.Struct && c.reachesCheckedElements(c.get(t).structMeta, seen) {
			return true
		}
	}
	return false
}

// elementChecks holds the required state of the slice elements that the keys of
// one call name. It is taken from the pool for the first such key. The keys
// choose how many elements there are, so it and each element it records count
// toward the call's budget.
type elementChecks struct {
	elems []elementState
	ids   []byte         // the elements' identities, see appendElementID
	words []uint64       // the checks past the first 64 of the elements that have more
	plans []*elementPlan // the elements' plans
	last  int32          // the element found last, which a key names again most often
	// mixed is set if the identities of elems do not ascend. They mostly do, as a
	// form sends the rows of a list in order.
	mixed bool
	// rows holds, by index, the places in elems, plus one, of the elements in the
	// same slice as the first, whose identities start with the same listLen bytes.
	// list is the field of that slice if a key names it with a single hop from the
	// destination.
	rows    []int32
	listLen int
	list    *fieldInfo
	// index holds the places of elems by identity, once there are many and mixed is
	// set.
	index map[string]int32
	// inRows and indexed are how many of elems, from the first, rows and index were
	// told of. The others are added when one is not found.
	inRows, indexed int
	// plan is the plan of the elements of the slice field in planField, the one
	// a key named last.
	planField *fieldInfo
	plan      *elementPlan

	inlineElems [8]elementState
	inlineIDs   [64]byte
	inlineRows  [16]int32
	inlinePlans [2]*elementPlan
}

// elementState is the required state of one element.
type elementState struct {
	// The element's identity is ids[id : id+idLen], and its plan plans[plan].
	// The words of its checks past the first 64 start at words[more].
	id, idLen, plan, more int32
	// provided holds which of the plan's first 64 checks the keys provided,
	// with bit i for plan.checks[i].
	provided uint64
}

const (
	// indexedElements is the number of elements up to which they are found one by
	// one if they are mixed. Past it they are found through an index.
	indexedElements = 16
	// maxPooledElements and maxPooledIDs are how many elements, and rows, and bytes
	// of identities, an elementChecks in the pool has room for at most.
	maxPooledElements = 128
	maxPooledIDs      = 512
)

// What elementChecks counts toward maxAllocBytes.
const (
	// elementChecksBytes is for itself, which mostly comes from the pool. What finds
	// the rows in it does not count.
	elementChecksBytes = 256 + 18*unsafe.Sizeof(uintptr(0))
	// elementIndexBytes is for each entry of its index, and elementErrorBytes for each
	// error that it reports, beyond the size of what is held and of the key.
	elementIndexBytes = 64
	elementErrorBytes = 128
)

// markElements records the elements that the steps of a key lead to as named by it, and
// settles in each what the key provides there by its next step. What it provides in the
// last one is left to the caller. A key that cannot be recorded because the budget is
// spent is refused. An index past maxSize, which decode refuses, names no element, so
// the elements from there on are not recorded. It returns the place in c.elems of the
// last element, or -1 if that has no required checks. None has any if the checks of the
// first step are 0.
//
// What c.marked settled on the way to a list that key goes through too stays settled.
//
// The state is kept beside grow because the compiler would take anything kept
// in grow to go to the heap with the records, and grow with it.
func (d *Decoder) markElements(c *decodeCall, grow *growTracker, key string, steps []step, values []string) (last int, err error) {
	if e := c.elems; len(steps) == 1 && e != nil && e.list == steps[0].part.field && len(steps[0].part.hops) == 1 {
		// Most keys name a field of the rows of one list. Those need no identity.
		if steps[0].index > d.maxSize {
			return -1, nil
		}
		return e.row(steps[0].index, grow)
	}
	var buf [32]byte
	id := buf[:0]
	for i := range steps {
		last = -1
		p, index := steps[i].part, steps[i].index
		if index > d.maxSize {
			break
		}
		if p.checks == 0 {
			break // no element from here on holds a check, as in a sibling slice
		}
		id = appendElementID(id, p.hops, index)
		if p.checks&checksHere == 0 || i+1 < len(steps) && strings.HasPrefix(c.marked, key[:steps[i+1].at]) {
			continue
		}
		e := c.elems
		var plan *elementPlan
		if e != nil && e.planField == p.field {
			plan = e.plan // the slice the key before named, as is common
		} else if plan = d.cache.get(p.field.elemStruct).elementPlan(); e != nil {
			e.planField, e.plan = p.field, plan
		}
		if len(plan.checks) == 0 {
			continue // a decoder reconfigured while the call runs
		}
		if e == nil {
			if err := grow.charge(1, elementChecksBytes); err != nil {
				return -1, err
			}
			e = acquireElementChecks()
			c.elems = e
		}
		if err := e.element(id, plan, grow); err != nil {
			return -1, err
		}
		last = int(e.last)
		if len(e.elems) == 1 && i == 0 && len(p.hops) == 1 {
			e.list = p.field
		}
		if i+1 < len(steps) {
			e.settle(last, steps[i+1].part, false, values, d.zeroEmpty)
		}
	}
	return last, nil
}

// newElementChecks returns an empty elementChecks.
func newElementChecks() *elementChecks {
	e := new(elementChecks)
	e.elems, e.ids, e.plans, e.rows = e.inlineElems[:0], e.inlineIDs[:0], e.inlinePlans[:0], e.inlineRows[:0]
	return e
}

// elementChecksPool keeps the elementChecks of finished calls for later ones.
// Each is a few hundred bytes, which a call naming a checked element would
// otherwise allocate, or a few thousand after a call that named many.
var elementChecksPool = sync.Pool{New: func() any { return newElementChecks() }}

// acquireElementChecks returns an empty elementChecks.
func acquireElementChecks() *elementChecks {
	e, _ := elementChecksPool.Get().(*elementChecks)
	return e
}

// release returns e, which nothing uses any more, to the pool, or leaves it to
// the collector.
func (e *elementChecks) release() {
	if e.reset() {
		elementChecksPool.Put(e)
	}
}

// reset empties e for another call. It leaves an e with much more than an
// ordinary call needs as it is, and reports that by returning false.
func (e *elementChecks) reset() bool {
	if cap(e.elems) > maxPooledElements || cap(e.rows) > maxPooledElements || cap(e.ids) > maxPooledIDs ||
		cap(e.plans) > len(e.inlinePlans) || e.words != nil || e.index != nil {
		return false
	}
	clear(e.plans)
	clear(e.rows)
	e.elems, e.ids, e.plans, e.rows = e.elems[:0], e.ids[:0], e.plans[:0], e.rows[:0]
	e.last, e.mixed, e.planField, e.plan, e.list, e.inRows = 0, false, nil, nil, nil, 0
	return true
}

// appendElementID appends to id what tells the element with the index in the slice that
// hops lead to apart from the others. That is the field index chain the hops walk from
// the struct they start in, each index plus one, then a zero and the element's index.
//
// An element has this one identity whatever spelling reaches it: in another
// case, through a promoted field or its embedded struct, or with a padded
// index. The struct fields and indexes it names from the destination can be
// read back from it. Those of the elements of a slice ascend with the index.
func appendElementID(id []byte, hops []pathHop, index int) []byte {
	if len(hops) == 1 && len(hops[0].index) == 1 && hops[0].index[0] < 0x7f && index < 0x80 {
		return append(id, byte(hops[0].index[0]+1), 0, byte(index)) // a field of the struct, a small index
	}
	for _, h := range hops {
		for _, x := range h.index {
			if x < 0x7f {
				id = append(id, byte(x+1))
			} else {
				id = binary.AppendUvarint(id, uint64(x)+1) // holds no zero byte
			}
		}
	}
	return appendIndex(append(id, 0), index)
}

// appendIndex appends index to an identity that ends in a zero byte.
func appendIndex(id []byte, index int) []byte {
	if index < 0x80 {
		return append(id, byte(index))
	}
	return append(id, 0x80|byte(index>>8), byte(index)) // maxParserIndex fits
}

// indexOf returns the index that s, the rest of an identity after a zero byte, starts
// with, and how many bytes it takes there.
func indexOf(s string) (index, n int) {
	switch {
	case s == "":
		return 0, 0 // no identity ends so
	case s[0] < 0x80 || len(s) == 1:
		return int(s[0]), 1
	}
	return int(s[0]&0x7f)<<8 | int(s[1]), 2
}

// row returns the place of the element with the index in the same slice as the first
// one. If no key named it before, it is recorded and counted as by element.
func (e *elementChecks) row(index int, grow *growTracker) (int, error) {
	if i := e.findRow(index); i >= 0 {
		return i, nil
	}
	n, first := len(e.elems), &e.elems[0]
	ids := appendIndex(append(e.ids, e.ids[first.id:int(first.id)+e.listLen]...), index)
	ascends := !e.mixed
	if last := len(e.rows) - 1; last >= 0 && int(e.rows[last]) == n {
		ascends = ascends && index > last // the element before is a row too
	} else if ascends {
		ascends = e.idOf(n-1) < string(ids[len(e.ids):])
	}
	if err := e.add(ids, e.plans[first.plan], ascends, grow); err != nil {
		return -1, err
	}
	e.enter(index, n)
	e.inRows = n + 1
	return n, nil
}

// findRow is find for the element with the index in the same slice as the first one.
func (e *elementChecks) findRow(index int) int {
	if index < len(e.rows) && e.rows[index] > 0 {
		return int(e.rows[index]) - 1
	}
	for ; e.inRows < len(e.elems); e.inRows++ {
		if i, ok := e.rowOf(e.idOf(e.inRows)); ok {
			e.enter(i, e.inRows)
		}
	}
	if index < len(e.rows) {
		return int(e.rows[index]) - 1
	}
	return -1
}

// enter stores in rows that element i has the index.
func (e *elementChecks) enter(index, i int) {
	if index >= cap(e.rows) {
		e.rows = append(make([]int32, 0, 1<<bits.Len(uint(index))), e.rows...) //nolint:gosec // G115 - not negative
	}
	if index >= len(e.rows) {
		e.rows = e.rows[:index+1] // the room past the length is all zero
	}
	e.rows[index] = int32(i + 1)
}

// rowOf returns the index of the element whose identity is id, if that is in the same
// slice as the first one.
func (e *elementChecks) rowOf(id string) (index int, ok bool) {
	list := e.idOf(0)[:e.listLen]
	if len(id) <= len(list) || id[:len(list)] != list {
		return 0, false
	}
	index, n := indexOf(id[len(list):])
	return index, len(list)+n == len(id) // and not of a slice in the element
}

// element finds the element whose identity is id, and leaves its place in last.
// If no key named the element before, it is recorded with plan first and counted
// toward grow.
func (e *elementChecks) element(id []byte, plan *elementPlan, grow *growTracker) error {
	n := len(e.elems)
	if last := int(e.last); last < n && e.idOf(last) == string(id) {
		return nil
	}
	// One that comes after all others in ascending order is new.
	ascends := !e.mixed && (n == 0 || e.idOf(n-1) < string(id))
	if !ascends {
		if i := e.find(id); i >= 0 {
			e.last = int32(i)
			return nil
		}
	}
	return e.add(append(e.ids, id...), plan, ascends, grow)
}

// add is element for an element that no key named before. ids is e.ids with the identity
// of the element appended. ascends tells whether all identities ascend, with this one
// after the others, which mixed tells the contrary of.
func (e *elementChecks) add(ids []byte, plan *elementPlan, ascends bool, grow *growTracker) error {
	id := ids[len(e.ids):]
	// The record and its identity, twice over as the slices holding them
	// grow by doubling, an entry of the index and the words past 64 checks.
	words := (len(plan.checks) - 1) >> 6
	cost := 2*(unsafe.Sizeof(elementState{})+uintptr(len(id))+uintptr(words)*8) + elementIndexBytes
	planIndex := -1
	for i, p := range e.plans {
		if p == plan {
			planIndex = i
			break
		}
	}
	if planIndex < 0 {
		cost += 2 * unsafe.Sizeof(plan)
	}
	if err := grow.charge(1, cost); err != nil {
		return err
	}
	if planIndex < 0 {
		planIndex = len(e.plans)
		e.plans = append(e.plans, plan)
	}
	n := len(e.elems)
	e.elems = append(e.elems, elementState{})
	st := &e.elems[n]
	st.id, st.idLen, st.plan, st.more = int32(len(e.ids)), int32(len(id)), int32(planIndex), int32(len(e.words))
	e.ids = ids
	for range words {
		e.words = append(e.words, 0)
	}
	e.last = int32(n)
	e.mixed = !ascends
	if n == 0 {
		if e.listLen = len(id) - 1; id[e.listLen-1] != 0 {
			e.listLen-- // the index takes two bytes
		}
	}
	return nil
}

// provided returns the state of element i that the direct paths of info settle by their
// hits. That is nil if they do not, as when the decoder was reconfigured since a key first
// named the element, whose plan is that of other metadata then.
func (e *elementChecks) provided(i int, info *structMeta) *uint64 {
	st := &e.elems[i]
	if plan := e.plans[st.plan]; !plan.direct || plan.info != info {
		return nil
	}
	return &st.provided
}

// ofRow is provided for the element with the index of the list l. It returns nil if it
// does not know that one.
func (e *elementChecks) ofRow(l *listPath, index int) *uint64 {
	if e == nil || e.list != l.part.field || index >= len(e.rows) || e.rows[index] == 0 {
		return nil
	}
	return e.provided(int(e.rows[index])-1, l.elem.structMeta)
}

// addRow is ofRow for an element that need not have been named before. It returns nil as well
// if the budget has no room for that one, which the next to record it reports.
func (e *elementChecks) addRow(l *listPath, index int, grow *growTracker) *uint64 {
	if provided := e.ofRow(l, index); provided != nil || e == nil || e.list != l.part.field {
		return provided
	}
	i, err := e.row(index, grow)
	if err != nil {
		return nil
	}
	return e.provided(i, l.elem.structMeta)
}

// find returns the place of the element whose identity is id, or -1 if no key named it.
func (e *elementChecks) find(id []byte) int {
	if e.mixed {
		if index, ok := e.rowOf(utils.UnsafeString(id)); ok {
			return e.findRow(index)
		}
	}
	switch {
	case e.mixed && len(e.elems) > indexedElements:
		if e.index == nil {
			e.index = make(map[string]int32, 2*len(e.elems))
		}
		for ; e.indexed < len(e.elems); e.indexed++ {
			e.index[e.idOf(e.indexed)] = int32(e.indexed)
		}
		if i, ok := e.index[string(id)]; ok {
			return int(i)
		}
		return -1
	case e.mixed:
		for i := range e.elems {
			if e.idOf(i) == string(id) {
				return i
			}
		}
		return -1
	}
	if next := int(e.last) + 1; next < len(e.elems) && e.idOf(next) == string(id) {
		return next // the keys go through the same rows again
	}
	i := sort.Search(len(e.elems), func(i int) bool { return e.idOf(i) >= string(id) })
	if i < len(e.elems) && e.idOf(i) == string(id) {
		return i
	}
	return -1
}

// idOf returns the identity of element i. It aliases ids, which only grow, so a
// key of the index made from it stays valid.
func (e *elementChecks) idOf(i int) string {
	st := &e.elems[i]
	return unsafe.String(unsafe.SliceData(e.ids[st.id:]), int(st.idLen))
}

// word returns the word of st that holds check bit, as bit&63.
func (e *elementChecks) word(st *elementState, bit int) *uint64 {
	if bit < 64 {
		return &st.provided
	}
	return &e.words[int(st.more)+(bit-64)>>6]
}

// settle applies values to the checks of element i that a key reaches through
// part, the part that starts in the element. final tells whether that is the
// key's last.
//
// The checks are those of the plan the element was recorded with, which sized its
// words: a decoder reconfigured while the call runs can hand out another. The
// rules are the destination's, see requiredHit.settle. A field's own path has what
// it settles worked out.
func (e *elementChecks) settle(i int, part *pathPart, final bool, values []string, zeroEmpty bool) {
	st := &e.elems[i]
	plan := e.plans[st.plan]
	if final && plan.direct && len(part.hops) == 1 {
		if path := plan.info.ownPath(part.field); path != nil {
			path.settle(&st.provided, values, zeroEmpty)
			return
		}
	}
	for bit := range plan.checks {
		check := &plan.checks[bit]
		if leads, _, whole := hopsLeadTo(part.hops, check.index); leads {
			check.settledBy(whole && final).settle(e.word(st, bit), 1<<(bit&63), values, zeroEmpty)
		}
	}
}

// missing adds to errs the checks that no key provided of each element of dst,
// the destination. It names them by the element and the check's key, as in
// "lines.0.sku". An element can miss every check its struct has, so these
// errors count toward the budget too. Past the budget the rest are left out,
// but never the first one, so the call still returns an error.
//
// An element that was never made is passed over, as nothing is required of one
// that is not there. The key that named it did not get to it. That key was
// either refused as one past the budget, which is an error of its own, or
// dropped as one below a field that cannot be set.
func (e *elementChecks) missing(c *cache, root *structInfo, dst reflect.Value, errs MultiError, grow *growTracker) MultiError {
	for i := range e.elems {
		st := &e.elems[i]
		plan := e.plans[st.plan]
		if plan.all != 0 && st.provided == plan.all {
			continue
		}
		name := ""
		loaded := false
		var elem reflect.Value
		made := func() bool {
			if !loaded {
				elem, loaded = elementMadeValue(dst, e.idOf(i)), true
			}
			return elem.IsValid()
		}
		for bit := range plan.checks {
			if *e.word(st, bit)&(1<<(bit&63)) != 0 {
				// A key the decoder dropped, as its field cannot be set,
				// provides nothing: the check is missing as for any key the
				// decoder could not apply (issue #127).
				if !plan.info.requiredUnexported || !made() || fieldReachable(elem, plan.checks[bit].index, plan.checks[bit].field.whole) {
					continue
				}
			} else if !made() {
				break
			}
			if name == "" {
				name = elementName(c, root, e.idOf(i))
			}
			key := name + "." + plan.checks[bit].key
			if len(errs) > 0 && grow.charge(1, uintptr(len(key))+elementErrorBytes) != nil {
				return errs
			}
			errs = appendError(errs, key, EmptyFieldError{Key: key})
		}
	}
	return errs
}

// elementMade reports whether the element whose identity is id lies in dst, the
// destination. It says no only on finding a nil pointer or a slice too short on
// the way to the element. In any other case, even one an identity should never
// lead to, it says yes and the element is reported, because the required keys
// of an element passed over go unchecked.
func elementMade(dst reflect.Value, id string) bool {
	return elementMadeValue(dst, id).IsValid()
}

// elementMadeValue returns the value of the element whose identity is id in
// dst, or an invalid Value if the element was not made. It dereferences
// pointers at the element, so that its fields can be asked whether the decoder
// can reach them.
func elementMadeValue(dst reflect.Value, id string) reflect.Value {
	v := dst
	for i := 0; i < len(id); {
		if v.Kind() == reflect.Pointer { // to a slice, to an element, or a struct's
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
		}
		if id[i] == 0 { // an index, into the slice the field named last holds
			index, n := indexOf(id[i+1:])
			i += 1 + n
			if v.Kind() != reflect.Slice {
				return v
			}
			if v.Len() <= index {
				return reflect.Value{}
			}
			v = v.Index(index)
			continue
		}
		x, n := uvarint(id[i:])
		i += n
		if v.Kind() != reflect.Struct || x == 0 || x > uint64(v.NumField()) {
			return v
		}
		v = v.Field(int(x - 1))
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

// elementName returns the name errors give the element whose identity, built
// from info's struct, is id. It is the alias of each field on the way, through
// its embedded structs, and each index unpadded. Every spelling of a key thus
// names an element alike, as the destination's required keys name promoted
// fields through their embedded structs.
//
// The way is read from the types, which an identity always fits. A field the
// metadata does not hold, as after a reconfiguration of the decoder while the
// call ran, is named as Go names it.
func elementName(c *cache, info *structInfo, id string) string {
	b := make([]byte, 0, 2*len(id)+8)
	t := info.typ
	for i := 0; i < len(id); {
		if id[i] == 0 { // an index, into the slice the field named last holds
			index, n := indexOf(id[i+1:])
			b = strconv.AppendInt(append(b, '.'), int64(index), 10)
			i += 1 + n
			t = indirectType(t).Elem() // the element, or the pointer to it
			continue
		}
		x, n := uvarint(id[i:])
		i += n
		t = indirectType(t) // through a pointer element, a named pointer or an embedded one
		field := t.Field(int(x - 1))
		name := field.Name
		if f := ownField(c.get(t), int(x-1)); f != nil {
			name = f.alias
		}
		if len(b) > 0 {
			b = append(b, '.')
		}
		b = append(b, name...)
		t = field.Type
	}
	return string(b)
}

// ownField returns the field of info's own struct at index x, or nil if the
// metadata holds none. A field promoted from an embedded struct is not one of
// its own.
func ownField(info *structInfo, x int) *fieldInfo {
	for _, f := range info.fields {
		if len(f.index) == 1 && f.index[0] == x {
			return f
		}
	}
	return nil
}

// uvarint is binary.Uvarint for a string that starts with a varint. It returns
// the value and the number of bytes read.
func uvarint(s string) (uint64, int) {
	var x uint64
	i := 0
	for ; i < len(s) && s[i] >= 0x80; i++ {
		x |= uint64(s[i]&0x7f) << (7 * i)
	}
	if i < len(s) { // the last byte, which has no high bit
		x |= uint64(s[i]) << (7 * i)
		i++
	}
	return x, i
}
