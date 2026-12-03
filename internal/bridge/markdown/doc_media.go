package markdown

import (
	"bytes"
	"encoding/xml"
	"path"
	"strconv"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// DocumentImage is a trusted cloud media token or a private staging filename.
// Markdown supplied by the editor is never passed to the CLI as a file path.
type DocumentImage struct {
	Token   string
	Path    string
	Caption string
}

func (c *Codec) DocumentMediaReferences(body []byte) ([]string, error) {
	if !bytes.Contains(body, []byte("![")) && !bytes.Contains(bytes.ToLower(body), []byte("<img")) {
		return nil, nil
	}
	_, refs, err := c.documentMediaTree(body)
	return refs, err
}

func (c *Codec) EncodeDocumentMedia(body []byte, bindings map[string]DocumentImage) ([]byte, error) {
	roots, _, err := c.documentMediaTree(body)
	if err != nil {
		return nil, err
	}
	var render func(*xnode) (string, error)
	render = func(n *xnode) (string, error) {
		if n.tag == "" {
			return esc(n.text), nil
		}
		if n.tag == "img" {
			target, ok := bindings[n.attr("src")]
			if !ok || (target.Path == "") == (target.Token == "") {
				return "", unsupported("document image is unavailable")
			}
			attr := ` src="` + esc(target.Token) + `"`
			if target.Path != "" {
				if path.Base(target.Path) != target.Path || strings.ContainsAny(target.Path, "\\:\x00") {
					return "", unsupported("invalid image staging name")
				}
				attr = ` path="@./` + esc(target.Path) + `"`
			}
			alt := n.attr("alt")
			if alt == "" {
				alt = target.Caption
			}
			if alt != "" {
				attr += ` caption="` + esc(alt) + `"`
			}
			return "<img" + attr + "/>", nil
		}
		var out strings.Builder
		out.WriteString("<" + n.tag)
		for _, attr := range n.attrs {
			out.WriteString(" " + attr.Name.Local + `="` + esc(attr.Value) + `"`)
		}
		if n.tag == "br" || n.tag == "hr" || n.tag == "col" {
			return out.String() + "/>", nil
		}
		out.WriteByte('>')
		for _, child := range n.kids {
			childXML, err := render(child)
			if err != nil {
				return "", err
			}
			out.WriteString(childXML)
		}
		return out.String() + "</" + n.tag + ">", nil
	}
	var out strings.Builder
	for _, node := range roots {
		body, err := render(node)
		if err != nil {
			return nil, err
		}
		out.WriteString(body)
	}
	return []byte(out.String()), nil
}

// ProjectDocumentMedia renders an already bound native intent using the
// baseline's media aliases. It attaches display metadata to a private copy.
func (c *Codec) ProjectDocumentMedia(body []byte, baseline model.DocView) ([]byte, error) {
	nodes, err := parseXML(body)
	if err != nil {
		return nil, err
	}
	assets := make(map[string]model.DocAsset, len(baseline.Assets))
	for _, asset := range baseline.Assets {
		if prior, ok := assets[asset.Token]; ok && prior.Path != asset.Path {
			return nil, unsupported("ambiguous projection image")
		}
		assets[asset.Token] = asset
	}
	var addMetadata func(*xnode) error
	addMetadata = func(n *xnode) error {
		if n.tag == "img" {
			asset, ok := assets[n.attr("src")]
			if !ok {
				return unsupported("document image is unavailable")
			}
			n.attrs = append(n.attrs,
				xml.Attr{Name: xml.Name{Local: "name"}, Value: asset.Name},
				xml.Attr{Name: xml.Name{Local: "mime"}, Value: asset.MIME})
		}
		for _, child := range n.kids {
			if err := addMetadata(child); err != nil {
				return err
			}
		}
		return nil
	}
	var xmlBody strings.Builder
	for _, node := range nodes {
		if err := addMetadata(node); err != nil {
			return nil, err
		}
		xmlBody.WriteString(serializeSimulation(node))
	}
	view, err := c.Decode([]byte(xmlBody.String()), baseline.Revision, Options{
		ProjectionVersion: baseline.ProjectionVersion, SourceURL: baseline.SourceURL,
	})
	return view.Markdown, err
}

func (c *Codec) documentMediaTree(body []byte) ([]*xnode, []string, error) {
	if err := validate(body); err != nil {
		return nil, nil, err
	}
	if front, err := yamlFrontMatterEnd(body); err != nil || front != 0 {
		return nil, nil, unsupported("front matter with document images")
	}
	normalized, err := standaloneImageMarkup(body)
	if err != nil {
		return nil, nil, err
	}
	source, err := c.Normalize(normalized)
	if err != nil {
		return nil, nil, err
	}
	atoms, err := c.projectedDocumentAtoms(source)
	if err != nil {
		return nil, nil, err
	}

	var roots []*xnode
	var wrapper *xnode
	var refs []string
	seen := map[string]bool{}
	for _, atom := range atoms {
		node, err := oneXML(atom.xml)
		if err != nil {
			return nil, nil, err
		}
		if err := inspectMediaNode(node, &refs, seen); err != nil {
			return nil, nil, err
		}
		if atom.parent == "" {
			wrapper = nil
			roots = append(roots, node)
			continue
		}
		if wrapper == nil || wrapper.tag != atom.parent {
			wrapper = &xnode{tag: atom.parent}
			roots = append(roots, wrapper)
		}
		wrapper.kids = append(wrapper.kids, node)
	}
	return roots, refs, nil
}

func standaloneImageMarkup(body []byte) ([]byte, error) {
	// Feishu represents an image as a native block. Accept a standalone
	// Markdown image and readable native HTML, without flattening inline text.
	doc := parser().Parser().Parse(text.NewReader(body))
	var normalized bytes.Buffer
	offset := 0
	err := ast.Walk(doc, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		img, ok := n.(*ast.Image)
		if !ok || !enter {
			return ast.WalkContinue, nil
		}
		para, ok := img.Parent().(*ast.Paragraph)
		if !ok || para.Parent() != doc || para.FirstChild() != img || para.LastChild() != img || para.Lines().Len() != 1 {
			return ast.WalkStop, unsupported("document image must occupy its own paragraph")
		}
		line := para.Lines().At(0)
		if line.Start < offset || line.Stop > len(body) || len(img.Title) != 0 {
			return ast.WalkStop, unsupported("invalid document image")
		}
		normalized.Write(body[offset:line.Start])
		normalized.WriteString(`<img src="` + esc(string(img.Destination)) + `" alt="` + esc(string(img.Text(body))) + `"/>`)
		if line.Stop > line.Start && body[line.Stop-1] == '\n' {
			normalized.WriteByte('\n')
		}
		offset = line.Stop
		return ast.WalkSkipChildren, nil
	})
	if err != nil {
		return nil, err
	}
	normalized.Write(body[offset:])
	return normalized.Bytes(), nil
}

