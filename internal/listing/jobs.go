package listing

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/search"
)

// AvailabilityArgs runs the availability check of BR-27 (hourly): a reminder
// 7 days after the last confirmation; 3 days later 'Not confirmed recently'
// and lower ranking; 14 days after the reminder, paused until confirmed.
type AvailabilityArgs struct{}

func (AvailabilityArgs) Kind() string { return "listing.availability" }
func (AvailabilityArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, UniqueOpts: river.UniqueOpts{ByPeriod: 30 * time.Minute}}
}

// AvailabilityWorker runs AvailabilityArgs jobs.
type AvailabilityWorker struct {
	river.WorkerDefaults[AvailabilityArgs]
	S *Service
}

func (w *AvailabilityWorker) Work(ctx context.Context, _ *river.Job[AvailabilityArgs]) error {
	s := w.S
	st := s.d.S()
	now := s.d.Now()
	day := 24 * time.Hour
	reminder := time.Duration(st.Int(settings.ReminderDays)) * day
	notConfirmed := time.Duration(st.Int(settings.NotConfirmedDays)) * day
	pause := time.Duration(st.Int(settings.PauseDays)) * day

	// 1. Reminders.
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text FROM listing.listings WHERE status = 'live' AND reminder_sent_at IS NULL
		AND coalesce(last_confirmed_at, published_at) <= $1 LIMIT 1000`, now.Add(-reminder))
	if err != nil {
		return err
	}
	remind, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range remind {
		err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			l, err := s.GetForUpdate(ctx, tx, id)
			if err != nil || l.Status != domain.Live || l.ReminderSentAt != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE listing.listings SET reminder_sent_at = $2 WHERE id = $1`, id, now); err != nil {
				return err
			}
			if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: l.PublisherID, Type: "availability",
				Title: "Is it still available?", Body: "Confirm " + l.Content.Name + " in one tap to keep it ranked well.",
				Data: map[string]string{"listingId": id, "action": "confirmAvailable"}}); err != nil {
				return err
			}
			return notify.UserEmailTx(ctx, s.d, tx, l.PublisherID, "Is your property still available?",
				"Hello,\n\nPlease confirm that "+l.Content.Name+" is still available, from the Listings tab in the BricksMela app. Unconfirmed listings rank lower and are paused after a while.")
		})
		if err != nil {
			return err
		}
	}

	// 2. Not confirmed recently, then 3. paused.
	ch := &search.Changes{}
	// On every way out: listings changed before a later one failed are
	// already committed, and a retry would not see them as changed.
	defer ch.Publish(ctx, s.d.KV)
	for _, step := range []struct {
		from, to string
		after    time.Duration
	}{
		{domain.Live, domain.LiveNotConfirmed, notConfirmed},
		{domain.LiveNotConfirmed, domain.PausedNotConfirmed, pause},
	} {
		rows, err := s.d.Pool.Query(ctx, `SELECT id::text FROM listing.listings WHERE status = $1 AND reminder_sent_at <= $2 LIMIT 1000`,
			step.from, now.Add(-step.after))
		if err != nil {
			return err
		}
		list, err := db.Strings(rows)
		if err != nil {
			return err
		}
		for _, id := range list {
			err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
				l, err := s.GetForUpdate(ctx, tx, id)
				if err != nil || l.Status != step.from {
					return err
				}
				return s.Transition(ctx, tx, ch, l, step.to, "system", "")
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// RetentionArgs deletes what the retention rules end (daily): listings
// paused for an expired plan beyond N days (BR-15), drafts past their
// lifetime, abandoned photo uploads and expired one-time codes.
type RetentionArgs struct{}

func (RetentionArgs) Kind() string                 { return "listing.retention" }
func (RetentionArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueDefault} }

// RetentionWorker runs RetentionArgs jobs.
type RetentionWorker struct {
	river.WorkerDefaults[RetentionArgs]
	S *Service
}

// draftNotice: a draft's owner is reminded this long before it is deleted
// (LIST-13: reminder on day 23 of 30).
const draftNotice = 7 * 24 * time.Hour

func (w *RetentionWorker) Work(ctx context.Context, _ *river.Job[RetentionArgs]) error {
	s := w.S
	now := s.d.Now()
	drafts := time.Duration(s.d.S().Int(settings.DraftLifetimeDays)) * 24 * time.Hour
	if err := w.remindDrafts(ctx, now, drafts); err != nil {
		return err
	}
	// A draft goes only after its reminder, sent since its last edit and at
	// least draftNotice ago.
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text FROM listing.listings
		WHERE (status = 'pausedPlanExpired' AND paused_until < $1)
			OR (status = 'draft' AND updated_at < $2 AND draft_reminded_at >= updated_at AND draft_reminded_at <= $3)
			OR (status = 'rejected' AND updated_at < $4) LIMIT 2000`,
		now, now.Add(-drafts), now.Add(-draftNotice), now.Add(-purgeAfter))
	if err != nil {
		return err
	}
	ch := &search.Changes{}
	// On every way out: listings changed before a later one failed are
	// already committed, and a retry would not see them as changed.
	defer ch.Publish(ctx, s.d.KV)
	list, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			l, err := s.GetForUpdate(ctx, tx, id)
			if err != nil || l.Status == domain.Deleted {
				return err
			}
			return s.Transition(ctx, tx, ch, l, domain.Deleted, "system", "retention")
		})
		if err != nil {
			return err
		}
	}
	// Uploads that never joined their listing are removed after a day.
	rows, err = s.d.Pool.Query(ctx, `SELECT p.listing_id::text FROM media.photos p JOIN listing.listings l ON l.id = p.listing_id
		WHERE p.created_at < $1 AND NOT (l.content->'photos' @> jsonb_build_array(jsonb_build_object('id', p.id::text)))
			AND (l.pending_content IS NULL OR NOT (l.pending_content->'photos' @> jsonb_build_array(jsonb_build_object('id', p.id::text))))
		GROUP BY p.listing_id LIMIT 500`, now.Add(-24*time.Hour))
	if err != nil {
		return err
	}
	list, err = db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		if err := s.d.Jobs.Insert(ctx, OrphanPhotoArgs{ListingID: id}, nil); err != nil {
			return err
		}
	}
	if err := s.purgeDocuments(ctx, now); err != nil {
		return err
	}
	// PRIV-10: 30 days after deletion nothing of the listing's content is
	// kept (signed declarations, invoices and the audit log are legal
	// records kept apart, PRIV-05).
	if _, err := s.d.Pool.Exec(ctx, `UPDATE listing.listings SET content = '{}'::jsonb, pending_content = NULL, name = '', status_note = NULL
		WHERE status = 'deleted' AND deleted_at < $1 AND (content <> '{}'::jsonb OR name <> '')`, now.Add(-purgeAfter)); err != nil {
		return err
	}
	_, err = s.d.Pool.Exec(ctx, `DELETE FROM identity.otps WHERE expires_at < $1`, now.Add(-24*time.Hour))
	return err
}

// purgeAfter is how long rejected and deleted listing data is kept (PRIV-10).
const purgeAfter = 30 * 24 * time.Hour

// remindDrafts tells owners of drafts untouched for the lifetime less the
// notice that the draft will be deleted unless they continue it. An edit
// resets both the reminder and the deletion.
func (w *RetentionWorker) remindDrafts(ctx context.Context, now time.Time, lifetime time.Duration) error {
	s := w.S
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text FROM listing.listings WHERE status = 'draft' AND updated_at < $1
		AND (draft_reminded_at IS NULL OR draft_reminded_at < updated_at) LIMIT 2000`, now.Add(-max(lifetime-draftNotice, 0)))
	if err != nil {
		return err
	}
	list, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			l, err := s.GetForUpdate(ctx, tx, id)
			if err != nil || l.Status != domain.Draft {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE listing.listings SET draft_reminded_at = $2 WHERE id = $1`, id, now); err != nil {
				return err
			}
			name := l.Content.Name
			if name == "" {
				name = "Your draft listing"
			}
			deleteAt := l.UpdatedAt.Add(lifetime)
			if deleteAt.Before(now.Add(draftNotice)) {
				deleteAt = now.Add(draftNotice)
			}
			when := ist.Date(deleteAt).Format("2 Jan 2006")
			body := name + " has not been edited for a while and will be deleted on " + when + " unless you continue it."
			if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: l.PublisherID, Type: "listingStatus",
				Title: "Finish your listing", Body: body, Data: map[string]string{"listingId": id}}); err != nil {
				return err
			}
			return notify.UserEmailTx(ctx, s.d, tx, l.PublisherID, "Your draft listing will be deleted soon",
				"Hello,\n\n"+body+" Open Listings in the BricksMela app to finish it.")
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// OrphanPhotoArgs removes a listing's photos that are no longer used.
type OrphanPhotoArgs struct {
	ListingID string `json:"listingId"`
}

func (OrphanPhotoArgs) Kind() string { return "listing.orphanPhotos" }
func (OrphanPhotoArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, UniqueOpts: river.UniqueOpts{ByArgs: true, ByPeriod: time.Hour}}
}

// OrphanPhotoWorker runs OrphanPhotoArgs jobs.
type OrphanPhotoWorker struct {
	river.WorkerDefaults[OrphanPhotoArgs]
	S *Service
}

func (w *OrphanPhotoWorker) Work(ctx context.Context, job *river.Job[OrphanPhotoArgs]) error {
	s := w.S
	l, err := s.Get(ctx, s.d.Pool, job.Args.ListingID)
	if err != nil {
		return nil
	}
	keep := map[string]bool{}
	for _, p := range l.Content.Photos {
		keep[p.ID] = true
	}
	if l.PendingContent != nil {
		for _, p := range l.PendingContent.Photos {
			keep[p.ID] = true
		}
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, upload_key, coalesce(object_key, '') FROM media.photos WHERE listing_id = $1 AND created_at < $2`,
		l.ID, s.d.Now().Add(-24*time.Hour))
	if err != nil {
		return err
	}
	type photo struct{ id, upload, object string }
	var drop []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.id, &p.upload, &p.object); err != nil {
			rows.Close()
			return err
		}
		if !keep[p.id] {
			drop = append(drop, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range drop {
		if err := s.d.Objects.Delete(ctx, s.d.Cfg.R2UploadBucket, p.upload); err != nil {
			return err
		}
		if p.object != "" {
			for _, key := range []string{p.object, ThumbKey(p.object)} {
				if err := s.d.Objects.Delete(ctx, s.d.Cfg.R2PrivateBucket, key); err != nil {
					return err
				}
			}
		}
		if _, err := s.d.Pool.Exec(ctx, `DELETE FROM media.photos WHERE id = $1`, p.id); err != nil {
			return err
		}
	}
	return nil
}

// RelocateArgs re-places live listings after staff add or change a locality
// (section 21.4 A): listings in its PIN codes, or filed under it, are put in
// search again with the curated locality, city and centre.
type RelocateArgs struct {
	LocalityID string   `json:"localityId"`
	Pincodes   []string `json:"pincodes"`
}

func (RelocateArgs) Kind() string { return "listing.relocate" }
func (RelocateArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 10}
}

// RelocateWorker runs RelocateArgs jobs.
type RelocateWorker struct {
	river.WorkerDefaults[RelocateArgs]
	S *Service
}

func (w *RelocateWorker) Work(ctx context.Context, job *river.Job[RelocateArgs]) error {
	s := w.S
	// The staff edit must be in this process's dictionary first.
	if err := s.loc.Load(ctx); err != nil {
		return err
	}
	pins := job.Args.Pincodes
	if pins == nil {
		pins = []string{}
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text FROM listing.listings WHERE status IN ('live', 'liveNotConfirmed')
		AND (pincode = ANY ($1) OR locality_id::text = $2) LIMIT 20000`, pins, job.Args.LocalityID)
	if err != nil {
		return err
	}
	ch := &search.Changes{}
	// On every way out: listings changed before a later one failed are
	// already committed, and a retry would not see them as changed.
	defer ch.Publish(ctx, s.d.KV)
	list, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			l, err := s.GetForUpdate(ctx, tx, id)
			if err != nil {
				return err
			}
			return s.Sync(ctx, tx, ch, l)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
