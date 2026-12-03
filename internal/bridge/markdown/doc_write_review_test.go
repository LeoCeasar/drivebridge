package markdown

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestObserveCodeInsertDifference(t *testing.T) {
	codec := defaultCodec()
	const base = `<title id="doc">Title</title><p id="left">Before</p><p id="right">After</p>`
	const expected = "<pre><code>first &amp; second\n  \n</code></pre>"
	before, err := codec.Decode([]byte(base), "22", Options{})
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := parseXML([]byte(expected))
	if err != nil {
		t.Fatal(err)
	}
	payload := model.OperationPayload{XML: expected, AfterHash: hashNode("pre", nodes[0])}
	op := model.Operation{Kind: model.OperationBlockInsertAfter, AfterBlockID: "left"}
	payload.ContextHash = operationContextHash(before, op, payload)
	op.Payload, _ = json.Marshal(payload)
	afterXML := strings.Replace(base, "</p>", "</p><pre id=\"added\"><code>first &amp; second\n\n</code></pre>", 1)
	withReadbackDefaults := strings.Replace(afterXML, `<pre id="added">`, `<pre id="added" caption="&#xA;" wrap="false">`, 1)
	for _, tc := range []struct {
		name, xml string
		want      int
	}{
		{"sample", afterXML, 2},
		{"readback display defaults", withReadbackDefaults, 2},
		{"new caption", strings.Replace(withReadbackDefaults, `caption="&#xA;"`, `caption="Example caption"`, 1), 0},
		{"enabled wrapping", strings.Replace(withReadbackDefaults, `wrap="false"`, `wrap="true"`, 1), 0},
		{"nonblank line", strings.Replace(afterXML, "first", "other", 1), 0},
		{"newlines", strings.Replace(afterXML, "\n\n", "\n", 1), 0},
		{"attribute", strings.Replace(afterXML, "<pre ", "<pre lang=\"sh\" ", 1), 0},
		{"other block", strings.Replace(afterXML, "After", "Editor change", 1), 0},
		{"wrong position", base + `<pre id="added"><code>first &amp; second</code></pre>`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after, err := codec.Decode([]byte(tc.xml), "23", Options{})
			if err != nil {
				t.Fatal(err)
			}
			got := codec.ObserveCodeInsertDifference(before, after, op)
			if got.RemovedSpaces != tc.want || tc.want != 0 && (got.BlockID != "added" || got.Line != 2) {
				t.Fatalf("got %+v, want %d removed spaces", got, tc.want)
			}
		})
	}
}

func TestAcceptedCodeInsertIntentMapsWindowsLineEndingsAndRejectsAdjacentMatches(t *testing.T) {
	const fence = "```\necho hello\n  \n```"
	payload, err := json.Marshal(model.OperationPayload{XML: `<pre><code>echo hello<br/>  <br/></code></pre>`})
	if err != nil {
		t.Fatal(err)
	}
	op := model.Operation{Kind: model.OperationBlockInsertAfter, Payload: payload}
	after, err := defaultCodec().Decode([]byte(`<pre id="inserted"><code>echo hello<br/><br/></code></pre>`), "23", Options{})
	if err != nil {
		t.Fatal(err)
	}
	draft := []byte(strings.ReplaceAll("before\n\n"+fence+"\n\nafter\n", "\n", "\r\n"))
	want := "before\n\n```\necho hello\n\n```\n\nafter\n"
	if actual := AcceptedCodeInsertIntent(draft, op, after, "inserted"); string(actual) != want {
		t.Errorf("CRLF draft yielded %q, want %q", actual, want)
	}
	for _, duplicate := range []string{fence + "\n" + fence, fence + "\r\n" + strings.ReplaceAll(fence, "\n", "\r\n")} {
		if actual := AcceptedCodeInsertIntent([]byte(duplicate), op, after, "inserted"); actual != nil {
			t.Errorf("ambiguous adjacent fences yielded %q", actual)
		}
	}
}
