package deployment

func (d *DeployJob) deployAllAtOnce() error {
	log := d.logger.New("fn", "deployAllAtOnce")
	log.Info("starting all-at-once deployment")

	// The counts are those of the old release now, not those of when the deployment was made: the
	// app can have been scaled since.
	counts := make(map[string]int, len(d.oldFormation.Processes))
	for typ, count := range d.oldFormation.Processes {
		// only scale new processes which still exist
		if _, ok := d.newRelease.Processes[typ]; !ok {
			continue
		}
		if moved := d.newFormation.Processes[typ]; count == 0 && moved > 0 && d.Processes[typ] > 0 {
			count = moved // by an earlier run of this deployment
		}
		counts[typ] = count
	}
	d.newFormation.Processes = counts
	log.Info("scaling up new formation", "release.id", d.NewReleaseID, "processes", d.newFormation.Processes)
	if err := d.scaleNewRelease(); err != nil {
		log.Error("error scaling up new formation", "release.id", d.NewReleaseID, "err", err)
		return err
	}

	log.Info("scaling old formation to zero", "release.id", d.OldReleaseID)
	for typ := range d.oldRelease.Processes {
		d.oldFormation.Processes[typ] = 0
	}
	if err := d.scaleOldRelease(false); err != nil {
		// the new jobs have now started and they are up, so return
		// ErrSkipRollback (rolling back doesn't make a ton of sense
		// because it involves stopping the new working jobs).
		log.Error("error scaling old formation to zero", "release.id", d.OldReleaseID, "err", err)
		return ErrSkipRollback{err.Error()}
	}

	// treat the deployment as finished now (rather than waiting for the
	// jobs to actually stop) as we can trust that the scheduler will
	// actually kill the jobs, so no need to delay the deployment.
	log.Info("finished all-at-once deployment")
	return nil
}
