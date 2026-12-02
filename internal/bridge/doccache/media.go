// Package doccache prepares a complete document/image cache before publication.
package doccache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type MediaSource interface {
	OpenDocMedia(context.Context, string) (io.ReadCloser, error)
}

const maxMediaBytes = 64 << 20

var ErrIncomplete = errors.New("document image cache incomplete")

// Prepare caches all assets before returning a publishable snapshot. Same-
// revision cache bodies are reused without network I/O. Partial failures never
// produce accepted references; PutBlob provides atomic durable file publication.
func Prepare(ctx context.Context, st *store.Store, source any, sn model.Snapshot, assets []model.DocAsset) (model.Snapshot, error) {
	return PrepareWithRetained(ctx, st, source, sn, assets, nil)
}

// PrepareWithRetained also accepts images whose native identity the caller has
// proved unchanged in a verified readback of its own operation.
func PrepareWithRetained(ctx context.Context, st *store.Store, source any, sn model.Snapshot, assets []model.DocAsset, retained map[string]model.BlobID) (result model.Snapshot, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(ErrIncomplete, err)
		}
	}()
	if len(assets) == 0 {
		return sn, nil
	}
	var cached map[string]model.BlobID
	media := make(map[string]model.BlobID, len(assets))
	for _, a := range assets {
		if err := ctx.Err(); err != nil {
			return sn, err
		}
		if _, ok := media[a.Path]; ok {
			continue
		}
		if b := retained[a.Path]; b != "" {
			ok, err := cachedMediaAvailable(ctx, st, b)
			if err != nil {
				return sn, err
			}
			if ok {
				media[a.Path] = b
				continue
			}
		}
		if cached == nil {
			cached, err = st.CachedDocMedia(ctx, sn.Token, sn.Revision)
			if err != nil {
				return sn, err
			}
		}
		if b := cached[a.Path]; b != "" && b != retained[a.Path] {
			ok, err := cachedMediaAvailable(ctx, st, b)
			if err != nil {
				return sn, err
			}
			if ok {
				media[a.Path] = b
				continue
			}
		}
		src, ok := source.(MediaSource)
		if !ok {
			return sn, model.ErrUnsupportedContent
		}
		r, err := src.OpenDocMedia(ctx, a.Token)
		if err != nil {
			return sn, fmt.Errorf("cache document image %s: %w", a.Path, err)
		}
		if r == nil {
			return sn, errors.New("image source returned no body")
		}
		limited := &io.LimitedReader{R: r, N: maxMediaBytes + 1}
		b, err := st.PutBlob(ctx, limited)
		closeErr := r.Close()
		if err != nil {
			return sn, err
		}
		if closeErr != nil {
			return sn, closeErr
		}
		if limited.N == 0 || limited.N == maxMediaBytes+1 {
			return sn, errors.New("invalid document image size")
		}
		media[a.Path] = b
	}
	sn.DocMedia = media
	return sn, nil
}

func cachedMediaAvailable(ctx context.Context, st *store.Store, blob model.BlobID) (bool, error) {
	r, err := st.ReadBlob(ctx, blob)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = r.Close()
	return err == nil, err
}
