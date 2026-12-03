package larkcli

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

type Docx struct{ runner *Runner }

func NewDocx(r *Runner) *Docx { return &Docx{runner: r} }

// Create may return candidate metadata/evidence with an error. Such data is
// unconfirmed; callers must retain the error and reconcile before adoption.
type Document struct {
	Result                     string
	Data                       json.RawMessage
	Token, Revision, SourceURL string
	XML                        []byte
	ReferenceMap               json.RawMessage
	Warnings                   []string
}
type DocMutation struct{ Kind, BlockID, EndBlockID, XML, Markdown string }
type ApplyResult struct {
	Token, Revision, SourceURL, Result string
	Warnings                           []string
	Data                               json.RawMessage
}

func revisionArg(revision string, latest bool) (string, error) {
	if revision == "" && latest {
		return "-1", nil
	}
	n, err := strconv.ParseInt(revision, 10, strconv.IntSize)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != revision {
		return "", ErrProtocol
	}
	return revision, nil
}
func decodeDocument(data []byte, content bool) (Document, error) {
	var out struct {
		Document *struct {
			ID           string          `json:"document_id"`
			Revision     json.RawMessage `json:"revision_id"`
			Content      *string         `json:"content"`
			URL          string          `json:"url"`
			ReferenceMap json.RawMessage `json:"reference_map"`
		} `json:"document"`
		Warnings []string `json:"warnings"`
	}
	if singleJSON(data, &out) != nil || out.Document == nil || out.Document.ID == "" || (content && out.Document.Content == nil) {
		return Document{}, ErrProtocol
	}
	n, err := strictInt(out.Document.Revision, false)
	if err != nil || n <= 0 {
		return Document{}, ErrProtocol
	}
	doc := Document{Token: out.Document.ID, Revision: strconv.FormatInt(n, 10), SourceURL: out.Document.URL, ReferenceMap: out.Document.ReferenceMap, Warnings: out.Warnings}
	if out.Document.Content != nil {
		doc.XML = []byte(*out.Document.Content)
	}
	return doc, nil
}
func (d *Docx) Fetch(ctx context.Context, token, revision string) (Document, error) {
	if token == "" {
		return Document{}, ErrProtocol
	}
	rev, err := revisionArg(revision, true)
	if err != nil {
		return Document{}, err
	}
	r, err := d.runner.Run(ctx, Request{Args: []string{"docs", "+fetch", "--doc", token, "--doc-format", "xml", "--detail", "full", "--scope", "full", "--revision-id", rev}})
	if err != nil {
		return Document{}, err
	}
	doc, err := decodeDocument(r.Data, true)
	if err != nil {
		return Document{}, err
	}
	if doc.Token != token || (revision != "" && doc.Revision != revision) {
		return Document{}, ErrIdentity
	}
	return doc, nil
}
func (d *Docx) Create(ctx context.Context, parent, title string, xml []byte) (Document, error) {
	return d.create(ctx, parent, title, xml, "")
}

func (d *Docx) create(ctx context.Context, parent, title string, xml []byte, dir string) (Document, error) {
	args := []string{"docs", "+create", "--doc-format", "xml", "--content", "-"}
	if parent != "" {
		args = append(args, "--parent-token", parent)
	}
	if title != "" {
		args = append(args, "--title", title)
	}

	r, runErr := d.runner.Run(ctx, Request{Args: args, Stdin: xml, Dir: dir, Timeout: documentMutationTimeout(dir)})
	if errors.Is(runErr, ErrNotDispatched) {
		return Document{}, runErr
	}
	doc, metadataErr := creationEvidence(r)
	if err := errors.Join(runErr, metadataErr); err != nil {
		return doc, errors.Join(ErrUnknownResult, err)
	}
	// Create's observed success schema has no required result field. Runner still
	// rejects any explicit null, failed, malformed or unknown result value.
	return doc, nil
}

// creationEvidence preserves independently valid candidate fields even when a
// different field or the process/envelope makes the overall outcome unknown.
// Required identity/revision fields remain strict; missing values are not made up.
func creationEvidence(r Response) (Document, error) {
	doc := Document{Result: r.Result, Data: append(json.RawMessage(nil), r.Data...), Warnings: append([]string(nil), r.Warnings...)}
	var outer struct {
		Document json.RawMessage `json:"document"`
	}
	if singleJSON(r.Data, &outer) != nil {
		return doc, ErrProtocol
	}
	var raw struct {
		ID           json.RawMessage `json:"document_id"`
		Revision     json.RawMessage `json:"revision_id"`
		URL          json.RawMessage `json:"url"`
		Content      json.RawMessage `json:"content"`
		ReferenceMap json.RawMessage `json:"reference_map"`
	}
	if singleJSON(outer.Document, &raw) != nil {
		return doc, ErrProtocol
	}
	var invalid bool
	if json.Unmarshal(raw.ID, &doc.Token) != nil || doc.Token == "" {
		doc.Token = ""
		invalid = true
	}
	revision, err := strictInt(raw.Revision, false)
	if err != nil || revision <= 0 {
		invalid = true
	} else {
		doc.Revision = strconv.FormatInt(revision, 10)
	}
	if len(raw.URL) > 0 && json.Unmarshal(raw.URL, &doc.SourceURL) != nil {
		invalid = true
	}
	if len(raw.Content) > 0 {
		var content string
		if json.Unmarshal(raw.Content, &content) != nil {
			invalid = true
		} else {
			doc.XML = []byte(content)
		}
	}
	doc.ReferenceMap = append(json.RawMessage(nil), raw.ReferenceMap...)
	if invalid {
		return doc, ErrProtocol
	}
	return doc, nil
}

