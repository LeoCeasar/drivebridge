package store

import (
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
)

// Operation checkpoints and reviewed snapshots are durable content references.
func jobSnapshotReferences(j jobRecord) ([]model.SnapshotID, error) {
	ids := []model.SnapshotID{j.Job.BaseRemote, j.ConfirmedSnapshot}
	for _, operation := range j.Operations {
		var payload struct {
			Before model.SnapshotID `json:"before_snapshot"`
		}
		if len(operation.Payload) > 0 {
			if err := json.Unmarshal(operation.Payload, &payload); err != nil {
				return nil, err
			}
		}
		ids = append(ids, payload.Before)
	}
	for _, raw := range j.Results {
		var result struct {
			After model.SnapshotID `json:"after_snapshot"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		ids = append(ids, result.After)
	}
	for _, review := range j.DocWrites {
		ids = append(ids, review.Before)
		if review.Observation != nil {
			ids = append(ids, review.Observation.Snapshot, review.Observation.AcceptedSnapshot)
		}
	}
	return ids, nil
}
