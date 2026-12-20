package core

import (
	"context"
	"encoding/hex"
	"log/slog"
	"time"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/platform/settings"
)

// Scraping protection (ACCESS-04): listing reads are counted per endpoint in
// a sliding 5-minute window by account, device and network. Past the limit
// the subject is blocked with growing waits and flagged for staff; a network
// recovers early through a Turnstile challenge.
//
// Indian mobile networks put many people behind one address (carrier NAT),
// so a network is limited only for guests: loosely when the app identifies
// its device, and at the base limit when nothing identifies the caller (a
// script), which is blocked within the limit.
const (
	guardWindow  = 5 * time.Minute
	guardFirst   = 5 * time.Minute
	guardMax     = 2 * time.Hour
	guardMemory  = 24 * time.Hour // strikes are forgotten after a quiet day
	networkScale = 20             // guests with a device, sharing one network
)

// GuardedEndpoints are the reads a scraper would page through.
var GuardedEndpoints = []string{"details", "search"}

type guardSubject struct {
	key, kind, userID string
	limit             int
}

// Guard counts one read of endpoint and refuses it with 429 and Retry-After
// while the caller is blocked.
func (d *Deps) Guard(ctx context.Context, endpoint string) error {
	limit := d.S().Int(settings.RateScrape)
	c := httpx.ClientOf(ctx)
	var subjects []guardSubject
	p, signedIn := auth.From(ctx)
	if signedIn {
		subjects = append(subjects, guardSubject{"u:" + p.UserID, "account", p.UserID, limit})
	}
	if c.Device != "" {
		subjects = append(subjects, guardSubject{"d:" + d.hashed("device", c.Device), "device", "", limit})
	}
	if c.IP != "" && !signedIn {
		// Separate counts, so app guests never use up a script's budget.
		network, networkLimit := "n0:", limit
		if c.Device != "" {
			network, networkLimit = "n1:", limit*networkScale
		}
		subjects = append(subjects, guardSubject{network + d.hashed("network", c.Network()), "network", "", networkLimit})
	}
	err := d.guard(ctx, endpoint, subjects)
	if kv.IsDown(err) {
		return nil // Redis outage: nothing to count against; reads carry on
	}
	return err
}

func (d *Deps) guard(ctx context.Context, endpoint string, subjects []guardSubject) error {
	for _, s := range subjects {
		block := "scrape:block:" + endpoint + ":" + s.key
		if wait, err := d.KV.TTL(ctx, block); err != nil {
			return err
		} else if wait > 0 {
			return d.blocked(s, wait)
		}
		ok, err := d.KV.Window(ctx, "scrape:win:"+endpoint+":"+s.key, s.limit, guardWindow)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		// Each new block doubles the wait: 5, 10, 20 ... minutes, at most 2 hours.
		strikes, err := d.KV.Strikes(ctx, "scrape:strikes:"+s.key, guardMemory)
		if err != nil {
			return err
		}
		wait := min(guardFirst<<min(strikes-1, 10), guardMax)
		if err := d.KV.Set(ctx, block, []byte{1}, wait); err != nil {
			return err
		}
		d.flag(ctx, s, endpoint)
		return d.blocked(s, wait)
	}
	return nil
}

func (d *Deps) blocked(s guardSubject, wait time.Duration) error {
	if s.kind == "network" {
		return apperr.Retry(apperr.ChallengeRequired, wait)
	}
	return apperr.Retry(apperr.RateLimited, wait)
}

// hashed keeps devices and networks as keyed hashes, never raw.
func (d *Deps) hashed(kind, value string) string {
	return hex.EncodeToString(d.Cipher.Index("guard:"+kind, value))[:32]
}

var flagSlots = make(chan struct{}, 16)

// flag records the block for staff (admin.abuse_flags), off the request path.
func (d *Deps) flag(ctx context.Context, s guardSubject, endpoint string) {
	now := d.Now()
	var user any
	if s.userID != "" {
		user = s.userID
	}
	// A refused request must stay cheap: at most flagSlots of these writes
	// run at once, so a flood of blocked requests cannot pile up goroutines
	// and database work. A flag dropped here is written by the subject's
	// next block.
	select {
	case flagSlots <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-flagSlots }()
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if _, err := d.Pool.Exec(c, `INSERT INTO admin.abuse_flags (subject, kind, user_id, endpoint, first_at, last_at)
			VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (subject) DO UPDATE SET blocks = abuse_flags.blocks + 1, endpoint = excluded.endpoint, last_at = excluded.last_at`,
			s.key, s.kind, user, endpoint, now); err != nil {
			slog.Warn("scraping flag not saved", "err", err)
		}
	}()
}

// ClearNetwork lifts a network's blocks after a passed Turnstile challenge.
func (d *Deps) ClearNetwork(ctx context.Context, ip string) error {
	var keys []string
	for _, prefix := range []string{"n0:", "n1:"} {
		key := prefix + d.hashed("network", ip)
		keys = append(keys, "scrape:strikes:"+key)
		for _, e := range GuardedEndpoints {
			keys = append(keys, "scrape:block:"+e+":"+key, "scrape:win:"+e+":"+key)
		}
	}
	return d.KV.Del(ctx, keys...)
}
