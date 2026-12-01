package markdown

import (
	"encoding/xml"
	"strconv"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// These normalizations describe presentation added by the importer. Existing
// cloud XML is preserved byte-for-byte by the subsequent insertion verifier.
func createImportNode(n *xnode) *xnode {
	if n.tag == "" {
		return &xnode{text: n.text}
	}
	out := &xnode{tag: n.tag}
	for _, attr := range n.attrs {
		if attr.Name.Space != "" {
			return nil
		}
		switch {
		case attr.Name.Local == "id":
		case n.tag == "li" && attr.Name.Local == "seq-marker" && importedListMarker(n.attr("seq"), attr.Value):
		case n.tag == "pre" && attr.Name.Local == "wrap" && (attr.Value == "true" || attr.Value == "false"):
		case n.tag == "pre" && attr.Name.Local == "caption":
			// YAML front matter uses its embedded code marker, which remains in the comparison.
		case (n.tag == "td" || n.tag == "th") && attr.Name.Local == "vertical-align" && attr.Value == "top":
		case attr.Name.Local == "align" && attr.Value == "left":
		default:
			out.attrs = append(out.attrs, attr)
		}
	}
	children := n.kids
	if n.tag == "li" {
		children = explicitListParagraph(children)
	}
	for _, child := range children {
		if n.tag == "table" && child.tag == "colgroup" && importColumnWidths(child) {
			continue
		}
		if child.tag == "" && strings.TrimSpace(child.text) == "" {
			switch n.tag {
			case "ol", "ul", "table", "thead", "tbody", "tr", "th", "td":
				continue
			}
		}
		canonical := createImportNode(child)
		if canonical == nil {
			return nil
		}
		if len(out.kids) > 0 {
			last := out.kids[len(out.kids)-1]
			if canonical.tag == "" && last.tag == "" {
				last.text += canonical.text
				continue
			}
			if (canonical.tag == "b" || canonical.tag == "i") && canonical.tag == last.tag && len(last.attrs) == 0 && len(canonical.attrs) == 0 {
				last.kids = append(last.kids, canonical.kids...)
				continue
			}
		}
		out.kids = append(out.kids, canonical)
	}
	return out
}

func importedListMarker(seq, marker string) bool {
	if _, err := strconv.ParseUint(seq, 10, 64); err != nil {
		return false
	}
	marker = strings.TrimSpace(marker)
	return marker == "." || marker == ")" || marker == seq+"." || marker == seq+")" || marker == "%1."
}

func importColumnWidths(group *xnode) bool {
	if len(group.attrs) != 0 || !whitespaceOnly(group) || len(elements(group)) == 0 {
		return false
	}
	for _, col := range elements(group) {
		if col.tag != "col" || len(col.attrs) != 1 || col.attrs[0].Name != (xml.Name{Local: "width"}) || len(col.kids) != 0 {
			return false
		}
		if size, err := strconv.Atoi(col.attr("width")); err != nil || size < 1 {
			return false
		}
	}
	return true
}

// MatchesCreateListRepair verifies the final document after the executor has
// verified every insertion against the preceding full native document.
func (c *Codec) MatchesCreateListRepair(desired []byte, actual model.DocView) bool {
	if c.Matches(desired, actual) {
		return true
	}
	encoded, err := c.Encode(desired)
	if err != nil {
		return false
	}
	want, have := createImportBodies(encoded, actual.XML)
	if len(want) == 0 {
		return false
	}
	for i, left := range want {
		if !sameCreateImportNode(left, have[i]) {
			return false
		}
	}
	return true
}

func sameCreateImportNode(left, right *xnode) bool {
	a, b := createImportNode(left), createImportNode(right)
	return a != nil && b != nil && opaqueSemantic(a) == opaqueSemantic(b)
}

func createImportBodies(expected, observed []byte) (want, have []*xnode) {
	want, err := parseXML(expected)
	if err != nil {
		return nil, nil
	}
	have, err = parseXML(observed)
	if err != nil {
		return nil, nil
	}
	if len(have) > 0 && have[0].tag == "title" {
		have = have[1:]
	}
	if len(want) != len(have) {
		return nil, nil
	}
	return want, have
}

func proveCreateListLossTree(expected, observed []byte, missing map[string]string) []CreateLossInsertion {
	want, have := createImportBodies(expected, observed)
	var insertions []CreateLossInsertion
	for i, left := range want {
		right := have[i]
		if !sameCreateImportNode(left, right) {
			return nil
		}
		if left.tag != "ol" {
			continue
		}
		items, observedItems := elements(left), elements(right)
		if len(items) != len(observedItems) {
			return nil
		}
		for n, item := range items {
			paragraphs, ok := missing[item.attr("id")]
			if !ok {
				continue
			}
			after := observedItems[n].attr("id")
			if after == "" {
				return nil
			}
			next := ""
			if n+1 < len(observedItems) {
				next = observedItems[n+1].attr("id")
			} else if i+1 < len(have) {
				next = firstCreateListBoundary(have[i+1])
			}
			if next == "" && (n+1 < len(observedItems) || i+1 < len(have)) {
				return nil
			}
			children := elements(observedItems[n])
			if len(children) == 0 || !createListParagraphBoundary(children[len(children)-1].tag) {
				return nil
			}
			insertions = append(insertions, CreateLossInsertion{
				AfterID: after, NextID: next, ParagraphXML: paragraphs,
				AfterTable: children[len(children)-1].tag == "table",
			})
		}
	}
	return insertions
}

func firstCreateListBoundary(n *xnode) string {
	if n.tag == "ol" || n.tag == "ul" {
		items := elements(n)
		if len(items) != 0 {
			return items[0].attr("id")
		}
	}
	return n.attr("id")
}
