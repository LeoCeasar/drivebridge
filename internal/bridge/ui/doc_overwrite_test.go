package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestDocOverwriteRoutesRequireSessionAndBackend(t *testing.T) {
	h, _, c, csrf, _ := fixture(t)
	route := "/api/mounts/" + uuid.NewString() + "/uploads/" + uuid.NewString() + "/overwrite"
	for _, tc := range []struct {
		name, method, token string
		client              *http.Client
		body                any
		want                int
	}{
		{"preview requires session", "GET", "", &http.Client{}, nil, 403},
		{"commit requires CSRF", "POST", "", c, map[string]any{}, 403},
		{"preview requires capable backend", "GET", "", c, nil, 503},
		{"commit requires capable backend", "POST", csrf, c, map[string]any{"confirm": true, "expected_generation": 3, "expected_remote_revision": "r3"}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := request(t, tc.client, h, tc.method, route, tc.body, tc.token, h.URL())
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("got %s, want HTTP %d", res.Status, tc.want)
			}
		})
	}
}

type docOverwriteBackend struct {
	*fakeBackend
	mount   model.MountID
	job     model.JobID
	commits chan model.DocOverwriteRequest
}

func (b *docOverwriteBackend) PreviewDocOverwrite(_ context.Context, mount model.MountID, id model.JobID) (model.DocOverwritePreview, error) {
	if mount != b.mount || id != b.job {
		return model.DocOverwritePreview{}, model.ErrVersionChanged
	}
	return model.DocOverwritePreview{Generation: 17, RemoteRevision: "revision:17", AssetCount: 2}, nil
}

func (b *docOverwriteBackend) OverwriteDoc(_ context.Context, mount model.MountID, req model.DocOverwriteRequest) error {
	if mount != b.mount || req.JobID != b.job || req.ExpectedGeneration != 17 || !req.Confirm {
		return model.ErrVersionChanged
	}
	b.commits <- req
	switch req.ExpectedRemoteRevision {
	case "revision:17":
		return nil
	case "unconfirmed":
		return model.ErrUnknownResult
	case "ineligible":
		return model.ErrUnsupportedContent
	default:
		return model.ErrVersionChanged
	}
}

func TestDocOverwriteRoutesBindConfirmationToPreviewVersions(t *testing.T) {
	h, b, c, csrf, _ := fixture(t)
	backend := &docOverwriteBackend{fakeBackend: b, mount: model.MountID(uuid.NewString()), job: model.JobID(uuid.NewString()), commits: make(chan model.DocOverwriteRequest, 4)}
	h.backend = backend
	route := "/api/mounts/" + string(backend.mount) + "/uploads/" + string(backend.job) + "/overwrite"
	res := request(t, c, h, "GET", "/api/status", nil, "", "")
	var capabilities map[string]any
	err := json.NewDecoder(res.Body).Decode(&capabilities)
	res.Body.Close()
	if err != nil || capabilities["can_overwrite_doc"] != true {
		t.Fatalf("missing desktop capability: %v, %v", capabilities, err)
	}
	res = request(t, c, h, "GET", route, nil, "", "")
	var preview model.DocOverwritePreview
	err = json.NewDecoder(res.Body).Decode(&preview)
	res.Body.Close()
	if res.StatusCode != 200 || err != nil || preview != (model.DocOverwritePreview{Generation: 17, RemoteRevision: "revision:17", AssetCount: 2}) || len(backend.commits) != 0 {
		t.Fatalf("read-only preview: %s, %+v, %v", res.Status, preview, err)
	}
	for _, tc := range []struct {
		query string
		body  map[string]any
	}{
		{"", map[string]any{"expected_generation": 17, "expected_remote_revision": "revision:17"}},
		{"", map[string]any{"confirm": true, "expected_remote_revision": "revision:17"}},
		{"", map[string]any{"confirm": true, "expected_generation": 17}},
		{"", map[string]any{"confirm": true, "expected_generation": 17, "expected_remote_revision": "revision:17", "job_id": uuid.NewString()}},
		{"?force=true", map[string]any{"confirm": true, "expected_generation": 17, "expected_remote_revision": "revision:17"}},
	} {
		res = request(t, c, h, "POST", route+tc.query, tc.body, csrf, h.URL())
		res.Body.Close()
		if res.StatusCode != 400 || len(backend.commits) != 0 {
			t.Fatalf("invalid confirmation %v reached backend: %s", tc.body, res.Status)
		}
	}
	for _, tc := range []struct {
		revision string
		status   int
		code     string
	}{
		{"revision:17", 200, ""},
		{"older-revision", 409, "overwrite_version_changed"},
		{"unconfirmed", 409, "overwrite_unconfirmed"},
		{"ineligible", 422, "overwrite_unsupported"},
	} {
		res = request(t, c, h, "POST", route, map[string]any{"confirm": true, "expected_generation": 17, "expected_remote_revision": tc.revision}, csrf, h.URL())
		var out map[string]any
		err = json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if res.StatusCode != tc.status || err != nil || tc.code == "" && out["verified"] != true || tc.code != "" && out["code"] != tc.code {
			t.Fatalf("commit result for %q: %s, %v, %v", tc.revision, res.Status, out, err)
		}
		select {
		case got := <-backend.commits:
			if got.ExpectedRemoteRevision != tc.revision {
				t.Fatalf("commit revision changed: %+v", got)
			}
		default:
			t.Fatalf("commit did not reach backend for %q", tc.revision)
		}
	}
}
