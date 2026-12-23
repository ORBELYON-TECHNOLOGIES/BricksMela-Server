package listing

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/bbrks/go-blurhash"
	gwebp "github.com/gen2brain/webp"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/objectstore"
	"bricksmela/backend/internal/providers/safety"
	"bricksmela/backend/internal/search"
)

// Photo rules (section 5.6, SEC-10): WebP only, at most 100 KB and 1600 px,
// signed for exact type and size, checked by content, metadata removed,
// processed in the worker.
const (
	maxPhotoBytes = 102400
	maxPhotoSide  = 1600
	minPhotoSide  = 200
	uploadURLTTL  = 10 * time.Minute
	// The thumbnail on cards and lists: 400 px WebP of about 15 KB (MEDIA-05).
	thumbSide     = 400
	thumbMaxBytes = 30 * 1024
	processDelay  = 5 * time.Second
	processWindow = uploadURLTTL + 5*time.Minute
)

// UploadRequest asks for one signed upload URL.
type UploadRequest struct {
	Bytes       int    `json:"bytes"`
	ContentType string `json:"contentType"`
	Label       string `json:"label"`
}

// Upload is one signed upload slot.
type Upload struct {
	PhotoID   string    `json:"photoId"`
	UploadURL string    `json:"uploadUrl"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// UploadURLs creates photo records and signed upload URLs locked to WebP and
// the exact size (MEDIA-01).
func (s *Service) UploadURLs(ctx context.Context, p auth.Principal, listingID string, reqs []UploadRequest) ([]Upload, error) {
	if len(reqs) == 0 || len(reqs) > 10 {
		return nil, apperr.Field("photos", "Send 1 to 10 photos.")
	}
	for _, r := range reqs {
		if r.ContentType != "image/webp" {
			return nil, apperr.Field("contentType", "Photos must be WebP.")
		}
		if r.Bytes <= 0 || r.Bytes > maxPhotoBytes {
			return nil, apperr.Field("bytes", "Each photo must be at most 100 KB.")
		}
		if !domain.In(r.Label, domain.PhotoLabels) {
			return nil, apperr.Field("label", "Unknown room label.")
		}
	}
	if err := s.ids.RequireActive(ctx, p.UserID); err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "photo:upload", s.d.S().Int(settings.RateUploads)); err != nil {
		return nil, err
	}
	maxPhotos := s.d.S().Int(settings.MaxPhotos)
	var out []Upload
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, listingID, p.UserID)
		if err != nil {
			return err
		}
		if !domain.CanEdit(l.Status) {
			return apperr.Msg(apperr.Conflict, "This listing cannot be edited now.")
		}
		// Uploads not yet placed in the listing count too, so the limit cannot
		// be dodged; abandoned ones are cleaned up after a day.
		var existing int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM media.photos WHERE listing_id = $1 AND state <> 'rejected'
			AND (id::text = ANY ($2) OR created_at > $3)`, l.ID, photoIDs(&l.Content), s.d.Now().Add(-24*time.Hour)).Scan(&existing); err != nil {
			return err
		}
		if existing+len(reqs) > maxPhotos*2 {
			return apperr.Msg(apperr.Validation, fmt.Sprintf("A listing can have at most %d photos.", maxPhotos))
		}
		now := s.d.Now()
		for _, r := range reqs {
			id := ids.New()
			key := "uploads/" + l.ID + "/" + id + ".webp"
			url, err := s.d.Objects.PresignPut(s.d.Cfg.R2UploadBucket, key, r.ContentType, int64(r.Bytes), uploadURLTTL)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO media.photos (id, listing_id, owner_id, label, upload_key, bytes, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`, id, l.ID, p.UserID, r.Label, key, r.Bytes, now); err != nil {
				return err
			}
			if err := s.d.Jobs.InsertTx(ctx, tx, PhotoProcessArgs{PhotoID: id, Deadline: now.Add(processWindow)},
				&river.InsertOpts{ScheduledAt: now.Add(processDelay)}); err != nil {
				return err
			}
			out = append(out, Upload{PhotoID: id, UploadURL: url, ExpiresAt: now.Add(uploadURLTTL)})
		}
		return nil
	})
	return out, err
}

// Jobs

// PhotoProcessArgs checks one uploaded photo.
type PhotoProcessArgs struct {
	PhotoID  string    `json:"photoId"`
	Deadline time.Time `json:"deadline"`
}

func (PhotoProcessArgs) Kind() string { return "photo.process" }
func (PhotoProcessArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueHeavy, MaxAttempts: 25}
}

// PhotoSafetyArgs runs the automatic safety check on one photo (MEDIA-07).
type PhotoSafetyArgs struct {
	PhotoID string `json:"photoId"`
}

func (PhotoSafetyArgs) Kind() string { return "photo.safety" }
func (PhotoSafetyArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueHeavy, MaxAttempts: 12}
}

// CoverSyncArgs keeps a listing's public cover in step with its status.
type CoverSyncArgs struct {
	ListingID string `json:"listingId"`
}

func (CoverSyncArgs) Kind() string { return "listing.coverSync" }

// InsertOpts does not make the job unique: River counts a running or
// just-finished job as the duplicate, so a status change in the same moment
// (live, then paused) would queue nothing and leave the public cover out of
// step. The job is cheap when there is nothing to change.
func (CoverSyncArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 10}
}

// PhotoCleanupArgs removes a deleted listing's photos from storage.
type PhotoCleanupArgs struct {
	ListingID string `json:"listingId"`
}

func (PhotoCleanupArgs) Kind() string { return "listing.photoCleanup" }
func (PhotoCleanupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 10}
}

// PhotoWorker checks an upload by its content, removes metadata, computes
// the blur-hash and perceptual hash and moves it to private storage.
type PhotoWorker struct {
	river.WorkerDefaults[PhotoProcessArgs]
	S *Service
}

func (w *PhotoWorker) Work(ctx context.Context, job *river.Job[PhotoProcessArgs]) error {
	s := w.S
	var listingID, uploadKey, state string
	var declared int
	err := s.d.Pool.QueryRow(ctx, `SELECT listing_id, upload_key, state, bytes FROM media.photos WHERE id = $1`, job.Args.PhotoID).
		Scan(&listingID, &uploadKey, &state, &declared)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && state != "awaitingUpload") {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := s.d.Objects.Get(ctx, s.d.Cfg.R2UploadBucket, uploadKey, maxPhotoBytes)
	if errors.Is(err, objectstore.ErrNotFound) {
		if s.d.Now().After(job.Args.Deadline) {
			return s.rejectPhoto(ctx, job.Args.PhotoID, "not uploaded")
		}
		return river.JobSnooze(10 * time.Second)
	}
	if err != nil {
		if s.d.Now().After(job.Args.Deadline.Add(time.Hour)) {
			return s.rejectPhoto(ctx, job.Args.PhotoID, "unreadable")
		}
		return err
	}
	clean, img, err := inspectWebP(data)
	if err != nil || len(data) != declared {
		_ = s.d.Objects.Delete(ctx, s.d.Cfg.R2UploadBucket, uploadKey)
		return s.rejectPhoto(ctx, job.Args.PhotoID, "not a valid WebP photo")
	}
	bounds := img.Bounds()
	blur, err := blurhash.Encode(4, 3, thumbnail(img, 64))
	if err != nil {
		blur = ""
	}
	hash := phash(img)
	thumb, err := encodeThumb(img)
	if err != nil {
		return err
	}
	// R2 keeps only the main photo and its thumbnail (MEDIA-05).
	objectKey := "photos/" + listingID + "/" + job.Args.PhotoID + ".webp"
	thumbKey := ThumbKey(objectKey)
	if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PrivateBucket, objectKey, "image/webp", clean); err != nil {
		return err
	}
	if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PrivateBucket, thumbKey, "image/webp", thumb); err != nil {
		return err
	}
	check := s.d.S().Bool(settings.FeaturePhotoSafety)
	status := "ok"
	if check {
		status = "pending"
	}
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE media.photos SET state = 'ready', object_key = $2, thumb_key = $3, width = $4, height = $5,
				phash = $6, blurhash = $7, bytes = $8, safety_status = $9, updated_at = $10, thumb_bytes = $11
			WHERE id = $1 AND state = 'awaitingUpload'`,
			job.Args.PhotoID, objectKey, thumbKey, bounds.Dx(), bounds.Dy(), int64(hash), blur, len(clean), status, s.d.Now(), len(thumb)) // #nosec G115 -- the 64-bit hash is stored bit for bit in a bigint
		if err != nil || tag.RowsAffected() == 0 || !check {
			return err
		}
		return s.d.Jobs.InsertTx(ctx, tx, PhotoSafetyArgs{PhotoID: job.Args.PhotoID}, nil)
	})
	if err != nil {
		return err
	}
	_ = s.d.Objects.Delete(ctx, s.d.Cfg.R2UploadBucket, uploadKey)
	return s.d.Jobs.Insert(ctx, CoverSyncArgs{ListingID: listingID}, nil)
}

