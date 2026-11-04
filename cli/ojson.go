package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// node is a JSON value that keeps object key order, so editing a settings file
// leaves the user's layout of keys alone.
type node struct {
	keys   []string
	vals   map[string]*node
	arr    []*node
	scalar json.RawMessage // set for strings, numbers, bools and null
	isArr  bool
}

func newObj() *node { return &node{vals: map[string]*node{}} }

func (n *node) isObj() bool { return n.vals != nil }

func (n *node) get(k string) *node {
	if !n.isObj() {
		return nil
	}
	return n.vals[k]
}

func (n *node) set(k string, v *node) {
	if _, ok := n.vals[k]; !ok {
		n.keys = append(n.keys, k)
	}
	n.vals[k] = v
}

func (n *node) del(k string) {
	if _, ok := n.vals[k]; !ok {
		return
	}
	delete(n.vals, k)
	for i, key := range n.keys {
		if key == k {
			n.keys = append(n.keys[:i], n.keys[i+1:]...)
			break
		}
	}
}

func (n *node) str() string {
	var s string
	json.Unmarshal(n.scalar, &s)
	return s
}

// rawJSON encodes v without HTML escaping, so "a > b" stays readable in settings files.
func rawJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func strNode(s string) *node {
	b := rawJSON(s)
	return &node{scalar: b}
}

func numNode(i int) *node { return &node{scalar: json.RawMessage(fmt.Sprint(i))} }

func parseJSON(data []byte) (*node, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	n, err := readNode(dec, 1)
	if err != nil {
		return nil, jsonPosErr(data, dec, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, jsonPosErr(data, dec, errors.New("extra text after the end of the JSON value"))
	}
	return n, nil
}

// maxJSONDepth bounds readNode's recursion: a settings file of nothing but brackets would
// otherwise take hundreds of MB of stack.
const maxJSONDepth = 64

// readNode reads one value at depth, the top level being 1.
func readNode(dec *json.Decoder, depth int) (*node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if depth > maxJSONDepth {
			return nil, fmt.Errorf("it nests more than %d deep", maxJSONDepth)
		}
		switch t {
		case '{':
			n := newObj()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := readNode(dec, depth+1)
				if err != nil {
					return nil, err
				}
				n.set(kt.(string), v)
			}
			_, err := dec.Token()
			return n, err
		case '[':
			n := &node{isArr: true}
			for dec.More() {
				v, err := readNode(dec, depth+1)
				if err != nil {
					return nil, err
				}
				n.arr = append(n.arr, v)
			}
			_, err := dec.Token()
			return n, err
		}
		return nil, fmt.Errorf("unexpected %v", t)
	default:
		return &node{scalar: rawJSON(t)}, nil
	}
}

func jsonPosErr(data []byte, dec *json.Decoder, err error) error {
	off := dec.InputOffset()
	var se *json.SyntaxError
	if errors.As(err, &se) {
		off = se.Offset
	}
	if off > int64(len(data)) {
		off = int64(len(data))
	}
	line := bytes.Count(data[:off], []byte("\n")) + 1
	col := int(off) - bytes.LastIndexByte(data[:off], '\n')
	return fmt.Errorf("Line %d, column %d: %v", line, col, err)
}

func (n *node) marshal() []byte {
	var b strings.Builder
	n.write(&b, "")
	b.WriteString("\n")
	return []byte(b.String())
}

func (n *node) write(b *strings.Builder, ind string) {
	switch {
	case n.isObj():
		if len(n.keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, k := range n.keys {
			kb := rawJSON(k)
			b.WriteString(ind + "  " + string(kb) + ": ")
			n.vals[k].write(b, ind+"  ")
			if i < len(n.keys)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString(ind + "}")
	case n.isArr:
		if len(n.arr) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[\n")
		for i, v := range n.arr {
			b.WriteString(ind + "  ")
			v.write(b, ind+"  ")
			if i < len(n.arr)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString(ind + "]")
	default:
		b.Write(n.scalar)
	}
}
