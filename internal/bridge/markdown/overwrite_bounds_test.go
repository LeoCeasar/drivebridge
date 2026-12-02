package markdown

import (
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestOverwriteUsesBodyBoundsAndVerifiesTitle(t *testing.T) {
	before := model.DocView{XML: []byte(`<title id="title">Original</title><ul><li id="first">before</li></ul><p id="last">after</p>`)}
	start, end, err := OverwriteBounds(before)
	if err != nil || start != "first" || end != "last" {
		t.Fatalf("unexpected body bounds: %q, %q, %v", start, end, err)
	}
	changed := model.DocView{XML: []byte(`<title id="title">Renamed</title><p id="updated">result</p>`)}
	if SameDocumentTitle(before, changed) {
		t.Fatal("a renamed document was accepted as an unchanged title")
	}
	if err := defaultCodec().ValidateOverwriteTarget([]byte(`<img src="./.drivebridge-assets/file.png"/>`)); err == nil {
		t.Fatal("an unresolved local asset would be sent to the Markdown transport")
	}
}
