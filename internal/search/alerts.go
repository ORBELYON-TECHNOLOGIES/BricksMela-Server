package search

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/riverqueue/river"

	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
)

// AlertArgs tells tenants whose saved searches match a listing that just
// went live (ALERT-01): within 2 minutes, or at the end of quiet hours; no
// duplicate alerts; at most 3 alert pushes a day.
type AlertArgs struct {
	ListingID string `json:"listingId"`
}

func (AlertArgs) Kind() string { return "search.alert" }
func (AlertArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueUrgent, MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByPeriod: 10 * time.Minute}}
}

// AlertWorker runs AlertArgs jobs.
type AlertWorker struct {
	river.WorkerDefaults[AlertArgs]
	S *Service
}

func (w *AlertWorker) Work(ctx context.Context, job *river.Job[AlertArgs]) error {
	s := w.S
	st := s.d.S()
	if !st.Bool(settings.FeatureSavedSearchAlerts) {
		return nil
	}
	matches, err := s.MatchSaved(ctx, job.Args.ListingID)
	if err != nil || len(matches) == 0 {
		return err
	}
	cards, err := s.Cards(ctx, []string{job.Args.ListingID})
	if err != nil {
		return err
	}
	card, ok := cards[job.Args.ListingID]
	if !ok {
		return nil
	}
	notified := map[string]bool{}
	for _, m := range matches {
		savedID, userID, _ := strings.Cut(m, "|")
		if notified[userID] {
			continue // one alert per user per listing, even with several matching searches
		}
		fresh, err := s.d.KV.SetNX(ctx, "alert:"+userID+":"+job.Args.ListingID, []byte{1}, 30*24*time.Hour)
		if err != nil {
			return err
		}
		if !fresh {
			continue
		}
		if _, ok, err := s.d.KV.Daily(ctx, "alerts:"+userID, st.Int(settings.AlertsPerDay)); err != nil {
			// Not sent: the mark goes, so the job's next try alerts this user.
			_ = s.d.KV.Del(context.WithoutCancel(ctx), "alert:"+userID+":"+job.Args.ListingID)
			return err
		} else if !ok {
			continue
		}
		notified[userID] = true
		if err := s.d.Jobs.Insert(ctx, notify.PushArgs{UserID: userID, Type: "savedSearch", RespectQuiet: true,
			Title: "New match for your saved search", Body: card.Name + " in " + card.City + " is now available.",
			Data: map[string]string{"listingId": job.Args.ListingID, "savedSearchId": savedID}}, nil); err != nil {
			// Not queued: forget the mark so the retried job sends it (REL-01).
			// If the mark cannot be removed either, the retry would skip this
			// user without a trace: say so, with both causes.
			if derr := s.d.KV.Del(context.WithoutCancel(ctx), "alert:"+userID+":"+job.Args.ListingID); derr != nil {
				slog.Error("saved-search alert lost: not queued and its mark not removed",
					"listing", job.Args.ListingID, "savedSearch", savedID, "err", errors.Join(err, derr))
			}
			return err
		}
		// The alert is queued. last_alert_at only records when; failing the
		// job for it would retry a job that then skips this user (the mark
		// above), so a failed write is reported and the job carries on.
		if _, err := s.d.Pool.Exec(ctx, `UPDATE search.saved_searches SET last_alert_at = $2 WHERE id = $1`, savedID, s.d.Now()); err != nil {
			slog.Warn("saved search: time of last alert not stored", "savedSearch", savedID, "err", err)
		}
	}
	return nil
}

// WarmArgs pre-builds ranked snapshots for the most searched places (section
// 22.1: warm before asked), so their first page is a snapshot read.
type WarmArgs struct{}

func (WarmArgs) Kind() string { return "search.warm" }
func (WarmArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, UniqueOpts: river.UniqueOpts{ByPeriod: 50 * time.Second}}
}

// WarmWorker runs WarmArgs jobs.
type WarmWorker struct {
	river.WorkerDefaults[WarmArgs]
	S *Service
}

func (w *WarmWorker) Work(ctx context.Context, _ *river.Job[WarmArgs]) error {
	s := w.S
	rows, err := s.d.Pool.Query(ctx, `SELECT place_id FROM search.place_stats WHERE day >= $1
		GROUP BY place_id ORDER BY sum(searches) DESC LIMIT 50`, ist.Date(s.d.Now()).AddDate(0, 0, -1))
	if err != nil {
		return err
	}
	var places []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		places = append(places, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	dict := s.loc.Dict()
	for _, id := range places {
		q, err := ParseQuery(map[string][]string{"placeId": {id}}, dict)
		if err != nil {
			continue
		}
		key, err := s.snapshotKey(ctx, q)
		if err != nil {
			return err
		}
		// ranked keeps an existing snapshot and builds a missing one.
		if _, err := s.ranked(ctx, q, key); err != nil {
			return err
		}
	}
	return nil
}