// Apply sends exactly one logical shortcut mutation. It does not retry or assert
// server CAS/idempotency. The product must gate semantic capabilities and journal
// each call; success still requires a separate after-write observation.
func (d *Docx) Apply(ctx context.Context, token, revision string, op DocMutation) (ApplyResult, error) {
	return d.apply(ctx, token, revision, op, "", false)
}

func (d *Docx) apply(ctx context.Context, token, revision string, op DocMutation, dir string, overwriteXML bool) (ApplyResult, error) {
	rev, err := revisionArg(revision, false)
	if err != nil {
		return ApplyResult{}, errors.Join(ErrNotDispatched, err)
	}
	if token == "" {
		return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
	}
	command, format, content := op.Kind, "xml", op.XML
	var targetArgs []string
	switch op.Kind {
	case "block_replace", "block_insert_after":
		if op.BlockID == "" || op.XML == "" || op.EndBlockID != "" || op.Markdown != "" {
			return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
		}
		targetArgs = []string{"--block-id", op.BlockID}
	case "block_replace_range":
		if !concreteRangeEndpoint(op.BlockID) || !concreteRangeEndpoint(op.EndBlockID) || op.XML == "" || op.Markdown != "" {
			return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
		}
		command = "block_replace"
		targetArgs = []string{"--start-block-id", op.BlockID, "--end-block-id", op.EndBlockID}
	case "block_delete":
		if op.BlockID == "" || op.XML != "" || op.EndBlockID != "" || op.Markdown != "" {
			return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
		}
		targetArgs = []string{"--block-id", op.BlockID}
	case "overwrite":
		if !concreteRangeEndpoint(op.BlockID) || !concreteRangeEndpoint(op.EndBlockID) {
			return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
		}
		if overwriteXML {
			if op.XML == "" || op.Markdown != "" {
				return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
			}
		} else {
			if op.XML != "" || op.Markdown == "" {
				return ApplyResult{}, errors.Join(ErrNotDispatched, ErrProtocol)
			}
			format, content = "markdown", op.Markdown
		}
		// Use the observed body endpoints to scope the replacement.
		command = "block_replace"
		if op.BlockID == op.EndBlockID {
			targetArgs = []string{"--block-id", op.BlockID}
		} else {
			targetArgs = []string{"--start-block-id", op.BlockID, "--end-block-id", op.EndBlockID}
		}
	default:
		return ApplyResult{}, errors.Join(ErrNotDispatched, ErrUnsupportedCapability)
	}
	args := []string{"docs", "+update", "--doc", token, "--command", command}
	args = append(args, targetArgs...)
	args = append(args, "--doc-format", format, "--revision-id", rev)
	if content != "" {
		args = append(args, "--content", "-")
	}
	r, err := d.runner.Run(ctx, Request{Args: args, Stdin: []byte(content), Dir: dir, Timeout: documentMutationTimeout(dir)})
	result := ApplyResult{Result: r.Result, Warnings: r.Warnings, Data: r.Data}
	if err != nil {
		return result, mutationError(err)
	}
	if r.Result != "success" {
		return result, errors.Join(ErrUnknownResult, ErrProtocol)
	}
	var raw struct {
		Document *struct {
			Token    string          `json:"document_id"`
			Revision json.RawMessage `json:"revision_id"`
			URL      string          `json:"url"`
		} `json:"document"`
	}
	if singleJSON(r.Data, &raw) != nil || raw.Document == nil {
		return result, errors.Join(ErrUnknownResult, ErrProtocol)
	}
	n, err := strictInt(raw.Document.Revision, false)
	if err != nil || n <= 0 {
		return result, errors.Join(ErrUnknownResult, ErrProtocol)
	}
	if raw.Document.Token != "" && raw.Document.Token != token {
		return result, errors.Join(ErrUnknownResult, ErrProtocol)
	}
	// The synchronous shortcut request is scoped by --doc. Its successful
	// response may omit document_id; an explicit conflicting ID is rejected.
	result.Token = token
	result.Revision = strconv.FormatInt(n, 10)
	result.SourceURL = raw.Document.URL
	return result, nil
}

func concreteRangeEndpoint(id string) bool {
	// 0 and -1 are document boundary selectors in the CLI.
	return id != "" && id != "0" && id != "-1" && id == strings.TrimSpace(id) && !strings.Contains(id, ",")
}
