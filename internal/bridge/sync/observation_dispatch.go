package syncer

import (
	"context"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
)

func (d *backgroundDispatcher) admitDueObservations(now time.Time) {
	ops, err := d.e.store.PendingCreates(d.ctx)
	if err != nil {
		return
	}
	pendingRepairs := make(map[string]bool)
	for _, op := range ops {
		documentRepair := op.Kind == model.KindDocx && op.CheckReason == "content_mismatch" &&
			(op.State == "bound" || op.State == "renaming") && op.Token != ""
		if documentRepair {
			pendingRepairs[op.ID] = true
		}
		if op.RecoveryVersion == 0 || now.Before(op.NextCheckAt) {
			continue
		}
		if _, exists := d.entries[op.EntryID]; exists {
			continue
		}
		if op.ObservationReady || documentRepair && !now.Before(d.createRepairAfter[op.ID]) {
			if ready, err := d.e.store.JobOnlineDue(d.ctx, op.JobID, now); err != nil || !ready {
				continue
			}
			if documentRepair {
				d.createRepairAfter[op.ID] = now.Add(15 * time.Second)
			}
			d.admit(op.EntryID, op.Generation)
			continue
		}
		if op.NeedsAttention && !op.AllowsPausedReadback() {
			continue
		}
		d.entries[op.EntryID] = &dispatchWork{cutoff: op.Generation, epoch: d.epoch, queued: true, observeOnly: true}
		d.queue = append(d.queue, op.EntryID)
	}
	for id := range d.createRepairAfter {
		if !pendingRepairs[id] {
			delete(d.createRepairAfter, id)
		}
	}
}

func (d *backgroundDispatcher) observePass(id model.EntryID) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.e.opt.BackgroundTimeout)
	defer cancel()
	ctx, unlock, err := d.e.entryLock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	jobs, err := d.e.store.Pending(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.EntryID != id {
			continue
		}
		op, err := d.e.store.CreateForJob(ctx, j.ID)
		if err != nil {
			return err
		}
		now := d.e.now()
		if op.NeedsAttention && !op.AllowsPausedReadback() || op.ObservationReady || now.Before(op.NextCheckAt) {
			return nil
		}
		if ready, err := d.e.store.JobOnlineDue(ctx, j.ID, now); err != nil || !ready {
			return err
		}
		if err = d.e.check(ctx); err != nil {
			return d.e.failedCreateCheck(ctx, op, creationCheckReason(err), online.AtPhase(err, "create", "identity_check"))
		}
		return d.e.observePendingCreation(ctx, j, op)
	}
	return nil
}
