// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Node is a minimal, order-preserving XML element tree. It is what the
// merge renderer works on: libvirt XML is parsed with RawToken so that
// namespace prefixes, attribute order and unknown elements survive a
// parse/serialize cycle untouched (docs/ARCHITECTURE.md §5.2).
//
// Text is the concatenated character data of the element. Whitespace-only
// text between elements (pretty-printing) is dropped, comments and
// processing instructions too; libvirt strips those anyway.
type Node struct {
	Name  string // qualified as written: "disk", "libosinfo:os", "archmox:guest"
	Attrs []Attr
	Kids  []*Node
	Text  string
}

type Attr struct {
	Name  string
	Value string
}

// ParseXML builds a Node tree from a document.
func ParseXML(doc string) (*Node, error) {
	dec := xml.NewDecoder(strings.NewReader(doc))
	var stack []*Node
	var root *Node
	for {
		tok, err := dec.RawToken()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &Node{Name: qname(t.Name)}
			for _, a := range t.Attr {
				n.Attrs = append(n.Attrs, Attr{Name: qname(a.Name), Value: a.Value})
			}
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("xml: multiple root elements")
				}
				root = n
			} else {
				p := stack[len(stack)-1]
				p.Kids = append(p.Kids, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, errors.New("xml: unexpected end element")
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 {
				continue
			}
			s := string(t)
			if strings.TrimSpace(s) == "" {
				continue
			}
			stack[len(stack)-1].Text += s
		}
	}
	if root == nil {
		return nil, errors.New("xml: empty document")
	}
	if len(stack) != 0 {
		return nil, errors.New("xml: unterminated element")
	}
	return root, nil
}

func qname(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

// String serializes the tree pretty-printed the way libvirt does
// (2-space indentation, single-quoted attributes).
func (n *Node) String() string {
	var b bytes.Buffer
	n.write(&b, 0, true)
	return b.String()
}

// Canonical serializes with sorted attributes, trimmed text and no
// indentation: equal trees give equal strings. Used by tests and by the
// "no-op save must not redefine" check.
func (n *Node) Canonical() string {
	var b bytes.Buffer
	n.write(&b, 0, false)
	return b.String()
}

func (n *Node) write(b *bytes.Buffer, depth int, pretty bool) {
	indent := ""
	if pretty {
		indent = strings.Repeat("  ", depth)
	}
	b.WriteString(indent)
	b.WriteByte('<')
	b.WriteString(n.Name)
	attrs := n.Attrs
	if !pretty {
		attrs = append([]Attr(nil), n.Attrs...)
		sort.SliceStable(attrs, func(i, j int) bool { return attrs[i].Name < attrs[j].Name })
	}
	for _, a := range attrs {
		b.WriteByte(' ')
		b.WriteString(a.Name)
		b.WriteString("='")
		b.WriteString(escapeAttr(a.Value))
		b.WriteByte('\'')
	}
	text := n.Text
	if !pretty {
		text = strings.TrimSpace(text)
	}
	if len(n.Kids) == 0 && text == "" {
		b.WriteString("/>")
		if pretty {
			b.WriteByte('\n')
		}
		return
	}
	b.WriteByte('>')
	if len(n.Kids) == 0 {
		b.WriteString(escapeText(text))
		b.WriteString("</")
		b.WriteString(n.Name)
		b.WriteByte('>')
		if pretty {
			b.WriteByte('\n')
		}
		return
	}
	if text != "" {
		// Mixed content: keep the text before the children (libvirt never
		// produces it, but don't lose it).
		b.WriteString(escapeText(text))
	}
	if pretty {
		b.WriteByte('\n')
	}
	for _, k := range n.Kids {
		k.write(b, depth+1, pretty)
	}
	b.WriteString(indent)
	b.WriteString("</")
	b.WriteString(n.Name)
	b.WriteByte('>')
	if pretty {
		b.WriteByte('\n')
	}
}

func escapeText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func escapeAttr(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "'", "&apos;", "\"", "&quot;", "\n", "&#10;", "\t", "&#9;")
	return r.Replace(s)
}

// ---------------------------------------------------------------- tree helpers

// Clone deep-copies the tree.
func (n *Node) Clone() *Node {
	if n == nil {
		return nil
	}
	c := &Node{Name: n.Name, Text: n.Text}
	c.Attrs = append([]Attr(nil), n.Attrs...)
	for _, k := range n.Kids {
		c.Kids = append(c.Kids, k.Clone())
	}
	return c
}

// Str returns the text of n, or "" when n is nil.
func (n *Node) Str() string {
	if n == nil {
		return ""
	}
	return n.Text
}

// Attr returns an attribute value ("" if absent).
func (n *Node) Attr(name string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.Attrs {
		if a.Name == name {
			return a.Value
		}
	}
	return ""
}

