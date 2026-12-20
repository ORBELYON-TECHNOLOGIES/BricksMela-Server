package listing

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/providers/objectstore"
)

// Documents a moderator asks for during review (PRIV-03, SEC-09): uploaded
// straight to the private bucket with a signed URL, checked by content, seen
// only by moderators, deleted 30 days after the review decision.
const (
	maxDocumentBytes   = 5 << 20
	maxDocuments       = 10
	documentUploadTTL  = 10 * time.Minute
	documentKeepAfter  = 30 * 24 * time.Hour
	documentAbandonTTL = 24 * time.Hour
)

// documentTypes are the accepted kinds, by the bytes each file starts with.
var documentTypes = map[string][][]byte{
	"image/jpeg":      {{0xFF, 0xD8, 0xFF}},
	"image/png":       {{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}},
	"image/webp":      {[]byte("RIFF")},
	"application/pdf": {[]byte("%PDF-")},
}

// Document is one requested document as its publisher sees it.
type Document struct {
	ID          string     `json:"id"`
	ContentType string     `json:"contentType"`
	Bytes       int        `json:"bytes"`
	CreatedAt   time.Time  `json:"createdAt"`
	UploadedAt  *time.Time `json:"uploadedAt"`
}

// DocumentUpload is a signed, single-use upload for one document.
type DocumentUpload struct {
	DocumentID string    `json:"documentId"`
	UploadURL  string    `json:"uploadUrl"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (s *Service) documentRoutes(r chi.Router) {
	r.Get("/me/listings/{id}/documents", httpx.H(s.handleDocuments))
	r.Post("/me/listings/{id}/documents/upload-url", httpx.H(s.handleDocumentUpload))
	r.Post("/me/listings/{id}/documents/{doc}/uploaded", httpx.H(s.handleDocumentUploaded))
}

// documentsRequested: the listing waits for review and its latest moderation
// decision asked for documents.
func documentsRequested(ctx context.Context, tx pgx.Tx, l *Listing) (bool, error) {
	if l.Status != domain.PendingReview {
		return false, nil
	}
	var last string
	err := tx.QueryRow(ctx, `SELECT decision FROM moderation.decisions WHERE listing_id = $1 ORDER BY at DESC LIMIT 1`, l.ID).Scan(&last)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return last == "askDocuments", err
}

// DocumentUploadURL creates a document record and a signed upload locked to
// its type and exact size.
func (s *Service) DocumentUploadURL(ctx context.Context, p auth.Principal, listingID, contentType string, size int) (*DocumentUpload, error) {
	if _, ok := documentTypes[contentType]; !ok {
		return nil, apperr.Field("contentType", "Send a photo (JPEG, PNG or WebP) or a PDF.")
	}
	if size <= 0 || size > maxDocumentBytes {
		return nil, apperr.Field("bytes", "Each document must be at most 5 MB.")
	}
	if err := s.d.Limit(ctx, "document:upload", 20); err != nil {
		return nil, err
	}
	var out *DocumentUpload
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, listingID, p.UserID)
		if err != nil {
			return err
		}
		if ok, err := documentsRequested(ctx, tx, l); err != nil {
			return err
		} else if !ok {
			return apperr.Msg(apperr.Conflict, "No documents were requested for this listing.")
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM moderation.documents WHERE listing_id = $1 AND decided_at IS NULL`, l.ID).Scan(&n); err != nil {
			return err
		}
		if n >= maxDocuments {
			return apperr.Msg(apperr.Validation, "At most 10 documents can be sent for one review.")
		}
		id := ids.New()
		key := "documents/" + l.ID + "/" + id
		url, err := s.d.Objects.PresignPut(s.d.Cfg.R2PrivateBucket, key, contentType, int64(size), documentUploadTTL)
		if err != nil {
			return err
		}
		now := s.d.Now()
		if _, err := tx.Exec(ctx, `INSERT INTO moderation.documents (id, listing_id, user_id, object_key, content_type, bytes, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, l.ID, p.UserID, key, contentType, size, now); err != nil {
			return err
		}
		out = &DocumentUpload{DocumentID: id, UploadURL: url, ExpiresAt: now.Add(documentUploadTTL)}
		return nil
	})
	return out, err
}

// DocumentUploaded checks the stored file (present, the announced size and
// type by its first bytes) and makes it visible to moderators. A file that
// does not match is deleted.
func (s *Service) DocumentUploaded(ctx context.Context, p auth.Principal, listingID, documentID string) (*Document, error) {
	if !ids.Valid(documentID) {
		return nil, apperr.New(apperr.NotFound)
	}
	var key, contentType string
	var size int
	var uploaded *time.Time
	err := s.d.Pool.QueryRow(ctx, `SELECT d.object_key, d.content_type, d.bytes, d.uploaded_at FROM moderation.documents d
		JOIN listing.listings l ON l.id = d.listing_id
		WHERE d.id = $1 AND d.listing_id::text = $2 AND l.publisher_id = $3 AND d.decided_at IS NULL`, documentID, listingID, p.UserID).
		Scan(&key, &contentType, &size, &uploaded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	if err != nil {
		return nil, err
	}
	if uploaded == nil {
		body, err := s.d.Objects.Get(ctx, s.d.Cfg.R2PrivateBucket, key, maxDocumentBytes+1)
		if errors.Is(err, objectstore.ErrNotFound) {
			return nil, apperr.Msg(apperr.Conflict, "The document has not arrived yet. Please try again.")
		}
		if err != nil {
			return nil, err
		}
		if len(body) != size || !startsAs(body, contentType) {
			_ = s.d.Objects.Delete(context.WithoutCancel(ctx), s.d.Cfg.R2PrivateBucket, key)
			_, _ = s.d.Pool.Exec(context.WithoutCancel(ctx), `DELETE FROM moderation.documents WHERE id = $1`, documentID)
			return nil, apperr.Field("file", "This file is not a readable photo or PDF.")
		}
		if _, err := s.d.Pool.Exec(ctx, `UPDATE moderation.documents SET uploaded_at = $2 WHERE id = $1 AND uploaded_at IS NULL`,
			documentID, s.d.Now()); err != nil {
			return nil, err
		}
	}
	list, err := s.Documents(ctx, p, listingID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == documentID {
			return &list[i], nil
		}
	}
	return nil, apperr.New(apperr.NotFound)
}

func startsAs(body []byte, contentType string) bool {
	for _, magic := range documentTypes[contentType] {
		if bytes.HasPrefix(body, magic) {
			return contentType != "image/webp" || len(body) > 12 && bytes.Equal(body[8:12], []byte("WEBP"))
		}
	}
	return false
}

// Documents lists the documents sent for the listing's current review.
func (s *Service) Documents(ctx context.Context, p auth.Principal, listingID string) ([]Document, error) {
	if !ids.Valid(listingID) {
		return nil, apperr.New(apperr.NotFound)
	}
	var own bool
	if err := s.d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listing.listings WHERE id = $1 AND publisher_id = $2 AND status <> 'deleted')`,
		listingID, p.UserID).Scan(&own); err != nil {
		return nil, err
	}
	if !own {
		return nil, apperr.New(apperr.NotFound)
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, content_type, bytes, created_at, uploaded_at FROM moderation.documents
		WHERE listing_id = $1 AND decided_at IS NULL AND uploaded_at IS NOT NULL ORDER BY created_at`, listingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		var d Document
		if err := rows.Scan(&d.ID, &d.ContentType, &d.Bytes, &d.CreatedAt, &d.UploadedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// purgeDocuments deletes documents 30 days after the review decision, those
// never uploaded after a day, and those of deleted listings (PRIV-03).
func (s *Service) purgeDocuments(ctx context.Context, now time.Time) error {
	rows, err := s.d.Pool.Query(ctx, `SELECT d.id::text, d.object_key FROM moderation.documents d JOIN listing.listings l ON l.id = d.listing_id
		WHERE d.decided_at < $1 OR (d.uploaded_at IS NULL AND d.created_at < $2) OR l.status = 'deleted' LIMIT 1000`,
		now.Add(-documentKeepAfter), now.Add(-documentAbandonTTL))
	if err != nil {
		return err
	}
	type doc struct{ id, key string }
	var list []doc
	for rows.Next() {
		var d doc
		if err := rows.Scan(&d.id, &d.key); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range list {
		// The file first: a row is only removed once its file is gone.
		if err := s.d.Objects.Delete(ctx, s.d.Cfg.R2PrivateBucket, d.key); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
			return err
		}
		if _, err := s.d.Pool.Exec(ctx, `DELETE FROM moderation.documents WHERE id = $1`, d.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) handleDocuments(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	list, err := s.Documents(r.Context(), p, chi.URLParam(r, "id"))
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": list})
}

func (s *Service) handleDocumentUpload(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	var in struct {
		ContentType string `json:"contentType"`
		Bytes       int    `json:"bytes"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	up, err := s.DocumentUploadURL(r.Context(), p, chi.URLParam(r, "id"), in.ContentType, in.Bytes)
	if err != nil {
		return err
	}
	return httpx.OK(w, up)
}

func (s *Service) handleDocumentUploaded(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	d, err := s.DocumentUploaded(r.Context(), p, chi.URLParam(r, "id"), chi.URLParam(r, "doc"))
	if err != nil {
		return err
	}
	return httpx.OK(w, d)
}
