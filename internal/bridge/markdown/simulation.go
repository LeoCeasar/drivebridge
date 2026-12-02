package markdown

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

type Simulation struct {
	Converged    bool     `json:"converged"`
	Steps        int      `json:"steps"`
	VirtualNodes int      `json:"virtual_nodes"`
	TargetHash   string   `json:"target_hash"`
	Kinds        []string `json:"kinds"`
}

const (
	maxSimulationOperations = 1000
	maxSimulationNodes      = 256
)

func (c *Codec) Simulate(desired []byte, baseline, current model.DocView) (report Simulation, err error) {
	report.Kinds = []string{}
	seenKinds := map[string]bool{}
	seenViews := map[string]bool{}
	report.TargetHash = digest(string(desired))
	for step := 0; step < maxSimulationOperations; step++ {
		if c.Matches(desired, current) {
			report.Converged = true
			return report, nil
		}
		fingerprint := digest(string(current.XML))
		if seenViews[fingerprint] {
			return report, unsupported("simulation cannot converge")
		}
		seenViews[fingerprint] = true
		plan, planErr := c.PlanAI(current.Markdown, desired, baseline, current)
		if planErr != nil {
			return report, planErr
		}
		if plan.ConflictReason != "" {
			return report, unsupported("simulation has no safe plan")
		}
		if len(plan.Operations) == 0 {
			// A readable projection can contain unchanged blocks that the plain
			// encoder cannot recreate. Verify the complete projection after the
			// individual XML operations have passed readback.
			if !plan.Deferred && c.matchesProjectedReadback(desired, current) {
				report.Converged = true
				return report, nil
			}
			return report, unsupported("simulation projection still differs")
		}
		op, planErr := c.ProjectHash(plan.Operations[0], current)
		if planErr != nil {
			return report, planErr
		}
		if !seenKinds[op.Kind] {
			seenKinds[op.Kind] = true
			report.Kinds = append(report.Kinds, op.Kind)
		}
		xmlBody, added, applyErr := simulateOperation(current, op, step)
		if applyErr != nil {
			return report, applyErr
		}
		report.VirtualNodes += added
		if report.VirtualNodes > maxSimulationNodes {
			return report, unsupported("simulation node limit")
		}
		version := current.ProjectionVersion
		if version == 2 && HasYAMLFrontMatterXML(xmlBody) {
			version = 3
		}
		after, decodeErr := c.Decode(xmlBody, current.Revision, Options{ProjectionVersion: version, SourceURL: current.SourceURL, ReferenceMap: current.ReferenceMap})
		if decodeErr != nil {
			return report, decodeErr
		}
		if verifyErr := c.Verify(current, after, op); verifyErr != nil {
			return report, verifyErr
		}
		current = after
		baseline = after
		report.Steps++
	}
	return report, unsupported("simulation operation limit")
}

func (c *Codec) matchesProjectedReadback(desired []byte, current model.DocView) bool {
	if current.ProjectionVersion < 2 {
		return false
	}
	fresh, err := c.Decode(current.XML, current.Revision, Options{ProjectionVersion: current.ProjectionVersion, SourceURL: current.SourceURL, ReferenceMap: current.ReferenceMap})
	if err != nil || !bytes.Equal(fresh.Markdown, current.Markdown) {
		return false
	}
	desired, err = c.Normalize(desired)
	if err != nil {
		return false
	}
	wanted, err := c.projectedAtoms(desired)
	if err != nil {
		return false
	}
	observed, err := c.projectedAtoms(fresh.Markdown)
	if err != nil || len(wanted) != len(observed) || len(observed) != len(fresh.Blocks) {
		return false
	}
	for i, actual := range observed {
		target := wanted[i]
		if actual.Kind != target.Kind || actual.parent != target.parent || actual.Hash != target.Hash {
			return false
		}
		if fresh.Blocks[i].Readable || fresh.Blocks[i].Opaque {
			if !bytes.Equal(bytes.TrimSpace(fresh.Markdown[actual.Start:actual.End]), bytes.TrimSpace(desired[target.Start:target.End])) {
				return false
			}
		}
	}
	return true
}

func simulateOperation(before model.DocView, op model.Operation, step int) ([]byte, int, error) {
	return simulateOperationWithIDs(before, op, false, func(tag string, count int) string {
		if simulatedBlock(tag) {
			return fmt.Sprintf("ai_sim_%d_%d", step, count)
		}
		return ""
	})
}

func simulatedBlock(tag string) bool {
	switch tag {
	case "p", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "li", "table", "blockquote":
		return true
	default:
		return false
	}
}

