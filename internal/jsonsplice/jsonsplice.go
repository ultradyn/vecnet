// Package jsonsplice changes one member or element of a JSON text and leaves
// every other byte as it was. It edits files that belong to other programs, so
// it refuses a text that is not strict JSON or that repeats a key.
//
// A path step is a string (object member) or an int (array index). An index
// must exist. A function with nothing to do returns src itself.
package jsonsplice

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// SetMember sets the member at path, or replaces the element at a final index.
// Missing objects on the way are added and named in created, as "hooks.Stop";
// the member itself is not named.
func SetMember(src []byte, path []any, value []byte) (out []byte, created []string, err error) {
	if len(path) == 0 {
		return nil, nil, errors.New("the path is empty")
	}
	root, value, added, err := parseBoth(src, value)
	if err != nil {
		return nil, nil, err
	}
	at, missing, err := find(root, path)
	if err != nil {
		return nil, nil, err
	}
	if len(missing) > 0 {
		if created, err = names(path, len(path)-len(missing), len(path)-1); err != nil {
			return nil, nil, err
		}
		out = insert(src, at, member(missing, value))
	} else {
		old, err := decode(src[at.start:at.end])
		if err != nil {
			return nil, nil, err
		}
		if reflect.DeepEqual(old, added) {
			return src, nil, nil
		}
		out = slices.Concat(src[:at.start], value, src[at.end:])
	}
	if err := verify(src, out, path, func(any) any { return added }); err != nil {
		return nil, nil, err
	}
	return out, created, nil
}

// AppendElement adds value at the end of the array at path. A missing array
// and missing objects on the way are added and named in created.
func AppendElement(src []byte, path []any, value []byte) (out []byte, created []string, err error) {
	root, value, added, err := parseBoth(src, value)
	if err != nil {
		return nil, nil, err
	}
	at, missing, err := find(root, path)
	if err != nil {
		return nil, nil, err
	}
	if len(missing) > 0 {
		if created, err = names(path, len(path)-len(missing), len(path)); err != nil {
			return nil, nil, err
		}
		out = insert(src, at, member(missing, slices.Concat([]byte("["), value, []byte("]"))))
	} else {
		if at.kind != '[' {
			return nil, nil, fmt.Errorf("%s is not an array", name(path))
		}
		out = insert(src, at, value)
	}
	err = verify(src, out, path, func(old any) any {
		list, _ := old.([]any)
		return append(list, added)
	})
	if err != nil {
		return nil, nil, err
	}
	return out, created, nil
}

