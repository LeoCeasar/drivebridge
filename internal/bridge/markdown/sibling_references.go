package markdown

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// Apply the guard before trying the older planner as well, since a visible
// inbound reference must not become a destructive replacement on that route.
func hasCompiledProtectedReferences(refs json.RawMessage, nodes []*xnode, ops []model.Operation) bool {
	ids := make(map[string]bool)
	for _, op := range ops {
		var payload model.OperationPayload
		if json.Unmarshal(op.Payload, &payload) != nil {
			return true
		}
		for _, id := range payload.DocSiblingIDs {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return false
	}
	referenced := func(value string) bool {
		if ids[value] {
			return true
		}
		if !strings.Contains(value, "#") {
			return false
		}
		link, err := url.Parse(value)
		return err == nil && ids[link.Fragment]
	}
	if len(refs) != 0 {
		dec := json.NewDecoder(bytes.NewReader(refs))
		for {
			token, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return true
			}
			if value, ok := token.(string); ok && referenced(value) {
				return true
			}
		}
	}
	var walk func([]*xnode) bool
	walk = func(nodes []*xnode) bool {
		for _, node := range nodes {
			if referenced(node.attr("href")) || walk(node.kids) {
				return true
			}
		}
		return false
	}
	return walk(nodes)
}
