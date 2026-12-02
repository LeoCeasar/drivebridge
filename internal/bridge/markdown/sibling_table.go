package markdown

import "github.com/rclone/rclone/internal/bridge/model"

func compilePlainTextEdit(before, after *xnode) (model.DocTextEdit, bool) {
	id := before.attr("id")
	oldText, oldOK := compiledPlainText(before)
	newText, newOK := compiledPlainText(after)
	if !oldOK || !newOK || !concreteCompiledID(id) || oldText == newText {
		return model.DocTextEdit{}, false
	}
	return model.DocTextEdit{BlockID: id, Before: oldText, After: newText}, true
}

// Tables with fixed Markdown-compatible geometry can update the existing
// paragraph inside a cell instead of replacing the native table object.
func compiledTableEdits(before, after *xnode) ([]model.DocTextEdit, bool) {
	if _, err := tableMD(before); err != nil {
		return nil, false
	}
	if _, err := tableMD(after); err != nil {
		return nil, false
	}
	columns := func(table *xnode) [][]*xnode {
		var rows [][]*xnode
		for _, section := range elements(table) {
			if section.tag != "colgroup" {
				for _, row := range elements(section) {
					rows = append(rows, elements(row))
				}
			}
		}
		return rows
	}
	oldRows, newRows := columns(before), columns(after)
	if len(oldRows) != len(newRows) {
		return nil, false
	}
	var edits []model.DocTextEdit
	for r, oldRow := range oldRows {
		newRow := newRows[r]
		if len(oldRow) != len(newRow) {
			return nil, false
		}
		for i, oldCell := range oldRow {
			newCell := newRow[i]
			if oldCell.tag != newCell.tag {
				return nil, false
			}
			oldText, newText := elements(oldCell)[0], elements(newCell)[0]
			if semanticXML(oldText) == semanticXML(newText) {
				continue
			}
			edit, ok := compilePlainTextEdit(oldText, newText)
			if !ok {
				return nil, false
			}
			edits = append(edits, edit)
		}
	}
	return edits, len(edits) != 0
}
