package larkcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func handleDocxProcess(s string, args []string, emit func(string)) bool {
	if handleDocxTextProcess(s, args, emit) {
		return true
	}
	switch s {
	case "doc-list-sibling", "doc-list-sibling-table", "doc-list-sibling-at-end", "doc-list-sibling-two-pages", "doc-list-sibling-incomplete", "doc-list-sibling-foreign", "doc-list-sibling-not-adjacent":
		if len(args) < 3 || args[0] != "api" || args[1] != "GET" || args[2] != "/open-apis/docx/v1/documents/doc/blocks" {
			os.Exit(2)
		}
		var params struct {
			Revision int    `json:"document_revision_id"`
			PageSize int    `json:"page_size"`
			Page     string `json:"page_token"`
		}
		if json.Unmarshal([]byte(arg(args, "--params")), &params) != nil || params.Revision != 17 || params.PageSize < 1 {
			os.Exit(2)
		}
		const root = `{"block_id":"doc","block_type":1,"children":["anchor","next"]}`
		const anchor = `{"block_id":"anchor","parent_id":"doc","block_type":13,"children":["code"]}`
		const code = `{"block_id":"code","parent_id":"anchor","block_type":14}`
		const next = `{"block_id":"next","parent_id":"doc","block_type":13}`
		items := []string{root, anchor, code, next}
		switch s {
		case "doc-list-sibling-table":
			items[2] = strings.Replace(code, `"block_type":14`, `"block_type":31`, 1)
		case "doc-list-sibling-at-end":
			items[0] = strings.Replace(root, `["anchor","next"]`, `["anchor"]`, 1)
			items = items[:3]
		case "doc-list-sibling-two-pages":
			switch params.Page {
			case "":
				emit(`{"has_more":true,"page_token":"remaining","items":[` + root + "," + anchor + "]}")
			case "remaining":
				emit(`{"has_more":false,"items":[` + code + "," + next + "]}")
			default:
				os.Exit(2)
			}
			return true
		case "doc-list-sibling-incomplete":
			emit(`{"has_more":true,"items":[` + root + "]}")
			return true
		case "doc-list-sibling-foreign":
			items[3] = strings.Replace(next, `"parent_id":"doc"`, `"parent_id":"foreign"`, 1)
		case "doc-list-sibling-not-adjacent":
			items[0] = strings.Replace(root, `["anchor","next"]`, `["anchor","other","next"]`, 1)
			items = append(items, `{"block_id":"other","parent_id":"doc","block_type":2}`)
		}
		emit(`{"has_more":false,"items":[` + strings.Join(items, ",") + "]}")
	case "doc-fetch":
		if arg(args, "--doc-format") != "xml" || arg(args, "--detail") != "full" || arg(args, "--scope") != "full" {
			os.Exit(2)
		}
		emit(`{"document":{"document_id":"doc","revision_id":3,"content":"<p>nonempty</p>","url":"https://example.invalid/doc","reference_map":{"r":1}},"warnings":[]}`)
	case "doc-create":
		b, _ := io.ReadAll(os.Stdin)
		if string(b) != "<p>create</p>" || arg(args, "--content") != "-" {
			os.Exit(2)
		}
		emit(`{"document":{"document_id":"newdoc","revision_id":1,"url":"https://example.invalid/newdoc"}}`)

	case "doc-create-partial":
		fmt.Print(`{"ok":false,"identity":"user","data":{"result":"failed","warnings":["partial"]}}`)
		os.Exit(1)
	case "doc-create-identity":
		fmt.Print(`{"ok":true,"identity":"tenant","data":{"document":{"document_id":"candidate","revision_id":3,"url":"https://example.invalid/candidate"},"warnings":["untrusted"]}}`)
	case "doc-create-bad-warning":
		emit(`{"document":{"document_id":"candidate","revision_id":3,"url":"https://example.invalid/candidate"},"warnings":7}`)
	case "doc-create-bad-revision":
		emit(`{"document":{"document_id":"candidate","revision_id":"bad"}}`)
	case "doc-flat":
		emit(`{"document_id":"doc","revision_id":3,"content":"bad"}`)
	case "doc-missing":
		emit(`{"document":{"document_id":"doc","revision_id":3}}`)
	case "doc-empty":
		emit(`{"document":{"document_id":"doc","revision_id":3,"content":""}}`)
	case "doc-wrong":
		emit(`{"document":{"document_id":"other","revision_id":3,"content":"x"}}`)
	case "doc-apply-implicit-id":
		emit(`{"result":"success","document":{"revision_id":4,"new_blocks":[]}}`)
	case "doc-apply-wrong-id":
		emit(`{"result":"success","document":{"revision_id":4,"document_id":"other"}}`)
	case "doc-apply":
		b, _ := io.ReadAll(os.Stdin)
		if string(b) != "<p>replacement</p>" || arg(args, "--content") != "-" || arg(args, "--command") != "block_replace" || arg(args, "--block-id") != "block" || arg(args, "--revision-id") != "3" || strings.Contains(strings.Join(args, " "), "client-token") {
			os.Exit(2)
		}
		emit(`{"result":"success","document":{"document_id":"doc","revision_id":4}}`)
	case "doc-range-replace", "doc-markdown-overwrite", "doc-single-block-overwrite":
		want := []string{"docs", "+update", "--doc", "doc", "--command", "block_replace", "--start-block-id", "first", "--end-block-id", "last", "--doc-format", "xml", "--revision-id", "37", "--content", "-"}
		content := "<p>first</p><p>second</p>"
		switch s {
		case "doc-markdown-overwrite":
			want = []string{"docs", "+update", "--doc", "doc", "--command", "block_replace", "--start-block-id", "first", "--end-block-id", "last", "--doc-format", "markdown", "--revision-id", "37", "--content", "-"}
			content = "# New heading\n\nReplacement.\n"
		case "doc-single-block-overwrite":
			want = []string{"docs", "+update", "--doc", "doc", "--command", "block_replace", "--block-id", "first", "--doc-format", "markdown", "--revision-id", "37", "--content", "-"}
			content = "# New heading\n\nReplacement.\n"
		}
		want = append(want, "--as", "user", "--json")
		b, err := io.ReadAll(os.Stdin)
		if err != nil || string(b) != content || !slices.Equal(args, want) {
			os.Exit(2)
		}
		emit(`{"result":"success","document":{"document_id":"doc","revision_id":38,"url":"https://example.invalid/doc"}}`)
	default:
		return false
	}
	return true
}

