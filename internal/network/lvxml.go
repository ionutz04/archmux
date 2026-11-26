// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// MetadataNS marks libvirt networks created by archmox. archmox only ever
// redefines, starts, stops or undefines networks carrying this element.
const MetadataNS = "https://archmox.dev/xmlns/network/1"

const metadataElem = `<archmox:network xmlns:archmox="` + MetadataNS + `" created="true"/>`

// xnode is a minimal DOM that round-trips libvirt XML without the
// namespace rewriting of encoding/xml's Marshal (prefixes are kept as
// written, comments and processing instructions are dropped).
type xnode struct {
	Name  string // "prefix:local" or "local"; empty for text nodes
	Attrs []xml.Attr
	Kids  []*xnode
	Text  string
}

var (
	textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	attrEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "'", "&apos;")
)

func writeAttrs(b *bytes.Buffer, attrs []xml.Attr) {
	for _, a := range attrs {
		b.WriteString(" " + a.Name.Local + "='" + attrEscaper.Replace(a.Value) + "'")
	}
}

func rawName(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

func parseXML(s string) (*xnode, error) {
	d := xml.NewDecoder(strings.NewReader(s))
	var stack []*xnode
	var root *xnode
	for {
		tok, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xnode{Name: rawName(t.Name)}
			for _, a := range t.Attr {
				n.Attrs = append(n.Attrs, xml.Attr{Name: xml.Name{Local: rawName(a.Name)}, Value: a.Value})
			}
			if len(stack) > 0 {
				p := stack[len(stack)-1]
				p.Kids = append(p.Kids, n)
			} else if root == nil {
				root = n
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, fmt.Errorf("unbalanced XML")
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				p := stack[len(stack)-1]
				p.Kids = append(p.Kids, &xnode{Text: string(t)})
			}
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, fmt.Errorf("no root element")
	}
	return root, nil
}

func (n *xnode) String() string {
	var b bytes.Buffer
	n.write(&b)
	return b.String()
}

func (n *xnode) write(b *bytes.Buffer) {
	if n.Name == "" {
		b.WriteString(textEscaper.Replace(n.Text))
		return
	}
	b.WriteString("<" + n.Name)
	writeAttrs(b, n.Attrs)
	if len(n.Kids) == 0 {
		b.WriteString("/>")
		return
	}
	b.WriteString(">")
	for _, k := range n.Kids {
		k.write(b)
	}
	b.WriteString("</" + n.Name + ">")
}

func (n *xnode) attr(name string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func (n *xnode) setAttr(name, val string) {
	for i, a := range n.Attrs {
		if a.Name.Local == name {
			n.Attrs[i].Value = val
			return
		}
	}
	n.Attrs = append(n.Attrs, xml.Attr{Name: xml.Name{Local: name}, Value: val})
}

func (n *xnode) delAttr(name string) {
	out := n.Attrs[:0]
	for _, a := range n.Attrs {
		if a.Name.Local != name {
			out = append(out, a)
		}
	}
	n.Attrs = out
}

func (n *xnode) child(name string) *xnode {
	for _, k := range n.Kids {
		if k.Name == name {
			return k
		}
	}
	return nil
}

func (n *xnode) children(name string) []*xnode {
	var out []*xnode
	for _, k := range n.Kids {
		if k.Name == name {
			out = append(out, k)
		}
	}
	return out
}

func (n *xnode) remove(c *xnode) {
	for i, k := range n.Kids {
		if k == c {
			n.Kids = append(n.Kids[:i], n.Kids[i+1:]...)
			// drop the whitespace text node before it, if any
			if i > 0 && n.Kids[i-1].Name == "" && strings.TrimSpace(n.Kids[i-1].Text) == "" {
				n.Kids = append(n.Kids[:i-1], n.Kids[i:]...)
			}
			return
		}
	}
}

// insertAfter inserts c after the first child named one of after (or at the end).
func (n *xnode) insertAfter(c *xnode, after ...string) {
	pos := -1
	for i, k := range n.Kids {
		for _, a := range after {
			if k.Name == a {
				pos = i
			}
		}
	}
	if pos < 0 {
		n.Kids = append(n.Kids, c)
		return
	}
	n.Kids = append(n.Kids[:pos+1], append([]*xnode{c}, n.Kids[pos+1:]...)...)
}

func el(name string, attrs ...string) *xnode {
	n := &xnode{Name: name}
	for i := 0; i+1 < len(attrs); i += 2 {
		n.setAttr(attrs[i], attrs[i+1])
	}
	return n
}

// ParseLibvirtNetwork extracts the modelled fields of a libvirt network XML.
func ParseLibvirtNetwork(x string) (*api.LibvirtNetwork, bool, error) {
	root, err := parseXML(x)
	if err != nil {
		return nil, false, err
	}
	if root.Name != "network" {
		return nil, false, fmt.Errorf("not a libvirt network XML (root %q)", root.Name)
	}
	lv := &api.LibvirtNetwork{Forward: "isolated"}
	text := func(n *xnode) string {
		if n == nil {
			return ""
		}
		var s string
		for _, k := range n.Kids {
			s += k.Text
		}
		return strings.TrimSpace(s)
	}
	lv.Name = text(root.child("name"))
	lv.UUID = text(root.child("uuid"))
	if f := root.child("forward"); f != nil {
		lv.Forward = f.attr("mode")
		if lv.Forward == "" {
			lv.Forward = "nat"
		}
	}
	if b := root.child("bridge"); b != nil {
		lv.Bridge = b.attr("name")
	}
	if ip := firstIPv4(root); ip != nil {
		lv.CIDR = ipCIDR(ip)
		if d := ip.child("dhcp"); d != nil {
			if r := d.child("range"); r != nil {
				lv.DHCPRange = []string{r.attr("start"), r.attr("end")}
			}
		}
	}
	created := false
	if md := root.child("metadata"); md != nil {
		for _, k := range md.Kids {
			if strings.HasSuffix(k.Name, ":network") || k.Name == "network" {
				for _, a := range k.Attrs {
					if strings.HasPrefix(a.Name.Local, "xmlns") && a.Value == MetadataNS {
						created = true
					}
				}
			}
		}
	}
	return lv, created, nil
}

func firstIPv4(root *xnode) *xnode {
	for _, ip := range root.children("ip") {
		if fam := ip.attr("family"); fam == "" || fam == "ipv4" {
			return ip
		}
	}
	return nil
}

func ipCIDR(ip *xnode) string {
	addr := ip.attr("address")
	if p := ip.attr("prefix"); p != "" {
		return addr + "/" + p
	}
	if m := ip.attr("netmask"); m != "" {
		if mip := net.ParseIP(m).To4(); mip != nil {
			ones, _ := net.IPMask(mip).Size()
			return addr + "/" + strconv.Itoa(ones)
		}
	}
	return addr
}

// RenderLibvirtNetwork builds the XML of a new archmox-created network.
func RenderLibvirtNetwork(name string, lv api.LibvirtNetwork) string {
	root := el("network")
	root.Kids = append(root.Kids, &xnode{Name: "name", Kids: []*xnode{{Text: name}}})
	md, _ := parseXML(metadataElem)
	root.Kids = append(root.Kids, &xnode{Name: "metadata", Kids: []*xnode{md}})
	n, _ := parseXML(mergeLibvirtNetwork(root, lv).String())
	return indentXML(n)
}

// MergeLibvirtNetwork applies the modelled fields of lv onto base and keeps
// everything else (DNS, routes, port groups, IPv6, NAT ranges ...).
func MergeLibvirtNetwork(base string, lv api.LibvirtNetwork) (string, error) {
	root, err := parseXML(base)
	if err != nil {
		return "", err
	}
	if root.Name != "network" {
		return "", fmt.Errorf("not a libvirt network XML")
	}
	return mergeLibvirtNetwork(root, lv).String(), nil
}

func mergeLibvirtNetwork(root *xnode, lv api.LibvirtNetwork) *xnode {
	// forward
	f := root.child("forward")
	switch {
	case lv.Forward == "isolated" || lv.Forward == "":
		if f != nil {
			root.remove(f)
		}
	case f == nil:
		root.insertAfter(el("forward", "mode", lv.Forward), "metadata", "uuid", "name")
	case f.attr("mode") != lv.Forward && !(f.attr("mode") == "" && lv.Forward == "nat"):
		f.setAttr("mode", lv.Forward)
		f.Kids = nil
	}
	// bridge
	if lv.Bridge != "" {
		b := root.child("bridge")
		if b == nil {
			b = el("bridge", "name", lv.Bridge, "stp", "on", "delay", "0")
			root.insertAfter(b, "forward", "metadata", "uuid", "name")
		} else {
			b.setAttr("name", lv.Bridge)
		}
	}
	// IPv4 address and DHCP range
	ip := firstIPv4(root)
	if lv.CIDR == "" {
		if ip != nil {
			root.remove(ip)
		}
		return root
	}
	addr, n, err := net.ParseCIDR(lv.CIDR)
	if err != nil {
		return root
	}
	ones, _ := n.Mask.Size()
	if ip == nil {
		ip = el("ip")
		root.insertAfter(ip, "mac", "domain", "dns", "bridge", "forward")
	}
	if ip.attr("address") != addr.String() || ipCIDR(ip) != lv.CIDR {
		ip.setAttr("address", addr.String())
		ip.delAttr("netmask")
		ip.setAttr("prefix", strconv.Itoa(ones))
	}
	d := ip.child("dhcp")
	if len(lv.DHCPRange) == 2 {
		if d == nil {
			d = el("dhcp")
			ip.Kids = append(ip.Kids, d)
		}
		r := d.child("range")
		if r == nil {
			r = el("range")
			d.Kids = append([]*xnode{r}, d.Kids...)
		}
		r.setAttr("start", lv.DHCPRange[0])
		r.setAttr("end", lv.DHCPRange[1])
	} else if d != nil && lv.DHCPRange != nil {
		ip.remove(d) // explicit empty range clears DHCP
	}
	return root
}

// indentXML pretty-prints a freshly built tree (2 spaces), for new networks.
func indentXML(n *xnode) string {
	var b bytes.Buffer
	var walk func(n *xnode, depth int)
	walk = func(n *xnode, depth int) {
		pad := strings.Repeat("  ", depth)
		var elems []*xnode
		text := ""
		for _, k := range n.Kids {
			if k.Name != "" {
				elems = append(elems, k)
			} else {
				text += k.Text
			}
		}
		b.WriteString(pad + "<" + n.Name)
		writeAttrs(&b, n.Attrs)
		switch {
		case len(elems) == 0 && strings.TrimSpace(text) == "":
			b.WriteString("/>\n")
		case len(elems) == 0:
			b.WriteString(">")
			b.WriteString(textEscaper.Replace(strings.TrimSpace(text)))
			b.WriteString("</" + n.Name + ">\n")
		default:
			b.WriteString(">\n")
			for _, k := range elems {
				walk(k, depth+1)
			}
			b.WriteString(pad + "</" + n.Name + ">\n")
		}
	}
	walk(n, 0)
	return b.String()
}