// ThumbKey is the object key of a photo's thumbnail.
func ThumbKey(objectKey string) string {
	return strings.TrimSuffix(objectKey, ".webp") + "-thumb.webp"
}

// encodeThumb makes the 400 px WebP thumbnail. Only the server's own decoded
// pixels reach the encoder; uploads are parsed by the memory-safe Go decoder.
func encodeThumb(img image.Image) ([]byte, error) {
	b := img.Bounds()
	src := img
	if max(b.Dx(), b.Dy()) > thumbSide {
		src = thumbnail(img, thumbSide)
	}
	var out bytes.Buffer
	for _, q := range []int{70, 55, 40} {
		out.Reset()
		if err := gwebp.Encode(&out, src, gwebp.Options{Quality: q, Method: 4}); err != nil {
			return nil, fmt.Errorf("thumbnail: %w", err)
		}
		if out.Len() <= thumbMaxBytes {
			break
		}
	}
	return out.Bytes(), nil
}

// PhotoSafetyWorker runs the nudity model and the OCR text check before a
// photo can go live (MEDIA-07). A flagged photo holds its listing for a
// moderator. Without a safety service the photo stays pending, so its
// listing waits for a moderator too: nothing goes live unchecked.
type PhotoSafetyWorker struct {
	river.WorkerDefaults[PhotoSafetyArgs]
	S *Service
}