func TestDocxConfirmsOrderedSiblingAtExactRevision(t *testing.T) {
	for _, tc := range []struct {
		scenario, next string
		afterTable, ok bool
	}{
		{"doc-list-sibling", "next", false, true},
		{"doc-list-sibling-table", "next", true, true},
		{"doc-list-sibling-table", "next", false, false},
		{"doc-list-sibling", "next", true, false},
		{"doc-list-sibling-at-end", "", false, true},
		{"doc-list-sibling-two-pages", "next", false, true},
		{"doc-list-sibling", "", false, false},
		{"doc-list-sibling-incomplete", "next", false, false},
		{"doc-list-sibling-foreign", "next", false, false},
		{"doc-list-sibling-not-adjacent", "next", false, false},
	} {
		t.Run(fmt.Sprintf("%s %s table=%t", tc.scenario, tc.next, tc.afterTable), func(t *testing.T) {
			docx := NewDocx(NewDirect(testExecutable(t, tc.scenario)))
			err := docx.ConfirmOrderedSibling(context.Background(), "doc", "17", "anchor", tc.next, tc.afterTable)
			if (err == nil) != tc.ok {
				t.Fatal("unexpected block evidence", err)
			}
		})
	}
	if err := NewDocx(nil).ConfirmOrderedSibling(context.Background(), "doc", "", "anchor", "next", false); !errors.Is(err, ErrProtocol) {
		t.Fatal("accepted an unpinned request", err)
	}
}
func TestDocxNestedContentAndID(t *testing.T) {
	d := NewDocx(NewDirect(testExecutable(t, "doc-fetch")))
	doc, err := d.Fetch(context.Background(), "doc", "")
	if err != nil || string(doc.XML) != "<p>nonempty</p>" || doc.Token != "doc" || doc.Revision != "3" || len(doc.ReferenceMap) == 0 {
		t.Fatalf("%+v %v", doc, err)
	}
	created, err := NewDocx(NewDirect(testExecutable(t, "doc-create"))).Create(context.Background(), "folder", "title", []byte("<p>create</p>"))
	if err != nil || created.Token != "newdoc" || created.Revision != "1" || created.SourceURL != "https://example.invalid/newdoc" {
		t.Fatalf("%+v %v", created, err)
	}
}
func TestDocxMissingRequiredFieldsRejected(t *testing.T) {
	for _, s := range []string{"doc-flat", "doc-missing", "doc-wrong"} {
		_, err := NewDocx(NewDirect(testExecutable(t, s))).Fetch(context.Background(), "doc", "")
		if err == nil {
			t.Fatal(s)
		}
	}
	doc, err := NewDocx(NewDirect(testExecutable(t, "doc-empty"))).Fetch(context.Background(), "doc", "")
	if err != nil || len(doc.XML) != 0 {
		t.Fatalf("%+v %v", doc, err)
	}
}
func TestDocxOneMutationAndUnknownNotReplayed(t *testing.T) {
	d := NewDocx(NewDirect(testExecutable(t, "doc-apply")))
	result, err := d.Apply(context.Background(), "doc", "3", DocMutation{Kind: "block_replace", BlockID: "block", XML: "<p>replacement</p>"})
	if err != nil || result.Result != "success" {
		t.Fatalf("%+v %v", result, err)
	}
	_, err = NewDocx(NewDirect(testExecutable(t, "partial"))).Apply(context.Background(), "doc", "3", DocMutation{Kind: "block_replace", BlockID: "block", XML: "x"})
	if !errors.Is(err, ErrUnknownResult) {
		t.Fatalf("%v", err)
	}
	_, err = d.Apply(context.Background(), "doc", "0", DocMutation{Kind: "block_replace", BlockID: "block", XML: "x"})
	if err == nil {
		t.Fatal("revision zero accepted")
	}
}