func inspectMediaNode(n *xnode, refs *[]string, seen map[string]bool) error {
	switch n.tag {
	case "", "p", "h1", "h2", "h3", "h4", "h5", "h6", "b", "em", "u", "s", "span", "code",
		"br", "hr", "blockquote", "ul", "ol", "li", "pre", "table", "thead", "tbody", "tr", "td", "th",
		"colgroup", "col", "a", "img":
	default:
		return unsupported("unsupported structure in document with images")
	}
	for i := range n.attrs {
		a := &n.attrs[i]
		allowed := false
		switch n.tag {
		case "img":
			allowed = a.Name.Local == "alt" || a.Name.Local == "src"
		case "a":
			allowed = a.Name.Local == "href" && safeURL(a.Value)
		case "li":
			allowed = a.Name.Local == "seq"
		case "pre":
			allowed = a.Name.Local == "lang"
		case "td", "th":
			allowed = a.Name.Local == "colspan" || a.Name.Local == "rowspan"
		}
		if a.Name.Space != "" || !allowed {
			return unsupported("unsupported attributes in document with images")
		}
		if n.tag == "img" && a.Name.Local == "src" {
			a.Value = strings.TrimPrefix(a.Value, "./")
		}
	}
	if n.tag == "img" {
		ref := n.attr("src")
		if ref == "" || path.IsAbs(ref) || path.Clean(ref) != ref ||
			ref == "." || ref == ".." || strings.HasPrefix(ref, "../") ||
			strings.ContainsAny(ref, "\\:\x00?#") || len(n.kids) != 0 {
			return unsupported("image must reference an available document-relative file")
		}
		if !seen[ref] {
			seen[ref] = true
			*refs = append(*refs, ref)
		}
	}
	for _, child := range n.kids {
		if err := inspectMediaNode(child, refs, seen); err != nil {
			return err
		}
	}
	return nil
}

// VerifyDocumentMedia compares the entire body and each ordered media reference.
// The caller checks media identity with the digest or token from its checkpoint.
func VerifyDocumentMedia(expected, actual []byte, match func(expected, actual string) bool) error {
	return verifyDocumentMedia(expected, actual, match, false, false)
}

