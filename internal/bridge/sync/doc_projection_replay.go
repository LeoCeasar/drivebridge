package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type docProjectionReplay struct {
	base, local []byte
	unchanged   bool
	aliases     map[string]store.DocReplayAlias
}

// replayDocProjection recovers an old editor representation only when a
// prior draft can be proved equivalent to the job's document baseline.
func (e *Engine) replayDocProjection(ctx context.Context, codec *markdown.Codec, entry model.Entry, local []byte, baseSnapshot model.Snapshot, base model.DocView) (*docProjectionReplay, error) {
	if !e.opt.DocumentMediaWriteEnabled || baseSnapshot.Token != entry.Token || baseSnapshot.Revision == "" ||
		!bytes.Contains(local, []byte(".drivebridge-assets/")) {
		return nil, nil
	}
	refs, err := codec.DocumentMediaReferences(local)
	if err != nil {
		return nil, nil // Keep the ordinary content diagnostics.
	}
	var missing []string
	for _, ref := range refs {
		if strings.HasPrefix(ref, ".drivebridge-assets/") && baseSnapshot.DocMedia[ref] == "" {
			missing = append(missing, ref)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	unverified := &markdown.ContentError{Reason: "unsupported_content", Detail: "historical_image_unverified"}
	if len(baseSnapshot.DocMedia) == 0 {
		return nil, unverified
	}
	baseBindings, baseDigests, err := projectionMediaBindings(base.Assets, base.XML, baseSnapshot.DocMedia)
	if err != nil {
		return nil, unverified
	}
	replay, projectionUnverified := e.replayFromConfirmedProjection(ctx, codec, entry, refs, local, baseSnapshot, base, baseBindings)
	if replay != nil {
		return replay, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	type draftKey struct {
		snapshot model.SnapshotID
		input    model.BlobID
	}
	seen := map[draftKey]bool{}
	currentPath := make(map[string]string, len(base.Assets))
	for _, asset := range base.Assets {
		if prior, ok := currentPath[asset.Token]; ok && prior != asset.Path {
			currentPath[asset.Token] = ""
		} else {
			currentPath[asset.Token] = asset.Path
		}
	}
	tryDraft := func(event model.HistoryEvent, read func(string) ([]byte, error)) *docProjectionReplay {
		snapshot := event.RemoteSnapshot
		if event.ProfileID != entry.ProfileID || event.MountID != entry.MountID || event.Entry.ID != entry.ID ||
			event.Entry.Token != entry.Token || snapshot == nil || snapshot.Token != entry.Token ||
			event.Bodies["remote_xml"] != snapshot.XML || event.Bodies["remote_block_map"] != snapshot.BlockMap {
			return nil
		}
		for _, path := range missing {
			if snapshot.DocMedia[path] == "" || event.Media["remote:"+path] != snapshot.DocMedia[path] {
				return nil
			}
		}
		key := draftKey{snapshot.ID, event.Bodies["local"]}
		if seen[key] {
			return nil
		}
		original, err := read("local")
		if err != nil {
			return nil
		}
		xml, err := read("remote_xml")
		if err != nil {
			return nil
		}
		raw, err := read("remote_block_map")
		if err != nil {
			return nil
		}
		seen[key] = true
		var side model.DocSidecar
		if json.Unmarshal(raw, &side) != nil {
			return nil
		}
		oldBindings, oldDigests, err := projectionMediaBindings(side.Assets, xml, snapshot.DocMedia)
		if err != nil {
			return nil
		}
		archived, err := codec.EncodeDocumentMedia(original, oldBindings)
		if err != nil {
			return nil
		}
		// The native body and every ordered resource must match the baseline
		// before an archived alias can be used to interpret a local edit.
		currentByOld, oldByCurrent := map[string]string{}, map[string]string{}
		ambiguous := map[string]bool{}
		match := docMediaMatcher(oldDigests, base, baseSnapshot)
		if markdown.VerifyDocumentReplayMedia(archived, base.XML, func(old, current string) bool {
			if !match(old, current) || old != current && (oldDigests[current] != "" || baseDigests[old] != "") {
				return false
			}
			if first, ok := currentByOld[old]; ok && first != current {
				ambiguous[old] = true
			}
			if first, ok := oldByCurrent[current]; ok && first != old {
				ambiguous[first], ambiguous[old] = true, true
			}
			currentByOld[old], oldByCurrent[current] = current, old
			return true
		}, false) != nil {
			return nil
		}
		aliases := map[string]store.DocReplayAlias{}
		// A changed draft may reuse historical aliases after identifying each
		// target image, including its position when identical bytes recur.
		for path, binding := range oldBindings {
			current := currentByOld[binding.Token]
			if current == "" || ambiguous[binding.Token] {
				delete(oldBindings, path)
				continue
			}
			binding.Token = current
			oldBindings[path] = binding
			if fresh := currentPath[current]; fresh != "" && fresh != path {
				aliases[path] = store.DocReplayAlias{Path: fresh, Blob: baseSnapshot.DocMedia[fresh]}
			}
		}
		for path, binding := range baseBindings {
			if prior, ok := oldBindings[path]; ok && prior.Token != binding.Token {
				return nil
			}
			oldBindings[path] = binding
		}
		if bytes.Equal(local, original) {
			return &docProjectionReplay{base: base.Markdown, local: base.Markdown, unchanged: true, aliases: aliases}
		}
		if !allReplayImagesBound(refs, oldBindings) {
			return nil
		}
		projectionUnverified = true
		return projectReplayedDraft(codec, local, base.Markdown, base.XML, base, oldBindings, baseBindings, aliases)
	}

	// An editor can resave before the history worker has archived the prior
	// draft. The outbox already protects these immutable bodies.
	_, ack, err := e.store.HistoryCursor(lookup)
	if err == nil {
		for lookup.Err() == nil {
			events, err := e.store.HistoryEvents(lookup, ack, 200)
			if err != nil || len(events) == 0 {
				break
			}
			for i := len(events) - 1; i >= 0 && lookup.Err() == nil; i-- {
				event := events[i]
				if event.Kind != "local_saved" {
					continue
				}
				replay := tryDraft(event, func(role string) ([]byte, error) {
					if event.Bodies[role] == "" {
						return nil, history.ErrBodyUnavailable
					}
					return e.read(lookup, event.Bodies[role])
				})
				if replay != nil {
					return replay, nil
				}
			}
			ack = events[len(events)-1].Sequence
		}
	}
	if e.deps.DocHistory != nil {
		repo, err := e.deps.DocHistory(lookup)
		if err == nil {
			query := history.Query{EntryID: entry.ID, MountID: entry.MountID, Kind: "local_saved", Limit: 32}
			for lookup.Err() == nil {
				page, err := repo.List(lookup, query)
				if err != nil {
					break
				}
				for _, v := range page.Versions {
					if lookup.Err() != nil || !archivedReplayMediaMatches(v, missing) {
						continue
					}
					replay := tryDraft(v.Event, func(role string) ([]byte, error) {
						if string(v.Event.Bodies[role]) != v.Bodies[role].SHA256 {
							return nil, history.ErrIntegrity
						}
						return repo.Read(lookup, v.ID, role)
					})
					if replay != nil {
						return replay, nil
					}
				}
				if page.Cursor == 0 {
					break
				}
				query.Before = page.Cursor
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if projectionUnverified {
		unverified.Detail = "historical_projection_unverified"
	}
	return nil, unverified
}

func (e *Engine) replayFromConfirmedProjection(ctx context.Context, codec *markdown.Codec, entry model.Entry, refs []string, local []byte, snapshot model.Snapshot, base model.DocView, bindings map[string]markdown.DocumentImage) (*docProjectionReplay, bool) {
	metadata, err := e.store.Metadata(ctx, entry.ID)
	if err != nil || metadata.DocReplay == nil || metadata.DocReplay.Token != entry.Token || metadata.DocReplay.Bundle != codec.Ref().ID {
		return nil, false
	}
	proof := metadata.DocReplay
	aliases := make(map[string]store.DocReplayAlias, len(proof.Aliases))
	resolved := make(map[string]markdown.DocumentImage, len(bindings)+len(proof.Aliases))
	for path, binding := range bindings {
		resolved[path] = binding
	}
	for old, alias := range proof.Aliases {
		if binding, ok := bindings[alias.Path]; ok && alias.Blob != "" && alias.Blob == snapshot.DocMedia[alias.Path] {
			if current, present := resolved[old]; present && current.Token != binding.Token {
				return nil, false
			}
			resolved[old] = binding
			aliases[old] = alias
		}
	}
	if !allReplayImagesBound(refs, resolved) {
		return nil, false
	}
	author, err := e.read(ctx, proof.Canonical)
	if err != nil {
		return nil, false
	}
	authorXML, err := codec.EncodeDocumentMedia(author, bindings)
	if err != nil {
		return nil, false
	}
	return projectReplayedDraft(codec, local, author, authorXML, base, resolved, bindings, aliases), true
}

func allReplayImagesBound(refs []string, bindings map[string]markdown.DocumentImage) bool {
	for _, ref := range refs {
		if _, ok := bindings[ref]; !ok {
			return false
		}
	}
	return true
}

func projectReplayedDraft(codec *markdown.Codec, local, author, authorXML []byte, base model.DocView, historical, current map[string]markdown.DocumentImage, aliases map[string]store.DocReplayAlias) *docProjectionReplay {
	target, err := codec.EncodeDocumentMedia(local, historical)
	if err != nil || !markdown.SameDocumentReplayShape(target, authorXML) {
		return nil
	}
	sameToken := func(a, b string) bool { return a == b }
	if markdown.VerifyDocumentReplayMedia(target, authorXML, sameToken, false) == nil {
		return &docProjectionReplay{base: author, local: author, unchanged: true, aliases: aliases}
	}
	projected, err := codec.ProjectDocumentMedia(target, base)
	if err != nil {
		return nil
	}
	roundTrip, err := codec.EncodeDocumentMedia(projected, current)
	if err != nil || markdown.VerifyDocumentReplayMedia(target, roundTrip, sameToken, true) != nil {
		return nil
	}
	return &docProjectionReplay{base: author, local: projected, unchanged: bytes.Equal(author, projected), aliases: aliases}
}

func archivedReplayMediaMatches(v history.Version, paths []string) bool {
	for _, path := range paths {
		key := "remote:" + path
		if string(v.Event.Media[key]) != v.Media[key].SHA256 {
			return false
		}
	}
	return true
}

func projectionMediaBindings(assets []model.DocAsset, xml []byte, media map[string]model.BlobID) (map[string]markdown.DocumentImage, map[string]model.BlobID, error) {
	captions, err := markdown.NativeDocumentImageCaptions(xml)
	if err != nil {
		return nil, nil, err
	}
	bindings := make(map[string]markdown.DocumentImage, len(assets))
	digests := make(map[string]model.BlobID, len(assets))
	for _, asset := range assets {
		if blob := media[asset.Path]; asset.Token != "" && blob != "" {
			bindings[asset.Path] = markdown.DocumentImage{Token: asset.Token, Caption: captions[asset.Token]}
			digests[asset.Token] = blob
		}
	}
	return bindings, digests, nil
}