func TestDocxApplyReceiptUsesTheRequestedDocument(t *testing.T) {
	op := DocMutation{Kind: "block_replace", BlockID: "block", XML: "<p>replacement</p>"}
	for _, scenario := range []string{"doc-apply", "doc-apply-implicit-id", "doc-apply-wrong-id"} {
		t.Run(scenario, func(t *testing.T) {
			docs := NewDocx(NewDirect(testExecutable(t, scenario)))
			result, err := docs.Apply(context.Background(), "doc", "3", op)
			if scenario == "doc-apply-wrong-id" {
				if !errors.Is(err, ErrUnknownResult) || result.Token != "" {
					t.Fatalf("foreign receipt trusted: %+v, %v", result, err)
				}
				return
			}
			if err != nil || result.Token != "doc" || result.Revision != "4" {
				t.Fatalf("receipt not bound to request: %+v, %v", result, err)
			}
		})
	}
}

func TestDocxAppliesNewFallbackMutationShapes(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		op       DocMutation
	}{
		{"doc-range-replace", DocMutation{Kind: "block_replace_range", BlockID: "first", EndBlockID: "last", XML: "<p>first</p><p>second</p>"}},
		{"doc-markdown-overwrite", DocMutation{Kind: "overwrite", BlockID: "first", EndBlockID: "last", Markdown: "# New heading\n\nReplacement.\n"}},
		{"doc-single-block-overwrite", DocMutation{Kind: "overwrite", BlockID: "first", EndBlockID: "first", Markdown: "# New heading\n\nReplacement.\n"}},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			d := NewDocx(NewDirect(testExecutable(t, tc.scenario)))
			result, err := d.Apply(context.Background(), "doc", "37", tc.op)
			if err != nil || result.Result != "success" || result.Revision != "38" || result.SourceURL != "https://example.invalid/doc" {
				t.Fatalf("%+v %v", result, err)
			}
		})
	}
}

