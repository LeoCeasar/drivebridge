package store

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const docWritePlannerVersion = 2

// ReplanUnsentDocsAfterPlannerUpgrade retries prior mapping failures once per
// planner version. Any evidence of cloud dispatch leaves the journal untouched.
func (s *Store) ReplanUnsentDocsAfterPlannerUpgrade(ctx context.Context) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		var prior int
		err := get(tx, "meta", "doc_write_planner_version", &prior)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if prior >= docWritePlannerVersion {
			return nil
		}
		createJobs := make(map[model.JobID]bool)
		if err := each[model.CreateOp](tx, "createops", func(op model.CreateOp) error {
			createJobs[op.JobID] = true
			return nil
		}); err != nil {
			return err
		}
		var ready []model.JobID
		if err := each[jobRecord](tx, "jobs", func(r jobRecord) error {
			j := r.Job
			if j.State != model.StatusBlocked || j.BaseRemote == "" || r.Superseded ||
				r.ErrorCode != "unsupported_content" || r.Diagnostic == nil ||
				(r.Diagnostic.Kind != "ambiguous_mapping" && r.Diagnostic.Kind != "protected_cloud_block") ||
				r.HumanResolution || r.ResolutionOrigin != "" || !unsentJob(r) || createJobs[j.ID] ||
				r.Online != nil && cancelPause(r.Online.PausedReason) {
				return nil
			}
			entry, err := liveJobEntry(tx, r)
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Kind == model.KindDocx && entry.Token != "" && entry.Generation == j.Generation && entry.FrozenBy == "" {
				ready = append(ready, j.ID)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, id := range ready {
			if err := resumeJobTx(tx, id); err != nil {
				return err
			}
		}
		return put(tx, "meta", "doc_write_planner_version", docWritePlannerVersion)
	})
}