func (w *PhotoSafetyWorker) Work(ctx context.Context, job *river.Job[PhotoSafetyArgs]) error {
	s := w.S
	var listingID, objectKey, status string
	err := s.d.Pool.QueryRow(ctx, `SELECT listing_id::text, coalesce(object_key, ''), safety_status FROM media.photos
		WHERE id = $1 AND state = 'ready'`, job.Args.PhotoID).Scan(&listingID, &objectKey, &status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "pending") {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := s.d.Objects.Get(ctx, s.d.Cfg.R2PrivateBucket, objectKey, maxPhotoBytes)
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil // the photo was deleted meanwhile
	}
	if err != nil {
		return err
	}
	img, err := webp.Decode(bytes.NewReader(data))
	if err != nil {
		return err
	}
	res, err := s.d.Safety.Check(ctx, img)
	if errors.Is(err, safety.ErrNotConfigured) {
		slog.WarnContext(ctx, "photo safety service not configured: photo held for a moderator")
		return nil
	}
	if err != nil {
		return err // retried with back-off; the listing waits meanwhile
	}
	reason := SafetyReason(res, s.d.S().Int(settings.PhotoNudityThreshold))
	newStatus := "ok"
	if reason != "" {
		newStatus = "flagged"
	}
	ch := &search.Changes{}
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE media.photos SET safety_status = $2, flag_reason = nullif($3, ''), updated_at = $4
			WHERE id = $1 AND safety_status = 'pending'`, job.Args.PhotoID, newStatus, reason, s.d.Now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		// A listing waiting in review is checked again with the result.
		l, err := s.GetForUpdate(ctx, tx, listingID)
		if apperr.Is(err, apperr.NotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if l.Status == domain.PendingReview && s.Reviewer != nil {
			return s.Reviewer.Recheck(ctx, tx, l)
		}
		// On a published listing the result decides whether the photo is
		// shown, and it may be the cover.
		if domain.InSearch(l.Status) {
			return s.d.Jobs.InsertTx(ctx, tx, CoverSyncArgs{ListingID: l.ID}, nil)
		}
		return nil
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return err
}

// SafetyReason turns the service's answer into a flag reason ("" when the
// photo is clean): nudity at or above the threshold (percent), or text with
// a phone number, email or link.
func SafetyReason(r safety.Result, thresholdPct int) string {
	switch {
	case r.NSFW*100 >= float64(thresholdPct):
		return "nudity"
	case text.HasContact(r.Text):
		return "contactText"
	default:
		return ""
	}
}

func (s *Service) rejectPhoto(ctx context.Context, id, reason string) error {
	_, err := s.d.Pool.Exec(ctx, `UPDATE media.photos SET state = 'rejected', flag_reason = $2, updated_at = $3 WHERE id = $1`,
		id, reason, s.d.Now())
	return err
}

// inspectWebP accepts a still WebP of the allowed size and returns it with
// every metadata chunk (EXIF, XMP, ICC) removed, plus the decoded image.
func inspectWebP(data []byte) ([]byte, image.Image, error) {
	if len(data) < 20 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, nil, errors.New("not webp")
	}
	if int(binary.LittleEndian.Uint32(data[4:8]))+8 != len(data) {
		return nil, nil, errors.New("bad riff size")
	}
	var out bytes.Buffer
	out.Write([]byte("RIFF\x00\x00\x00\x00WEBP"))
	for off := 12; off < len(data); {
		if off+8 > len(data) {
			return nil, nil, errors.New("truncated chunk")
		}
		tag := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		end := off + 8 + size + size%2
		if size < 0 || end > len(data) {
			return nil, nil, errors.New("bad chunk")
		}
		switch tag {
		case "ANIM", "ANMF":
			return nil, nil, errors.New("animated webp")
		case "EXIF", "XMP ", "ICCP":
			// dropped: no location or camera data leaves the phone's photo
		case "VP8X":
			chunk := append([]byte(nil), data[off:end]...)
			if len(chunk) > 8 {
				chunk[8] &^= 0x20 | 0x08 | 0x04 // ICC, EXIF and XMP flags
			}
			out.Write(chunk)
		default:
			out.Write(data[off:end])
		}
		off = end
	}
	clean := out.Bytes()
	binary.LittleEndian.PutUint32(clean[4:8], uint32(len(clean)-8)) // #nosec G115 -- at most 100 KB (checked on upload)
	cfg, err := webp.DecodeConfig(bytes.NewReader(clean))
	if err != nil {
		return nil, nil, err
	}
	long, short := max(cfg.Width, cfg.Height), min(cfg.Width, cfg.Height)
	if long > maxPhotoSide || short < minPhotoSide {
		return nil, nil, errors.New("bad dimensions")
	}
	img, err := webp.Decode(bytes.NewReader(clean))
	if err != nil {
		return nil, nil, err
	}
	return clean, img, nil
}

func thumbnail(img image.Image, side int) image.Image {
	b := img.Bounds()
	w, h := side, side*b.Dy()/max(b.Dx(), 1)
	if b.Dy() > b.Dx() {
		w, h = side*b.Dx()/max(b.Dy(), 1), side
	}
	dst := image.NewRGBA(image.Rect(0, 0, max(w, 1), max(h, 1)))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	return dst
}

// phash is a 64-bit perceptual hash (DCT of a 32x32 greyscale image), used
// to find duplicate photos (BR-34).
func phash(img image.Image) uint64 {
	const n = 32
	small := image.NewGray(image.Rect(0, 0, n, n))
	draw.ApproxBiLinear.Scale(small, small.Bounds(), img, img.Bounds(), draw.Src, nil)
	var px [n][n]float64
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			px[y][x] = float64(small.GrayAt(x, y).Y)
		}
	}
	var dct [8][8]float64
	for u := 0; u < 8; u++ {
		for v := 0; v < 8; v++ {
			sum := 0.0
			for y := 0; y < n; y++ {
				for x := 0; x < n; x++ {
					sum += px[y][x] * math.Cos(float64(2*x+1)*float64(u)*math.Pi/(2*n)) * math.Cos(float64(2*y+1)*float64(v)*math.Pi/(2*n))
				}
			}
			dct[u][v] = sum
		}
	}
	var vals []float64
	for u := 0; u < 8; u++ {
		for v := 0; v < 8; v++ {
			if u == 0 && v == 0 {
				continue
			}
			vals = append(vals, dct[u][v])
		}
	}
	mean := 0.0
	for _, v := range vals {
		mean += v
	}
	mean /= float64(len(vals))
	var h uint64
	i := 0
	for u := 0; u < 8; u++ {
		for v := 0; v < 8; v++ {
			if u == 0 && v == 0 {
				continue
			}
			if dct[u][v] > mean {
				h |= 1 << uint(i)
			}
			i++
		}
	}
	return h
}

// CoverWorker copies a Live listing's cover to the public CDN bucket (the
// free preview shows it to everyone) and removes it when the listing leaves
// search or the cover changes. No other photo is ever public (BR-10).
type CoverWorker struct {
	river.WorkerDefaults[CoverSyncArgs]
	S *Service
}

func (w *CoverWorker) Work(ctx context.Context, job *river.Job[CoverSyncArgs]) error {
	s := w.S
	l, err := s.Get(ctx, s.d.Pool, job.Args.ListingID)
	if apperr.Is(err, apperr.NotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	want := ""
	var objectKey string
	if domain.InSearch(l.Status) {
		// The cover is public: the chosen cover photo if it passed the
		// safety check or a moderator, else the first photo that did.
		order := make([]string, 0, len(l.Content.Photos))
		if c := l.Content.Cover(); c != nil {
			order = append(order, c.ID)
		}
		for _, ph := range l.Content.Photos {
			order = append(order, ph.ID)
		}
		var id, key *string
		err := s.d.Pool.QueryRow(ctx, `SELECT p.id::text, p.object_key FROM media.photos p
			JOIN unnest($2::text[]) WITH ORDINALITY AS o(id, n) ON o.id = p.id::text
			WHERE p.listing_id = $1 AND p.state = 'ready' AND p.safety_status = 'ok' AND p.object_key IS NOT NULL
			ORDER BY o.n LIMIT 1`, l.ID, order).Scan(&id, &key)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if key != nil {
			objectKey = *key
			want = "covers/" + l.ID + "/" + *id + ".webp"
		}
	}
	current := ""
	if l.PublicCoverKey != nil {
		current = *l.PublicCoverKey
	}
	if want == current {
		return nil
	}
	if want != "" {
		data, err := s.d.Objects.Get(ctx, s.d.Cfg.R2PrivateBucket, objectKey, maxPhotoBytes)
		if err != nil {
			return err
		}
		if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PublicBucket, want, "image/webp", data); err != nil {
			return err
		}
		// Cards show the cover's thumbnail (MEDIA-06); it is public too.
		thumb, err := s.d.Objects.Get(ctx, s.d.Cfg.R2PrivateBucket, ThumbKey(objectKey), maxPhotoBytes)
		if err != nil {
			return err
		}
		if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PublicBucket, ThumbKey(want), "image/webp", thumb); err != nil {
			return err
		}
	}
	ch := &search.Changes{}
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		cur, err := s.GetForUpdate(ctx, tx, l.ID)
		if err != nil {
			return err
		}
		var key *string
		if want != "" {
			key = &want
		}
		if _, err := tx.Exec(ctx, `UPDATE listing.listings SET public_cover_key = $2 WHERE id = $1`, l.ID, key); err != nil {
			return err
		}
		cur.PublicCoverKey = key
		if domain.InSearch(cur.Status) {
			return s.Sync(ctx, tx, ch, cur)
		}
		return nil
	})
	if err != nil {
		return err
	}
	ch.Publish(ctx, s.d.KV)
	if current != "" {
		for _, key := range []string{current, ThumbKey(current)} {
			if err := s.d.Objects.Delete(ctx, s.d.Cfg.R2PublicBucket, key); err != nil {
				slog.WarnContext(ctx, "old cover not removed", "err", err)
			}
		}
	}
	return nil
}

// CleanupWorker deletes a deleted listing's photos from storage.
type CleanupWorker struct {
	river.WorkerDefaults[PhotoCleanupArgs]
	S *Service
}

func (w *CleanupWorker) Work(ctx context.Context, job *river.Job[PhotoCleanupArgs]) error {
	s := w.S
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, upload_key, coalesce(object_key, '') FROM media.photos WHERE listing_id = $1`, job.Args.ListingID)
	if err != nil {
		return err
	}
	type photo struct{ id, upload, object string }
	var list []photo
	for rows.Next() {
		var p photo
		if err := rows.Scan(&p.id, &p.upload, &p.object); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	for _, p := range list {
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
	var cover *string
	if err := s.d.Pool.QueryRow(ctx, `SELECT public_cover_key FROM listing.listings WHERE id = $1`, job.Args.ListingID).Scan(&cover); err == nil && cover != nil {
		for _, key := range []string{*cover, ThumbKey(*cover)} {
			if err := s.d.Objects.Delete(ctx, s.d.Cfg.R2PublicBucket, key); err != nil {
				return err
			}
		}
		_, _ = s.d.Pool.Exec(ctx, `UPDATE listing.listings SET public_cover_key = NULL WHERE id = $1`, job.Args.ListingID)
	}
	return nil
}
