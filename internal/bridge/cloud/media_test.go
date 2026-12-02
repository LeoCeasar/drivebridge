package cloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
)

func TestOpenDocMediaIdentityPreflightAndCanonicalErrors(t *testing.T) {
	c, err := New(managed(t, "must-not-run"), Options{CheckIdentity: func(context.Context) error { return model.ErrIdentityChanged }})
	if err != nil {
		t.Fatal(err)
	}
	if rc, err := c.OpenDocMedia(context.Background(), "imageToken"); rc != nil || !errors.Is(err, ErrNotDispatched) || !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatal("identity preflight missing", err)
	}
	script := fakeCLI(t, `{"ok":true,"identity":"tenant","data":{}}`, 0, "", nil)
	temp := t.TempDir()
	c, err = New(managed(t, script), Options{TempDir: temp})
	if err != nil {
		t.Fatal(err)
	}
	if rc, err := c.OpenDocMedia(context.Background(), "imageToken"); rc != nil || !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatal("canonical identity lost", err)
	}
	entries, _ := os.ReadDir(temp)
	if len(entries) != 0 {
		t.Fatal("failure leaked files")
	}
}
func TestOpenDocMediaReadRemainsAvailableWithMutationDisabled(t *testing.T) {
	script := fakeCLI(t, `{"ok":true,"identity":"user","data":{"saved_path":"media","size_bytes":13,"content_type":"image/png"}}`, 0, "media", []byte("\x89PNG\r\n\x1a\nimage"))
	temp := t.TempDir()
	checks := 0
	c, err := New(managed(t, script), Options{TempDir: temp, CheckIdentity: func(context.Context) error { checks++; return nil }, CheckMutation: func(context.Context) error { t.Fatal("read used mutation guard"); return model.ErrUnsupportedContent }})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := c.OpenDocMedia(context.Background(), "imageToken")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	if err != nil || len(b) != 13 || checks != 1 {
		t.Fatal("read failed", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(temp)
	if len(entries) != 0 {
		t.Fatal("close leaked files")
	}
}

func TestPositionedDocMediaTransport(t *testing.T) {
	const body = `<p>before</p><img path="@./image-test.png" caption="Caption"/><p>after</p>`
	const done = `{"ok":true,"identity":"user","data":{"result":"success","document":{"document_id":"doc","revision_id":39},"warnings":["warning"]}}`
	const partial = `{"ok":false,"identity":"user","data":{"result":"partial_success","document":{"document_id":"doc","revision_id":39},"warnings":["warning"],"local_resource_failures":[{"occurrence":1}]}}`
	media := testDocMedia(t)
	for _, tc := range []struct {
		name, kind, envelope string
		args                 []string
		exit                 int
	}{
		{"insert", model.OperationBlockInsertAfter, done, []string{"docs", "+update", "--doc", "doc", "--command", "block_insert_after", "--block-id", "anchor", "--doc-format", "xml", "--revision-id", "37", "--content", "-", "--as", "user", "--json"}, 0},
		{"replace with partial upload", model.OperationBlockReplace, partial, []string{"docs", "+update", "--doc", "doc", "--command", "block_replace", "--block-id", "anchor", "--doc-format", "xml", "--revision-id", "37", "--content", "-", "--as", "user", "--json"}, 1},
		{"create", "", done, []string{"docs", "+create", "--doc-format", "xml", "--content", "-", "--parent-token", "parent", "--title", "Title", "--as", "user", "--json"}, 0},
		{"create with partial upload", "", partial, []string{"docs", "+create", "--doc-format", "xml", "--content", "-", "--parent-token", "parent", "--title", "Title", "--as", "user", "--json"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			calls := []string{}
			grant := CapabilityGrant{Descriptor: model.OperationCapability{ID: "image-grant", Kind: tc.kind, Route: ShortcutXMLRoute}, CLISourceRevision: CLIRevision, Evidence: "test fixture", Verified: true}
			cli := fakeCLIWith(t, cliFixture{Envelope: tc.envelope, Exit: tc.exit, Args: tc.args, Stdin: []byte(body), Uploads: media})
			c, err := New(managed(t, cli), Options{TempDir: root, Capabilities: []CapabilityGrant{grant}, CheckIdentity: func(context.Context) error {
				calls = append(calls, "identity")
				return nil
			}, CheckMutation: func(context.Context) error {
				calls = append(calls, "mutation")
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.kind == "" {
				got, err := c.CreateDocWithMedia(context.Background(), "parent", "Title", []byte(body), media)
				if tc.exit == 0 && err != nil || tc.exit != 0 && !errors.Is(err, model.ErrUnknownResult) || got.Token != "doc" || got.Revision != "39" || len(got.Warnings) != 1 || len(got.Data) == 0 {
					t.Fatalf("creation result %+v, error %v", got, err)
				}
			} else {
				op := testDocMediaOp(t, tc.kind, body)
				got, err := c.ApplyDocWithMedia(context.Background(), "doc", "37", []model.Operation{op}, media)
				if tc.exit == 0 && (err != nil || got.Revision != "39" || len(got.Completed) != 1) || tc.exit != 0 && (!errors.Is(err, model.ErrUnknownResult) || len(got.Completed) != 0) || len(got.Warnings) != 1 || len(got.Data) == 0 {
					t.Fatalf("mutation result %+v, error %v", got, err)
				}
			}
			if len(calls) != 2 || calls[0] != "identity" || calls[1] != "mutation" {
				t.Fatalf("unexpected guards: %v", calls)
			}
			assertMediaStagingClean(t, root)
		})
	}
}

func TestCreateDocWithMediaRefusesUnsafeLocalInputs(t *testing.T) {
	media := testDocMedia(t)
	data := media["image-test.png"]
	const valid = `<img path="@./image-test.png"/>`
	for _, tc := range []struct {
		name, body string
		media      map[string][]byte
	}{
		{"parent traversal", `<img path="@../image-test.png"/>`, map[string][]byte{"../image-test.png": data}},
		{"windows path", `<img path="@C:\other.png"/>`, map[string][]byte{`C:\other.png`: data}},
		{"windows device", `<img path="@./NUL.png"/>`, map[string][]byte{"NUL.png": data}},
		{"case collision", valid, map[string][]byte{"image-test.png": data, "IMAGE-TEST.PNG": data}},
		{"missing staged reference", `<img path="@./another.png"/>`, media},
		{"missing XML reference", `<p>only text</p>`, media},
		{"external file reference", valid + `<source path="@../hidden.txt"/>`, media},
		{"external image URL", valid + `<img href="https://example.invalid/image.png"/>`, media},
		{"undeclared path with empty staging", `<img path="@../hidden.png"/>`, nil},
		{"inline alternate path with staged image", valid + `<p>![unsafe](@../hidden.png)</p>`, media},
		{"wrong extension for bytes", `<img path="@./image-test.jpg"/>`, map[string][]byte{"image-test.jpg": data}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cli := fakeCLI(t, `{"ok":true,"identity":"user","data":{"document":{"document_id":"illegal","revision_id":1}}}`, 0, "", nil)
			c, err := New(managed(t, cli), Options{TempDir: root})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.CreateDocWithMedia(context.Background(), "parent", "title", []byte(tc.body), tc.media)
			if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, larkcli.ErrProtocol) || errors.Is(err, model.ErrUnknownResult) {
				t.Fatal(err)
			}
			assertMediaStagingClean(t, root)
		})
	}
}

func TestApplyDocWithMediaUsesMutationAndCapabilityGates(t *testing.T) {
	const body = `<img path="@./image-test.png"/>`
	media := testDocMedia(t)
	root := t.TempDir()
	op := testDocMediaOp(t, model.OperationBlockInsertAfter, body)
	grant := CapabilityGrant{Descriptor: model.OperationCapability{ID: "image-grant", Kind: op.Kind, Route: ShortcutXMLRoute}, CLISourceRevision: CLIRevision, Evidence: "test fixture", Verified: true}
	for _, tc := range []struct {
		name   string
		grants []CapabilityGrant
		guard  error
		want   error
	}{
		{"unqualified", nil, nil, model.ErrUnsupportedContent},
		{"mutation rejected", []CapabilityGrant{grant}, model.ErrIdentityChanged, model.ErrIdentityChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(managed(t, "must-not-run"), Options{TempDir: root, Capabilities: tc.grants, CheckMutation: func(context.Context) error { return tc.guard }})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.ApplyDocWithMedia(context.Background(), "doc", "37", []model.Operation{op}, media)
			if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, tc.want) || errors.Is(err, model.ErrUnknownResult) {
				t.Fatal(err)
			}
			assertMediaStagingClean(t, root)
		})
	}
}

func TestDocMediaStagingIsCleanedWhenRunnerRejectsDispatch(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := managed(t, "must-not-run").WithRequestHooks(func(context.Context) error {
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 1 {
			t.Fatalf("staged files missing before runner admission: %v %v", entries, err)
		}
		cancel()
		return ctx.Err()
	}, nil)
	c, err := New(runner, Options{TempDir: root})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CreateDocWithMedia(ctx, "parent", "title", []byte(`<img path="@./image-test.png"/>`), testDocMedia(t))
	if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, context.Canceled) || errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	assertMediaStagingClean(t, root)
}

