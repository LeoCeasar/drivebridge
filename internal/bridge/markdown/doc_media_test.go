package markdown

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestDocumentMediaCompilesReferencesAndVerifiesReadback(t *testing.T) {
	codec := defaultCodec()
	known := ".drivebridge-assets/old.png"
	input := []byte("Before\n\n![new](./images/chart.png)\n\n<img src=\"" + known + "\" alt=\"\"/>\n\nAfter\n")
	refs, err := codec.DocumentMediaReferences(input)
	if err != nil || !reflect.DeepEqual(refs, []string{"images/chart.png", known}) {
		t.Fatalf("unexpected reference list: %v, %v", refs, err)
	}
	bindings := map[string]DocumentImage{"images/chart.png": {Path: "image-a.png"}, known: {Token: "oldToken"}}
	body, err := codec.EncodeDocumentMedia(input, bindings)
	if err != nil || !bytes.Contains(body, []byte(`<img path="@./image-a.png" caption="new"/>`)) ||
		!bytes.Contains(body, []byte(`<img src="oldToken"/>`)) {
		t.Fatalf("unexpected body: %s, %v", body, err)
	}
	after := bytes.NewBufferString(`<title id="doc">Test</title><p id="first">Before</p><img id="new" src="newToken" caption="new"/><img id="old" src="oldToken"/><p id="last">After</p>`)
	match := func(expected, actual string) bool {
		return expected == actual || expected == "@./image-a.png" && actual == "newToken"
	}
	if err := VerifyDocumentMedia(body, after.Bytes(), match); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(after.String(), "oldToken", "anotherToken", 1)
	if err := VerifyDocumentMedia(body, []byte(bad), match); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatalf("substituted image accepted: %v", err)
	}
}

func TestDocumentMediaRejectsPathsOutsideTheDocument(t *testing.T) {
	for _, source := range []string{
		"![x](../secret.png)", "![x](C:/secret.png)", "![x](https://example.test/image.png)",
		`<img path="@./secrets.png"/>`, `<img src="/tmp/x.png"/>`,
	} {
		if refs, err := defaultCodec().DocumentMediaReferences([]byte(source)); err == nil || len(refs) != 0 {
			t.Fatalf("%q did not fail closed: %v, %v", source, refs, err)
		}
	}
}

func TestDocumentImagePatchRequiresUniqueTargetAndPreservedNeighbors(t *testing.T) {
	before := model.DocView{XML: []byte(`<title id="doc">Title</title><p id="a">Before</p><p id="b">After</p>`)}
	target := []byte(`<p>Before</p><img path="@./image-x.png"/><p>After</p>`)
	op, err := PlanDocumentImageStep(target, before)
	if err != nil || op.Kind != model.OperationBlockInsertAfter || op.AfterBlockID != "a" {
		t.Fatalf("missed unique insertion: %+v, %v", op, err)
	}
	after := model.DocView{XML: []byte(`<title id="doc">Title</title><p id="a">Before</p><img id="new" src="imageToken"/><p id="b">After</p>`)}
	if err := VerifyDocumentImageNeighbors(target, before, after, op); err != nil {
		t.Fatal(err)
	}
	after.XML = bytes.Replace(after.XML, []byte(`id="b"`), []byte(`id="changed"`), 1)
	if err := VerifyDocumentImageNeighbors(target, before, after, op); err == nil {
		t.Fatal("neighbor lost its identity")
	}
	before.XML = []byte(`<p id="a">Before</p><img id="b" src="old"/><img id="c" src="old"/><p id="d">After</p>`)
	target = []byte(`<p>Before</p><img src="old"/><p>After</p>`)
	if op, err := PlanDocumentImageStep(target, before); err != nil || op.Kind != "" {
		t.Fatalf("ambiguous deletion should be refused: %+v, %v", op, err)
	}
}
