package markdown

import (
	"bytes"

	"github.com/rclone/rclone/internal/bridge/model"
)

// OverwriteBounds identifies the outermost body range without including the
// title. Native list wrappers have no ID of their own in the document API.
func OverwriteBounds(view model.DocView) (start, end string, err error) {
	roots, err := parseXML(view.XML)
	if err != nil {
		return "", "", err
	}
	if len(roots) > 0 && roots[0].tag == "title" {
		roots = roots[1:]
	}
	if len(roots) == 0 {
		return "", "", model.ErrUnsupportedContent
	}
	bound := func(n *xnode, last bool) string {
		if id := n.attr("id"); id != "" {
			return id
		}
		if n.tag == "ul" || n.tag == "ol" {
			items := elements(n)
			if len(items) > 0 {
				item := items[0]
				if last {
					item = items[len(items)-1]
				}
				if item.tag == "li" {
					return item.attr("id")
				}
			}
		}
		return ""
	}
	start, end = bound(roots[0], false), bound(roots[len(roots)-1], true)
	if start == "" || end == "" {
		return "", "", model.ErrUnsupportedContent
	}
	return start, end, nil
}

// SameDocumentTitle checks the native title that the Markdown projection omits.
func SameDocumentTitle(before, after model.DocView) bool {
	title := func(view model.DocView) ([]byte, error) {
		roots, err := parseXML(view.XML)
		if err == nil && len(roots) > 0 && roots[0].tag == "title" {
			return roots[0].raw, nil
		}
		return nil, err
	}
	previous, previousErr := title(before)
	current, currentErr := title(after)
	return previousErr == nil && currentErr == nil && bytes.Equal(previous, current)
}