// VerifyDocumentReplayMedia checks structural attributes before treating an old
// draft as equivalent. Only a private projection round trip may accommodate a
// newline introduced by rendering a fenced code block.
func VerifyDocumentReplayMedia(expected, actual []byte, match func(expected, actual string) bool, roundTrip bool) error {
	return verifyDocumentMedia(expected, actual, match, true, roundTrip)
}

func verifyDocumentMedia(expected, actual []byte, match func(expected, actual string) bool, checkShape, roundTrip bool) error {
	wantedNodes, err := documentBodyNodes(expected)
	observedNodes, readErr := documentBodyNodes(actual)
	if err != nil || readErr != nil {
		return model.ErrUnknownResult
	}
	if roundTrip {
		var alignCode func(wanted, observed []*xnode)
		alignCode = func(wanted, observed []*xnode) {
			if len(wanted) != len(observed) {
				return
			}
			for i, node := range wanted {
				if node.tag == observed[i].tag {
					alignCode(elements(node), elements(unprojectCode(node, observed[i])))
				}
			}
		}
		alignCode(wantedNodes, observedNodes)
	}
	if checkShape && documentReplayShape(wantedNodes) != documentReplayShape(observedNodes) {
		return model.ErrUnknownResult
	}
	type image struct{ ref, caption string }
	canonical := func(roots []*xnode) (string, []image) {
		var refs []image
		var walk func(*xnode)
		walk = func(n *xnode) {
			if n.tag == "img" {
				ref := n.attr("path")
				if ref == "" {
					ref = n.attr("src")
				}
				caption := n.attr("caption")
				if caption == "" {
					caption = n.attr("alt")
				}
				refs = append(refs, image{ref, strings.TrimRight(caption, "\r\n")})
				n.attrs, n.kids = nil, nil
			}
			for _, child := range n.kids {
				walk(child)
			}
		}
		var xmlBody strings.Builder
		for _, node := range roots {
			walk(node)
			xmlBody.WriteString(semanticXML(node))
		}
		return xmlBody.String(), refs
	}
	wanted, images := canonical(wantedNodes)
	observed, returned := canonical(observedNodes)
	if wanted != observed || len(images) != len(returned) {
		return model.ErrUnknownResult
	}
	for i, image := range images {
		got := returned[i]
		if image.ref == "" || got.ref == "" || image.caption != got.caption || !match(image.ref, got.ref) {
			return model.ErrUnknownResult
		}
	}
	return nil
}

// SameDocumentReplayShape guards structure whose writeback cannot be inferred
// from text alignment, including table spans and explicit list numbering.
func SameDocumentReplayShape(expected, actual []byte) bool {
	a, aErr := documentBodyNodes(expected)
	b, bErr := documentBodyNodes(actual)
	return aErr == nil && bErr == nil && documentReplayShape(a) == documentReplayShape(b)
}

func documentReplayShape(roots []*xnode) string {
	var out strings.Builder
	var walk func(*xnode)
	walk = func(n *xnode) {
		switch n.tag {
		case "ol":
			out.WriteString("\x00ol")
			seq := 0
			for _, item := range elements(n) {
				seq++
				marker := item.attr("seq")
				if marker != "" && marker != "auto" {
					v, err := strconv.Atoi(marker)
					if err != nil || v < 1 {
						out.WriteString("\x00invalid=" + marker)
					} else {
						seq = v
					}
				}
				out.WriteString("\x00" + strconv.Itoa(seq))
			}
		case "td", "th":
			out.WriteString("\x00" + n.tag)
			for _, key := range []string{"colspan", "rowspan"} {
				value := n.attr(key)
				if value == "" {
					value = "1"
				}
				out.WriteString("\x00" + value)
			}
		}
		for _, child := range n.kids {
			walk(child)
		}
	}
	for _, node := range roots {
		walk(node)
	}
	return out.String()
}

func NativeDocumentImageCaptions(body []byte) (map[string]string, error) {
	roots, err := parseXML(body)
	if err != nil {
		return nil, err
	}
	captions := map[string]string{}
	var visit func(*xnode) error
	visit = func(n *xnode) error {
		if n.tag == "img" && n.attr("src") != "" {
			token := n.attr("src")
			caption := strings.TrimRight(n.attr("caption"), "\r\n")
			if existing, ok := captions[token]; ok && existing != caption {
				return unsupported("repeated image has different captions")
			}
			captions[token] = caption
		}
		for _, child := range n.kids {
			if err := visit(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, root := range roots {
		if err := visit(root); err != nil {
			return nil, err
		}
	}
	return captions, nil
}