func TestDocxRejectsInvalidFallbackMutationBeforeDispatch(t *testing.T) {
	const xml = "<p>x</p>"
	const markdown = "# x\n"
	d := NewDocx(NewDirect(testExecutable(t, "doc-markdown-overwrite")))
	for _, tc := range []struct {
		name, revision string
		op             DocMutation
	}{
		{"missing range start", "37", DocMutation{Kind: "block_replace_range", EndBlockID: "last", XML: xml}},
		{"missing range end", "37", DocMutation{Kind: "block_replace_range", BlockID: "first", XML: xml}},
		{"range start sentinel", "37", DocMutation{Kind: "block_replace_range", BlockID: "0", EndBlockID: "last", XML: xml}},
		{"range end sentinel", "37", DocMutation{Kind: "block_replace_range", BlockID: "first", EndBlockID: "-1", XML: xml}},
		{"range with multiple IDs in start", "37", DocMutation{Kind: "block_replace_range", BlockID: "first,second", EndBlockID: "last", XML: xml}},
		{"range with Markdown", "37", DocMutation{Kind: "block_replace_range", BlockID: "first", EndBlockID: "last", XML: xml, Markdown: markdown}},
		{"range with empty XML", "37", DocMutation{Kind: "block_replace_range", BlockID: "first", EndBlockID: "last"}},
		{"range at latest", "-1", DocMutation{Kind: "block_replace_range", BlockID: "first", EndBlockID: "last", XML: xml}},
		{"overwrite without end block ID", "37", DocMutation{Kind: "overwrite", BlockID: "first", Markdown: markdown}},
		{"overwrite without start block ID", "37", DocMutation{Kind: "overwrite", EndBlockID: "last", Markdown: markdown}},
		{"overwrite with sentinels", "37", DocMutation{Kind: "overwrite", BlockID: "0", EndBlockID: "-1", Markdown: markdown}},
		{"overwrite with XML", "37", DocMutation{Kind: "overwrite", BlockID: "first", EndBlockID: "last", XML: xml, Markdown: markdown}},
		{"overwrite with empty Markdown", "37", DocMutation{Kind: "overwrite", BlockID: "first", EndBlockID: "last"}},
		{"overwrite without revision", "", DocMutation{Kind: "overwrite", BlockID: "first", EndBlockID: "last", Markdown: markdown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.Apply(context.Background(), "doc", tc.revision, tc.op)
			if !errors.Is(err, ErrProtocol) || !errors.Is(err, ErrNotDispatched) || errors.Is(err, ErrUnknownResult) {
				t.Fatal(err)
			}
		})
	}
}

func TestDocxRequiredFieldTypes(t *testing.T) {
	for _, body := range []string{`{"document":{"document_id":"doc","content":"x"}}`, `{"document":{"revision_id":1,"content":"x"}}`, `{"document":{"document_id":"doc","revision_id":0,"content":"x"}}`, `{"document":{"document_id":"doc","revision_id":"1","content":"x"}}`, `{"document":{"document_id":"doc","revision_id":1,"content":null}}`, `{"document":{"document_id":"doc","revision_id":1,"content":7}}`} {
		if _, err := decodeDocument([]byte(body), true); err == nil {
			t.Fatal("required field accepted", body)
		}
	}
}

func TestDocxCreatePreservesEvidenceOnUnknown(t *testing.T) {
	for _, scenario := range []string{"doc-create-partial", "doc-create-identity", "doc-create-bad-warning", "doc-create-bad-revision"} {
		t.Run(scenario, func(t *testing.T) {
			doc, err := NewDocx(NewDirect(testExecutable(t, scenario))).Create(context.Background(), "folder", "title", []byte("x"))
			if !errors.Is(err, ErrUnknownResult) {
				t.Fatal("unknown lost", err)
			}
			if len(doc.Data) == 0 {
				t.Fatal("creation evidence lost")
			}
			if scenario == "doc-create-partial" {
				if doc.Result != "failed" || len(doc.Warnings) != 1 || doc.Warnings[0] != "partial" || doc.Token != "" || doc.Revision != "" {
					t.Fatal("partial evidence lost or fabricated", doc)
				}
			} else {
				if doc.Token != "candidate" {
					t.Fatal("valid identity discarded", doc)
				}
				if scenario == "doc-create-bad-revision" {
					if doc.Revision != "" {
						t.Fatal("invalid revision accepted")
					}
				} else if doc.Revision != "3" {
					t.Fatal("valid revision discarded", doc)
				}
				if scenario != "doc-create-bad-revision" && doc.SourceURL != "https://example.invalid/candidate" {
					t.Fatal("valid URL discarded")
				}
				if scenario == "doc-create-identity" && !errors.Is(err, ErrIdentity) {
					t.Fatal("identity error discarded", err)
				}
			}
		})
	}
}