// RemoveMember removes the object member at path, whatever it holds.
func RemoveMember(src []byte, path []any) ([]byte, error) {
	if len(path) == 0 {
		return nil, errors.New("the path is empty")
	}
	parent := path[:len(path)-1]
	key, ok := path[len(path)-1].(string)
	if !ok {
		return nil, fmt.Errorf("%s is not an object member", name(path))
	}
	root, err := parse(src)
	if err != nil {
		return nil, err
	}
	_, missing, err := find(root, path)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return src, nil
	}
	at, _, err := find(root, parent)
	if err != nil {
		return nil, err
	}
	gone := make([]bool, len(at.items))
	gone[at.index(key)] = true
	out := cut(src, at.items, gone)
	err = verify(src, out, parent, func(old any) any {
		delete(old.(map[string]any), key)
		return old
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveElements removes the elements that match from the array at path. match
// gets the bytes of one element, without the white space around it.
func RemoveElements(src []byte, path []any, match func(element []byte) bool) ([]byte, error) {
	root, err := parse(src)
	if err != nil {
		return nil, err
	}
	at, missing, err := find(root, path)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return src, nil
	}
	if at.kind != '[' {
		return nil, fmt.Errorf("%s is not an array", name(path))
	}
	gone := make([]bool, len(at.items))
	for i, it := range at.items {
		gone[i] = match(src[it.start:it.value.end])
	}
	if !slices.Contains(gone, true) {
		return src, nil
	}
	out := cut(src, at.items, gone)
	err = verify(src, out, path, func(old any) any {
		left := []any{}
		for i, element := range old.([]any) {
			if !gone[i] {
				left = append(left, element)
			}
		}
		return left
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Split turns a name from created back into a path: "hooks.Stop" gives
// {"hooks", "Stop"}. A part that is a number is an index.
func Split(created string) []any {
	var path []any
	for part := range strings.SplitSeq(created, ".") {
		if i, err := strconv.Atoi(part); err == nil {
			path = append(path, i)
		} else {
			path = append(path, part)
		}
	}
	return path
}

// name is the reverse of Split, for created and for errors.
func name(path []any) string {
	if len(path) == 0 {
		return "the top level"
	}
	parts := make([]string, len(path))
	for i, step := range path {
		parts[i] = fmt.Sprint(step)
	}
	return strings.Join(parts, ".")
}

// names lists the containers at path[:from+1] to path[:to]. It refuses one that
// Split would not give back, because the caller could not remove it again.
func names(path []any, from, to int) ([]string, error) {
	var created []string
	for i := from; i < to; i++ {
		added := name(path[:i+1])
		if !slices.Equal(Split(added), path[:i+1]) {
			return nil, fmt.Errorf("cannot add %q: a member name in it contains a dot or is a number", added)
		}
		created = append(created, added)
	}
	return created, nil
}

// node is one value: src[start:end], whose first byte is kind.
type node struct {
	start, end int
	kind       byte
	items      []item
}

// item is an element, or a member from its key to the end of its value.
type item struct {
	start int
	key   string
	value node
}

func (n node) index(key string) int {
	return slices.IndexFunc(n.items, func(it item) bool { return it.key == key })
}

// find follows path as far as it exists. It returns the value it reached and
// the steps that are missing below it, which are all member names.
func find(root node, path []any) (at node, missing []any, err error) {
	at = root
	for i, step := range path {
		switch step := step.(type) {
		case string:
			if at.kind != '{' {
				return node{}, nil, fmt.Errorf("%s is not an object", name(path[:i]))
			}
			k := at.index(step)
			if k < 0 {
				for _, below := range path[i+1:] {
					if _, ok := below.(string); !ok {
						return node{}, nil, fmt.Errorf("%s does not exist", name(path[:i+1]))
					}
				}
				return at, path[i:], nil
			}
			at = at.items[k].value
		case int:
			if at.kind != '[' {
				return node{}, nil, fmt.Errorf("%s is not an array", name(path[:i]))
			}
			if step < 0 || step >= len(at.items) {
				return node{}, nil, fmt.Errorf("%s has no element %d", name(path[:i]), step)
			}
			at = at.items[step].value
		default:
			return node{}, nil, fmt.Errorf("path step %v is neither a member name nor an index", step)
		}
	}
	return at, nil, nil
}

// member writes the member steps[0], with value inside objects for the other steps.
func member(steps []any, value []byte) []byte {
	for i, step := range slices.Backward(steps) {
		key, _ := json.Marshal(step) // a string, which always encodes
		value = slices.Concat(key, []byte(":"), value)
		if i > 0 {
			value = slices.Concat([]byte("{"), value, []byte("}"))
		}
	}
	return value
}

// insert puts text at the end of a container, separated as its last two items
// are. After a single item it repeats the white space before that one.
func insert(src []byte, at node, text []byte) []byte {
	pos, separator := at.start+1, []byte(nil)
	if n := len(at.items); n > 0 {
		pos = at.items[n-1].value.end
		if n > 1 {
			separator = src[at.items[n-2].value.end:at.items[n-1].start]
		} else {
			separator = slices.Concat([]byte(","), src[at.start+1:at.items[0].start])
		}
	}
	return slices.Concat(src[:pos], separator, text, src[pos:])
}

// cut removes items, each with the separator before it. Those before the first
// one that stays take the separator after them. If none stays, the white space
// next to the brackets does.
func cut(src []byte, items []item, gone []bool) []byte {
	first := slices.Index(gone, false)
	if first < 0 {
		return slices.Concat(src[:items[0].start], src[items[len(items)-1].value.end:])
	}
	out := bytes.Clone(src[:items[0].start])
	pos := items[first].start
	for i := first + 1; i < len(items); i++ {
		if gone[i] {
			out = append(out, src[pos:items[i-1].value.end]...)
			pos = items[i].value.end
		}
	}
	return append(out, src[pos:]...)
}

// verify parses out again and compares it with src in which change replaced
// the value at path, so that a mistake in here cannot damage the file.
func verify(src, out []byte, path []any, change func(old any) any) error {
	if _, err := parse(out); err != nil {
		return fmt.Errorf("the edit would break the JSON: %w", err)
	}
	want, err := decode(src)
	if err != nil {
		return err
	}
	got, err := decode(out)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(apply(want, path, change), got) {
		return errors.New("the edit would change other values, so it was not made")
	}
	return nil
}

func apply(v any, path []any, change func(old any) any) any {
	if len(path) == 0 {
		return change(v)
	}
	if i, ok := path[0].(int); ok {
		list := v.([]any)
		list[i] = apply(list[i], path[1:], change)
		return list
	}
	object, _ := v.(map[string]any)
	if object == nil {
		object = map[string]any{}
	}
	key := path[0].(string)
	object[key] = apply(object[key], path[1:], change)
	return object
}

// decode keeps numbers as they are written: a float64 would hide a change.
func decode(src []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(src))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return v, err
}

// parseBoth parses src and value, and returns value without the white space
// around it and decoded.
func parseBoth(src, value []byte) (root node, text []byte, decoded any, err error) {
	if root, err = parse(src); err != nil {
		return node{}, nil, nil, err
	}
	v, err := parse(value)
	if err == nil {
		decoded, err = decode(value)
	}
	if err != nil {
		return node{}, nil, nil, fmt.Errorf("the new value: %w", err)
	}
	return root, value[v.start:v.end], decoded, nil
}

func parse(src []byte) (node, error) {
	var raw json.RawMessage
	if err := json.Unmarshal(src, &raw); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return node{}, fmt.Errorf("line %d: %w", line(src, int(syntax.Offset)-1), err)
		}
		return node{}, err
	}
	s := scanner{src: src}
	return s.value()
}

func line(src []byte, pos int) int {
	return 1 + bytes.Count(src[:max(pos, 0)], []byte("\n"))
}

// scanner records where values are. It relies on parse having checked the syntax.
type scanner struct {
	src []byte
	pos int
}

func (s *scanner) value() (node, error) {
	s.skip(" \t\r\n")
	n := node{start: s.pos, kind: s.src[s.pos]}
	switch n.kind {
	case '{', '[':
		s.pos++
		seen := map[string]bool{}
		for {
			s.skip(" \t\r\n,")
			if c := s.src[s.pos]; c == '}' || c == ']' {
				s.pos++
				break
			}
			it := item{start: s.pos}
			if n.kind == '{' {
				s.text()
				if err := json.Unmarshal(s.src[it.start:s.pos], &it.key); err != nil {
					return node{}, err
				}
				if seen[it.key] {
					return node{}, fmt.Errorf("line %d: duplicate key %q", line(s.src, it.start), it.key)
				}
				seen[it.key] = true
				s.skip(" \t\r\n:")
			}
			var err error
			if it.value, err = s.value(); err != nil {
				return node{}, err
			}
			n.items = append(n.items, it)
		}
	case '"':
		s.text()
	default:
		for s.pos < len(s.src) && !strings.ContainsRune(" \t\r\n,]}", rune(s.src[s.pos])) {
			s.pos++
		}
	}
	n.end = s.pos
	return n, nil
}

func (s *scanner) skip(set string) {
	for s.pos < len(s.src) && strings.IndexByte(set, s.src[s.pos]) >= 0 {
		s.pos++
	}
}

// text moves past a string.
func (s *scanner) text() {
	for s.pos++; s.src[s.pos] != '"'; s.pos++ {
		if s.src[s.pos] == '\\' {
			s.pos++
		}
	}
	s.pos++
}