func (n *Node) HasAttr(name string) bool {
	for _, a := range n.Attrs {
		if a.Name == name {
			return true
		}
	}
	return false
}

// SetAttr sets or adds an attribute (keeps position when it exists).
func (n *Node) SetAttr(name, value string) *Node {
	for i := range n.Attrs {
		if n.Attrs[i].Name == name {
			n.Attrs[i].Value = value
			return n
		}
	}
	n.Attrs = append(n.Attrs, Attr{Name: name, Value: value})
	return n
}

func (n *Node) DelAttr(name string) {
	out := n.Attrs[:0]
	for _, a := range n.Attrs {
		if a.Name != name {
			out = append(out, a)
		}
	}
	n.Attrs = out
}

// Child returns the first child element with that name.
func (n *Node) Child(name string) *Node {
	if n == nil {
		return nil
	}
	for _, k := range n.Kids {
		if k.Name == name {
			return k
		}
	}
	return nil
}

// Children returns all children with that name.
func (n *Node) Children(name string) []*Node {
	var out []*Node
	if n == nil {
		return nil
	}
	for _, k := range n.Kids {
		if k.Name == name {
			out = append(out, k)
		}
	}
	return out
}

// Path walks a/b/c and returns the first match or nil.
func (n *Node) Path(path string) *Node {
	cur := n
	for _, p := range strings.Split(path, "/") {
		cur = cur.Child(p)
		if cur == nil {
			return nil
		}
	}
	return cur
}

// Ensure returns the named child, creating it (appended) if missing.
func (n *Node) Ensure(name string) *Node {
	if c := n.Child(name); c != nil {
		return c
	}
	c := &Node{Name: name}
	n.Kids = append(n.Kids, c)
	return c
}

// EnsurePath creates a/b/c as needed.
func (n *Node) EnsurePath(path string) *Node {
	cur := n
	for _, p := range strings.Split(path, "/") {
		cur = cur.Ensure(p)
	}
	return cur
}

// Remove deletes the first child with that name; reports whether it did.
func (n *Node) Remove(name string) bool {
	for i, k := range n.Kids {
		if k.Name == name {
			n.Kids = append(n.Kids[:i], n.Kids[i+1:]...)
			return true
		}
	}
	return false
}

// RemoveAll deletes every child with that name.
func (n *Node) RemoveAll(name string) {
	out := n.Kids[:0]
	for _, k := range n.Kids {
		if k.Name != name {
			out = append(out, k)
		}
	}
	n.Kids = out
}

// RemoveNode deletes the given child (by identity).
func (n *Node) RemoveNode(target *Node) bool {
	for i, k := range n.Kids {
		if k == target {
			n.Kids = append(n.Kids[:i], n.Kids[i+1:]...)
			return true
		}
	}
	return false
}

// Append adds a child and returns it.
func (n *Node) Append(k *Node) *Node {
	n.Kids = append(n.Kids, k)
	return k
}

// InsertAfterLast inserts k after the last child named like any of names,
// or appends when none exists. libvirt accepts any order, but keeping
// devices grouped keeps diffs readable.
func (n *Node) InsertAfterLast(k *Node, names ...string) *Node {
	pos := -1
	for i, c := range n.Kids {
		for _, nm := range names {
			if c.Name == nm {
				pos = i
			}
		}
	}
	if pos < 0 {
		n.Kids = append(n.Kids, k)
		return k
	}
	n.Kids = append(n.Kids[:pos+1], append([]*Node{k}, n.Kids[pos+1:]...)...)
	return k
}

// Replace swaps old for new in place (same position).
func (n *Node) Replace(old, repl *Node) bool {
	for i, k := range n.Kids {
		if k == old {
			n.Kids[i] = repl
			return true
		}
	}
	return false
}

// El is a small constructor for literal trees.
func El(name string, attrs ...string) *Node {
	n := &Node{Name: name}
	for i := 0; i+1 < len(attrs); i += 2 {
		n.Attrs = append(n.Attrs, Attr{Name: attrs[i], Value: attrs[i+1]})
	}
	return n
}

// T sets the text and returns the node.
func (n *Node) T(text string) *Node {
	n.Text = text
	return n
}

// Add appends children and returns the parent.
func (n *Node) Add(kids ...*Node) *Node {
	n.Kids = append(n.Kids, kids...)
	return n
}

// CanonicalEqual reports whether two documents are the same after
// canonicalization.
func CanonicalEqual(a, b string) (bool, error) {
	na, err := ParseXML(a)
	if err != nil {
		return false, err
	}
	nb, err := ParseXML(b)
	if err != nil {
		return false, err
	}
	return na.Canonical() == nb.Canonical(), nil
}