func TestExplicitBodyMediaOverwriteUsesXML(t *testing.T) {
	for _, tc := range []struct {
		name, xml string
		media     map[string][]byte
	}{
		{"existing token", `<img src="approved-token"/>`, nil},
		{"staged image", `<p>title body</p><img path="@./image-test.png"/>`, testDocMedia(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			grant := CapabilityGrant{Descriptor: model.OperationCapability{ID: "image-grant", Kind: model.OperationDocOverwrite, Route: ShortcutMarkdownRoute}, CLISourceRevision: CLIRevision, Evidence: "test fixture", Verified: true}
			cli := fakeCLIWith(t, cliFixture{
				Envelope: `{"ok":true,"identity":"user","data":{"result":"success","document":{"revision_id":39}}}`,
				Args:     []string{"docs", "+update", "--doc", "doc", "--command", "block_replace", "--start-block-id", "first", "--end-block-id", "last", "--doc-format", "xml", "--revision-id", "37", "--content", "-", "--as", "user", "--json"},
				Stdin:    []byte(tc.xml), Uploads: tc.media,
			})
			c, err := New(managed(t, cli), Options{TempDir: root, Capabilities: []CapabilityGrant{grant}})
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(model.OperationPayload{XML: tc.xml, EndBlockID: "last"})
			if err != nil {
				t.Fatal(err)
			}
			op := model.Operation{Kind: model.OperationDocOverwrite, BlockID: "first", Route: ShortcutMarkdownRoute, CapabilityID: "image-grant", Payload: payload}
			if _, err := c.ApplyDoc(context.Background(), "doc", "37", []model.Operation{op}); !errors.Is(err, ErrNotDispatched) || !errors.Is(err, larkcli.ErrProtocol) {
				t.Fatalf("plain overwrite accepted XML: %v", err)
			}
			got, err := c.ApplyDocWithMedia(context.Background(), "doc", "37", []model.Operation{op}, tc.media)
			if err != nil || got.Revision != "39" || len(got.Completed) != 1 {
				t.Fatalf("explicit XML overwrite failed: %+v %v", got, err)
			}
			assertMediaStagingClean(t, root)
		})
	}
}

func testDocMediaOp(t *testing.T, kind, body string) model.Operation {
	t.Helper()
	payload, err := json.Marshal(model.OperationPayload{XML: body})
	if err != nil {
		t.Fatal(err)
	}
	op := model.Operation{Kind: kind, Route: ShortcutXMLRoute, CapabilityID: "image-grant", Payload: payload}
	if kind == model.OperationBlockInsertAfter {
		op.AfterBlockID = "anchor"
	} else {
		op.BlockID = "anchor"
	}
	return op
}

func testDocMedia(t *testing.T) map[string][]byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+/A5kAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{"image-test.png": b}
}

func assertMediaStagingClean(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging directory not cleaned: %v %v", entries, err)
	}
}
