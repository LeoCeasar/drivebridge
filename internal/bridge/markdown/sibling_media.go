package markdown

import (
	"path"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// CompileSiblingEditsWithMedia adds prepared local images when the complete plan
// can insert them at known sibling boundaries. boundXML and digests are produced
// from the accepted job and current cloud snapshot by the document-media codec.
func (c *Codec) CompileSiblingEditsWithMedia(desired, boundXML []byte, digests map[string]model.BlobID, baseline, current model.DocView, allowTextBatch, allowRange bool) ([]model.Operation, error) {
	if len(boundXML) == 0 || len(digests) == 0 {
		return nil, nil
	}
	if err := validate(desired); err != nil {
		return nil, err
	}
	normalized, err := standaloneImageMarkup(desired)
	if err != nil {
		return nil, err
	}
	return c.compileSiblingEdits(normalized, baseline, current, allowTextBatch, allowRange, boundXML, digests)
}

func bindCompiledImageAtoms(target []siblingAtom, boundXML []byte) bool {
	nodes, err := documentBodyNodes(boundXML)
	if err != nil {
		return false
	}
	var images []*xnode
	for _, n := range nodes {
		if n.tag == "img" {
			images = append(images, n)
		}
	}
	var index int
	for i := range target {
		if target[i].atom.Kind != "img" {
			continue
		}
		if index >= len(images) || target[i].atom.parent != "" {
			return false
		}
		target[i].image = images[index]
		index++
	}
	return index == len(images) && index > 0
}

func compiledImagePath(node *xnode) string {
	if node == nil || node.tag != "img" || node.attr("id") != "" || !node.allowed("path", "caption") || len(node.kids) != 0 {
		return ""
	}
	ref := node.attr("path")
	name, local := strings.CutPrefix(ref, "@./")
	if !local || name == "" || name == "." || name == ".." || path.Base(name) != name || strings.ContainsAny(name, "\\:\x00") {
		return ""
	}
	return ref
}
