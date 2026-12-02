package manager

import (
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestArtifactPinsRejectCrossPlatformAndIncompleteSigningProof(t *testing.T) {
	mac := "a8f652c2a62577a152467a983ec60548570fb0a08715e95fa3f579438c81885b"
	linux := "a2f55a5b7cb618f2635e1034f4e8196146c9c055c3995035322ba14382be66ba"
	signed := strings.Repeat("1", 64)
	for _, tc := range []struct {
		platform, actual, post, upstream string
		want                             bool
	}{{"darwin/arm64", mac, "", "", true}, {"linux/amd64", linux, "", "", true}, {"linux/amd64", mac, "", "", false}, {"darwin/arm64", signed, signed, mac, true}, {"darwin/arm64", signed, signed, "", false}, {"darwin/arm64", signed, signed, linux, false}, {"darwin/arm64", mac, signed, mac, false}, {"darwin/arm64", mac, "", mac, false}, {"darwin/arm64", signed, "BAD", mac, false}, {"unsupported/arm64", signed, signed, mac, false}} {
		if got := artifactAccepted(tc.platform, tc.actual, tc.post, tc.upstream); got != tc.want {
			t.Fatalf("artifact policy mismatch for %s signed=%v", tc.platform, tc.post != "")
		}
	}
}

func TestWindowsPinnedCLIGrantsDocumentRangeAndOverwrite(t *testing.T) {
	const windows = "windows/amd64"
	winHash := officialCLIHashes[windows]
	macHash := officialCLIHashes["darwin/arm64"]
	signedHash := strings.Repeat("1", 64)
	for _, tc := range []struct {
		name, actual, signed, upstream string
		allowed                        bool
	}{
		{"official CLI", winHash, "", "", true},
		{"packaged signed CLI", signedHash, signedHash, winHash, true},
		{"different executable", macHash, "", "", false},
		{"different upstream", signedHash, signedHash, macHash, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grants := grantsForCLIArtifact(windows, tc.actual, tc.signed, tc.upstream)
			if !tc.allowed {
				if len(grants) != 0 {
					t.Fatal("untrusted executable received write grants")
				}
				return
			}
			for _, required := range []struct{ kind, route string }{
				{model.OperationBlockReplaceRange, cloud.ShortcutXMLRoute},
				{model.OperationDocOverwrite, cloud.ShortcutMarkdownRoute},
				{model.OperationBlockUpdateTextBatch, cloud.NativeDocTextRoute},
			} {
				found := false
				for _, grant := range grants {
					if grant.Descriptor.Kind == required.kind && grant.Descriptor.Route == required.route && grant.Verified &&
						grant.CLISourceRevision == cloud.CLIRevision && strings.Contains(grant.Evidence, "native-platform-not-verified") {
						found = true
					}
				}
				if !found {
					t.Errorf("Windows CLI lacks the protocol grant for %s", required.kind)
				}
			}
		})
	}
}
