package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

const maxDocMediaBytes = 64 << 20 // same per-image ceiling as the native readback cache

type docMediaIntent struct {
	xml     []byte
	digests map[string]model.BlobID
}

func (e *Engine) planDocMediaStep(ctx context.Context, codec *markdown.Codec, job model.Job, desired []byte, baseline, current model.DocView, snapshot model.Snapshot) (model.Operation, error) {
	if !e.opt.DocumentMediaWriteEnabled || baseline.Revision == "" || baseline.Revision != current.Revision ||
		!bytes.Equal(baseline.XML, current.XML) || !bytes.Equal(baseline.ReferenceMap, current.ReferenceMap) {
		return model.Operation{}, nil
	}
	target, err := e.prepareDocMedia(ctx, codec, job, desired, current, snapshot)
	if err != nil {
		return model.Operation{}, err
	}
	if target == nil {
		if len(current.Assets) == 0 {
			return model.Operation{}, nil
		}
		body, err := codec.EncodeDocumentMedia(desired, nil)
		if err != nil || len(body) == 0 {
			return model.Operation{}, err
		}
		target = &docMediaIntent{xml: body}
	}
	op, err := markdown.PlanDocumentImageStep(target.xml, current)
	if err != nil || op.Kind == "" {
		return op, err
	}
	var p model.OperationPayload
	if err := json.Unmarshal(op.Payload, &p); err != nil {
		return model.Operation{}, err
	}
	p.DocMedia, p.DocMediaTarget = target.digests, string(target.xml)
	op.Payload, err = json.Marshal(p)
	return op, err
}

func completesDocPlan(op model.Operation) bool {
	if op.Kind == model.OperationDocOverwrite {
		return true
	}
	var p model.OperationPayload
	return json.Unmarshal(op.Payload, &p) == nil && p.DocMediaTarget != ""
}

func (e *Engine) prepareDocMedia(ctx context.Context, codec *markdown.Codec, job model.Job, body []byte, view model.DocView, before model.Snapshot) (*docMediaIntent, error) {
	refs, err := codec.DocumentMediaReferences(body)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	if !e.opt.DocumentMediaWriteEnabled {
		return nil, model.ErrUnsupportedContent
	}
	captions, err := markdown.NativeDocumentImageCaptions(view.XML)
	if err != nil {
		return nil, err
	}
	known := make(map[string]model.DocAsset, len(view.Assets))
	for _, asset := range view.Assets {
		known[asset.Path] = asset
	}
	bindings := make(map[string]markdown.DocumentImage, len(refs))
	digests := make(map[string]model.BlobID, len(refs))
	var local []string
	for _, ref := range refs {
		if asset, ok := known[ref]; ok {
			blob := before.DocMedia[asset.Path]
			if asset.Token == "" || blob == "" {
				return nil, model.ErrUnsupportedContent
			}
			bindings[ref] = markdown.DocumentImage{Token: asset.Token, Caption: captions[asset.Token]}
			digests[asset.Token] = blob
			continue
		}
		if strings.HasPrefix(ref, ".drivebridge-assets/") {
			return nil, model.ErrUnsupportedContent
		}
		local = append(local, ref)
	}
	if len(local) > 0 {
		captured, err := e.store.CaptureDocMedia(ctx, job, local)
		if err != nil {
			return nil, err
		}
		for _, ref := range local {
			blob := captured[ref]
			if len(blob) != 64 {
				return nil, model.ErrUnsupportedContent
			}
			extension, err := e.docMediaExtension(ctx, blob)
			if err != nil {
				return nil, err
			}
			name := "image-" + string(blob) + extension
			bindings[ref] = markdown.DocumentImage{Path: name}
			digests["@./"+name] = blob
		}
	}
	xmlBody, err := codec.EncodeDocumentMedia(body, bindings)
	if err != nil {
		return nil, err
	}
	return &docMediaIntent{xml: xmlBody, digests: digests}, nil
}

func (e *Engine) docMediaExtension(ctx context.Context, blob model.BlobID) (string, error) {
	r, err := e.store.ReadBlob(ctx, blob)
	if err != nil {
		return "", err
	}
	header, err := io.ReadAll(io.LimitReader(r, 512))
	if err = errors.Join(err, r.Close()); err != nil {
		return "", err
	}
	switch http.DetectContentType(header) {
	case "image/png":
		return ".png", nil
	case "image/jpeg":
		return ".jpg", nil
	case "image/gif":
		return ".gif", nil
	case "image/webp":
		return ".webp", nil
	case "image/bmp":
		return ".bmp", nil
	default:
		return "", model.ErrUnsupportedContent
	}
}

func (e *Engine) stageDocMedia(ctx context.Context, digests map[string]model.BlobID) (map[string][]byte, error) {
	staged := make(map[string][]byte)
	var total int
	for ref, blob := range digests {
		name, local := strings.CutPrefix(ref, "@./")
		if !local {
			continue
		}
		r, err := e.store.ReadBlob(ctx, blob)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(r, maxDocMediaBytes+1))
		if err = errors.Join(err, r.Close()); err != nil {
			return nil, err
		}
		total += len(body)
		if len(body) == 0 || len(body) > maxDocMediaBytes || total > 2*maxDocMediaBytes {
			return nil, model.ErrUnsupportedContent
		}
		staged[name] = body
	}
	return staged, nil
}

func verifyDocMedia(expected []byte, digests map[string]model.BlobID, actual model.DocView, snapshot model.Snapshot) error {
	return markdown.VerifyDocumentMedia(expected, actual.XML, docMediaMatcher(digests, actual, snapshot))
}

func docMediaMatcher(digests map[string]model.BlobID, actual model.DocView, snapshot model.Snapshot) func(string, string) bool {
	observed := make(map[string]model.BlobID, len(actual.Assets))
	for _, asset := range actual.Assets {
		observed[asset.Token] = snapshot.DocMedia[asset.Path]
	}
	return func(wanted, returned string) bool {
		return digests[wanted] != "" && digests[wanted] == observed[returned]
	}
}

func (e *Engine) confirmCreatedDocMedia(ctx context.Context, codec *markdown.Codec, job model.Job, entry model.Entry) (bool, error) {
	op, err := e.store.CreateForJob(ctx, job.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if op.State != "finished" || op.Token != entry.Token || op.Input != job.Local {
		return false, nil
	}
	body, err := e.read(ctx, op.Input)
	if err != nil {
		return true, err
	}
	target, err := e.prepareDocMedia(ctx, codec, job, body, model.DocView{}, model.Snapshot{})
	if err != nil || target == nil {
		return false, err
	}
	snapshot, view, err := e.fetchDoc(ctx, entry.Token)
	if err == nil {
		err = verifyDocMedia(target.xml, target.digests, view, snapshot)
	}
	if err != nil {
		return true, err
	}
	return true, e.confirm(ctx, job, snapshot)
}
