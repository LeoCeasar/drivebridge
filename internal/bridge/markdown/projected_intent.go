package markdown

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// ValidateOverwriteTarget checks that the complete Markdown can be compared
// against a native readback, including readable content outside the XML encoder.
func (codec *Codec) ValidateOverwriteTarget(desired []byte) error {
	_, atoms, err := codec.overwriteProjection(desired)
	if err != nil {
		return err
	}
	// The Markdown transport can upload resources from local paths. This
	// operation has no verified way to replay managed image/media aliases or
	// confirm their identity in the rebuilt document.
	var media func(*xnode) bool
	media = func(n *xnode) bool {
		for _, attr := range n.attrs {
			if attr.Name.Local == "src" || attr.Name.Local == "srcset" {
				return true
			}
		}
		for _, child := range n.kids {
			if media(child) {
				return true
			}
		}
		return false
	}
	for _, a := range atoms {
		if !a.Readable {
			continue
		}
		root, err := oneXML(a.xml)
		if err != nil {
			return err
		}
		if media(root) {
			return &ContentError{"unsupported_content", "overwrite media is not supported"}
		}
	}
	return nil
}

// MatchesOverwriteTarget compares the complete target with a fresh projection.
func (codec *Codec) MatchesOverwriteTarget(desired []byte, current model.DocView) bool {
	fresh, err := codec.decodeCheckpoint(current)
	if err != nil || !sameProjection(fresh, current) {
		return false
	}
	normalized, wanted, err := codec.overwriteProjection(desired)
	if err != nil {
		return false
	}
	return codec.MatchesEncodedIntent(normalized, fresh) ||
		fresh.ProjectionVersion >= 2 && codec.matchesTargetProjection(normalized, wanted, fresh)
}

func (codec *Codec) overwriteProjection(desired []byte) ([]byte, []atom, error) {
	normalized, err := codec.Normalize(desired)
	if err != nil {
		return nil, nil, err
	}
	wanted, err := codec.projectedDocumentAtoms(normalized)
	return normalized, wanted, err
}

func (codec *Codec) projectedDocumentAtoms(source []byte) ([]atom, error) {
	frontEnd, err := yamlFrontMatterEnd(source)
	if err != nil {
		return nil, err
	}
	atoms, err := codec.projectedAtoms(source[frontEnd:])
	if err != nil {
		return nil, err
	}
	if frontEnd > 0 {
		for i := range atoms {
			atoms[i].Start += frontEnd
			atoms[i].End += frontEnd
		}
		front := atom{Block: model.Block{Kind: "pre", End: frontEnd, Hash: yamlFrontMatterHash(source[:frontEnd])}, xml: yamlFrontMatterXML(source[:frontEnd])}
		atoms = append([]atom{front}, atoms...)
	}
	if len(atoms) > 10000 {
		return nil, &ContentError{"merge_complexity", "too many blocks"}
	}
	return atoms, nil
}

func (codec *Codec) matchesTargetProjection(desired []byte, wanted []atom, fresh model.DocView) bool {
	observed, err := codec.projectedDocumentAtoms(fresh.Markdown)
	if err != nil || len(wanted) != len(observed) || len(observed) != len(fresh.Blocks) {
		return false
	}
	for i, actual := range observed {
		native := fresh.Blocks[i]
		if !sameProjectedAtom(actual, wanted[i], fresh.Markdown, desired, native.Readable || native.Opaque) {
			return false
		}
	}
	return true
}

func sameProjectedAtom(a, b atom, left, right []byte, literal bool) bool {
	return a.Kind == b.Kind && a.parent == b.parent && a.Hash == b.Hash &&
		(!literal || bytes.Equal(bytes.TrimSpace(left[a.Start:a.End]), bytes.TrimSpace(right[b.Start:b.End])))
}

// MatchesEncodedIntent compares complete, supported XML semantics. Markdown
// cannot express consecutive/trailing breaks losslessly; readable HTML remains
// a valid display of those blocks without changing older projection snapshots.
func (codec *Codec) MatchesEncodedIntent(intent []byte, remote model.DocView) bool {
	encoded, err := codec.Encode(intent)
	if err != nil {
		return false
	}
	wanted, err := parseXML(encoded)
	if err != nil {
		return false
	}
	actual, err := parseXML(remote.XML)
	if err != nil {
		return false
	}
	if len(actual) > 0 && actual[0].tag == "title" {
		actual = actual[1:]
	}
	if len(wanted) != len(actual) {
		return false
	}
	for i, n := range actual {
		if _, err := xmlMarkdown(n); err != nil {
			return false
		}
		if isYAMLFrontMatterNode(n) != isYAMLFrontMatterNode(wanted[i]) || semanticXML(n) != semanticXML(wanted[i]) {
			return false
		}
	}
	return true
}

