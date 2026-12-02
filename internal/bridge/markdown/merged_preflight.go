package markdown

import (
	"bytes"
	"strconv"

	"github.com/rclone/rclone/internal/bridge/model"
)

// PreflightMerged checks that the ordinary sync planner can execute every step
// against private XML and converge on the complete merged document.
func (c *Codec) PreflightMerged(desired []byte, baseline, current model.DocView, rangeAllowed bool) (Simulation, error) {
	report := Simulation{TargetHash: digest(string(desired)), Kinds: []string{}}
	initial := current
	allocateID, err := preflightIDs(current.XML)
	if err != nil {
		return report, unsupported("preflight document XML")
	}
	normalized, err := c.Normalize(desired)
	if err != nil {
		return report, err
	}
	target := desired
	seen := map[string]bool{}
	seenKinds := map[string]bool{}
	for {
		plan, err := c.PlanMerged(target, baseline, current)
		// After a write, sync checks the journaled target for exact encoded intent.
		// Its native XML can match even when the displayed spelling differs.
		if report.Steps > 0 && c.Matches(target, current) {
			plan, err = model.MergeResult{}, nil
		}
		if err != nil {
			return report, err
		}
		if rangeAllowed && (plan.ConflictReason == "ambiguous_mapping" || plan.ConflictReason == "unsupported_content") {
			rangePlan, err := c.PlanUnchangedRange(target, baseline, current)
			if err == nil && len(rangePlan.Operations) != 0 {
				plan = rangePlan
			}
		}
		if plan.ConflictReason != "" {
			return report, c.ExplainPlanFailure(desired, initial, plan.ConflictReason)
		}
		if len(plan.Operations) == 0 {
			// The native projection must reproduce the original target even if
			// an intermediate plan chose a different Markdown representation.
			fresh, err := c.decodeCheckpoint(current)
			if !plan.Deferred && err == nil && sameProjection(fresh, current) && c.matchesPreflightProjection(normalized, current) {
				report.Converged = true
				return report, nil
			}
			return report, unsupported("preflight projection still differs")
		}
		if report.Steps >= maxSimulationOperations {
			return report, unsupported("preflight operation limit")
		}
		fingerprint := digest(string(current.XML))
		if seen[fingerprint] {
			return report, unsupported("preflight cannot converge")
		}
		seen[fingerprint] = true

		op, err := c.ProjectHash(plan.Operations[0], current)
		if err != nil {
			return report, err
		}
		xmlBody, added, err := simulateOperationWithIDs(current, op, true, allocateID)
		if err != nil {
			return report, unsupported("preflight cannot apply planned block operation")
		}
		report.VirtualNodes += added
		if report.VirtualNodes > maxSimulationNodes {
			return report, unsupported("preflight node limit")
		}
		version := current.ProjectionVersion
		if version == 2 && HasYAMLFrontMatterXML(xmlBody) {
			version = 3
		}
		revision, _ := strconv.ParseUint(current.Revision, 10, 64)
		after, err := c.Decode(xmlBody, strconv.FormatUint(max(1, revision+1), 10), Options{ProjectionVersion: version, SourceURL: current.SourceURL, ReferenceMap: current.ReferenceMap})
		if err != nil || c.Verify(current, after, op) != nil {
			return report, unsupported("preflight cannot verify planned block operation")
		}
		if !seenKinds[op.Kind] {
			seenKinds[op.Kind] = true
			report.Kinds = append(report.Kinds, op.Kind)
		}
		report.Steps++
		baseline, current = after, after
		target = plan.Markdown
	}
}

func (c *Codec) matchesPreflightProjection(desired []byte, current model.DocView) bool {
	if bytes.Equal(desired, current.Markdown) || c.Matches(desired, current) {
		return true
	}
	wanted, err := c.projectedDocumentAtoms(desired)
	if err != nil {
		return false
	}
	observed, err := c.projectedDocumentAtoms(current.Markdown)
	if err != nil || len(wanted) != len(observed) || len(observed) != len(current.Blocks) {
		return false
	}
	for i, a := range observed {
		b := wanted[i]
		if !sameProjectedAtom(a, b, current.Markdown, desired, false) {
			return false
		}
		if current.Blocks[i].Opaque || current.Blocks[i].Readable {
			if !samePreflightRichMarkup(current.Markdown[a.Start:a.End], desired[b.Start:b.End]) {
				return false
			}
		}
	}
	return true
}

func samePreflightRichMarkup(a, b []byte) bool {
	a, b = bytes.TrimSpace(a), bytes.TrimSpace(b)
	if bytes.Equal(a, b) {
		return true
	}
	left, leftErr := parseXML(a)
	right, rightErr := parseXML(b)
	if leftErr != nil || rightErr != nil || len(left) != 1 || len(right) != 1 {
		return false
	}
	// Editors can spell an unchanged, managed resource path with a leading "./".
	normalizeLocalAssetAliases(left[0])
	normalizeLocalAssetAliases(right[0])
	return serializeSimulation(left[0]) == serializeSimulation(right[0])
}

func preflightIDs(source []byte) (func(string, int) string, error) {
	roots, err := parseXML(source)
	if err != nil {
		return nil, err
	}
	reserved := map[string]bool{}
	var collect func([]*xnode)
	collect = func(nodes []*xnode) {
		for _, n := range nodes {
			if id := n.attr("id"); id != "" {
				reserved[id] = true
			}
			collect(n.kids)
		}
	}
	collect(roots)
	var next int
	return func(tag string, _ int) string {
		if !simulatedBlock(tag) && tag != "hr" {
			return ""
		}
		for {
			next++
			id := "preflight_" + strconv.Itoa(next)
			if !reserved[id] {
				return id
			}
		}
	}, nil
}