func simulateOperationWithIDs(before model.DocView, op model.Operation, insertInsideList bool, allocateID func(tag string, count int) string) ([]byte, int, error) {
	var payload model.OperationPayload
	if json.Unmarshal(op.Payload, &payload) != nil {
		return nil, 0, model.ErrUnsupportedContent
	}
	var replacement []byte
	var listKind string
	var listItem []byte
	count := 0
	if op.Kind != model.OperationBlockDelete {
		nodes, err := parseXML([]byte(payload.XML))
		if err != nil {
			return nil, 0, err
		}
		var assign func(*xnode)
		assign = func(n *xnode) {
			if n.attr("id") == "" {
				if id := allocateID(n.tag, count+1); id != "" {
					count++
					n.attrs = append(n.attrs, xml.Attr{Name: xml.Name{Local: "id"}, Value: id})
				}
			}
			for _, child := range n.kids {
				assign(child)
			}
		}
		for _, node := range nodes {
			assign(node)
			replacement = append(replacement, []byte(serializeSimulation(node))...)
		}
		if insertInsideList && op.Kind == model.OperationBlockInsertAfter && len(nodes) == 1 {
			list := nodes[0]
			items := elements(list)
			if (list.tag == "ul" || list.tag == "ol") && len(items) == 1 && items[0].tag == "li" {
				listKind, listItem = list.tag, []byte(serializeSimulation(items[0]))
			}
		}
	}
	if op.Kind == model.OperationBlockReplaceRange {
		start, end, _, valid := provedNativeRange(before, op, payload)
		if !valid {
			return nil, 0, model.ErrUnsupportedContent
		}
		return spliceRange(before.XML, start, end, replacement), count, nil
	}
	if payload.CreateListLoss != nil {
		prefix, suffix, _, valid := createLossStep(before, op, payload)
		if !valid {
			return nil, 0, model.ErrUnsupportedContent
		}
		var out bytes.Buffer
		out.Write(prefix)
		out.Write(replacement)
		out.Write(suffix)
		return out.Bytes(), count, nil
	}
	nodes, err := parseXML(before.XML)
	if err != nil {
		return nil, 0, err
	}
	start, end := -1, -1
	matches := 0
	var walk func([]*xnode, *xnode)
	walk = func(nodes []*xnode, parent *xnode) {
		for _, n := range nodes {
			if n.attr("id") == op.BlockID && op.Kind != model.OperationBlockInsertAfter {
				matches++
				start = n.start
				end = n.end
				if op.Kind == model.OperationBlockDelete && emptyListAfterDelete(n, parent) {
					start, end = parent.start, parent.end
				}
			}
			if n.attr("id") == op.AfterBlockID && op.Kind == model.OperationBlockInsertAfter {
				matches++
				start = n.end
				end = n.end
				if n.tag == "li" && parent != nil && (parent.tag == "ul" || parent.tag == "ol") {
					if listKind == parent.tag {
						replacement = listItem
					} else {
						start, end = parent.end, parent.end
					}
				}
			}
			walk(n.kids, n)
		}
	}
	walk(nodes, nil)
	if op.Kind == model.OperationBlockInsertAfter && op.AfterBlockID == "0" {
		start = 0
		end = 0
		matches = 1
		for _, n := range nodes {
			if n.tag == "title" {
				start = n.end
				end = n.end
				break
			}
		}
	}
	if matches != 1 || start < 0 || end < start || end > len(before.XML) {
		return nil, 0, model.ErrUnsupportedContent
	}
	var out bytes.Buffer
	out.Write(before.XML[:start])
	out.Write(replacement)
	out.Write(before.XML[end:])
	return out.Bytes(), count, nil
}

// Normal mutation serialization intentionally strips remote identities. The
// private simulator must retain its own temporary identities for verification.
func serializeSimulation(n *xnode) string {
	if n.tag == "" {
		return esc(n.text)
	}
	var out strings.Builder
	out.WriteString("<" + n.tag)
	for _, a := range n.attrs {
		out.WriteString(" " + a.Name.Local + "=\"" + esc(a.Value) + "\"")
	}
	if len(n.kids) == 0 && (n.tag == "br" || n.tag == "hr" || n.tag == "col" || n.tag == "img") {
		out.WriteString("/>")
		return out.String()
	}
	out.WriteString(">")
	for _, child := range n.kids {
		out.WriteString(serializeSimulation(child))
	}
	out.WriteString("</" + n.tag + ">")
	return out.String()
}