// ProjectOperationHash predicts the existing decoder's readback hash rather
// than changing its immutable projection. Only fully supported XML may acquire
// a readable/opaque hash; resource-bearing XML cannot use this compatibility.
func (codec *Codec) ProjectOperationHash(op model.Operation, before model.DocView) (model.Operation, error) {
	var p model.OperationPayload
	if err := json.Unmarshal(op.Payload, &p); err != nil {
		return op, model.ErrUnsupportedContent
	}
	if op.Kind == model.OperationBlockReplaceRange {
		if _, _, _, valid := provedNativeRange(before, op, p); !valid {
			return op, model.ErrUnsupportedContent
		}
		return op, nil
	}
	if p.CreateListLoss != nil {
		if _, _, _, valid := createLossStep(before, op, p); !valid {
			return op, model.ErrUnsupportedContent
		}
		return op, nil
	}
	contextual := p.ContextHash != "" && p.ContextHash == operationContextHash(before, op, p)
	if p.ContextHash != "" && !contextual {
		return op, model.ErrUnsupportedContent
	}
	if p.XML == "" || op.Kind == model.OperationBlockDelete {
		return op, nil
	}
	if contextual && op.Kind == model.OperationBlockReplace {
		if old, _ := nativeTextListTarget(before, op.BlockID); old != nil && validListTextReplacement(old, p) {
			return op, nil
		}
	}
	version := before.ProjectionVersion
	if version == 2 && HasYAMLFrontMatterXML([]byte(p.XML)) {
		version = 3
	}
	projectionXML := p.XML
	// A replacement list item is serialized without its unchanged list wrapper.
	// Decode it in that parent's context, not as an unsupported standalone <li>.
	if op.Kind == model.OperationBlockReplace {
		for _, old := range before.Blocks {
			if old.RemoteID == op.BlockID && strings.HasSuffix(old.Kind, "/li") {
				roots, parseErr := parseXML([]byte(p.XML))
				if parseErr != nil || len(roots) != 1 || roots[0].tag != "li" {
					return op, model.ErrUnsupportedContent
				}
				parent := strings.TrimSuffix(old.Kind, "/li")
				if parent != "ul" && parent != "ol" {
					return op, model.ErrUnsupportedContent
				}
				projectionXML = "<" + parent + ">" + p.XML + "</" + parent + ">"
				break
			}
		}
	}
	view, err := codec.DecodeWithOptions([]byte(projectionXML), "", Options{ProjectionVersion: version})
	if err != nil || len(view.Blocks) != 1 {
		return op, model.ErrUnsupportedContent
	}
	b := view.Blocks[0]
	if !b.Opaque && !b.Readable && !HasYAMLFrontMatterXML([]byte(p.XML)) {
		return op, nil
	}
	if op.Kind == model.OperationBlockReplace {
		topLevel := false
		for _, old := range before.Blocks {
			if old.RemoteID == op.BlockID {
				topLevel = true
				break
			}
		}
		if !topLevel {
			return op, model.ErrUnsupportedContent
		}
		for _, old := range before.Blocks {
			if old.RemoteID != op.BlockID && old.Hash == b.Hash && !contextual {
				return op, model.ErrUnsupportedContent
			}
		}
	}
	roots, err := parseXML([]byte(p.XML))
	if err != nil || len(roots) != 1 {
		return op, model.ErrUnsupportedContent
	}
	if _, err = xmlMarkdown(roots[0]); err != nil {
		return op, model.ErrUnsupportedContent
	}
	p.AfterHash = b.Hash
	if contextual {
		p.ContextHash = operationContextHash(before, op, p)
	}
	op.Payload, err = json.Marshal(p)
	return op, err
}
func MatchesEncodedIntent(intent []byte,
	remote model.DocView) bool {
	return defaultCodec().MatchesEncodedIntent(intent, remote)
}
func ProjectOperationHash(op model.Operation, before model.DocView) (model.Operation, error) {
	return defaultCodec().ProjectOperationHash(op, before)
}
