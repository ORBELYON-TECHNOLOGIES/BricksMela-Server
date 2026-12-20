package listing

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/httpx"
)

const appCheckHeader = "X-Firebase-AppCheck"

// Mount registers the publisher endpoints (section 25.2).
func (s *Service) Mount(r chi.Router) {
	r.Get("/me/listings", httpx.H(s.handleMine))
	r.Post("/me/listings", httpx.H(s.handleCreate))
	r.Get("/me/listings/{id}", httpx.H(s.handleOne))
	r.Patch("/me/listings/{id}", httpx.H(s.handlePatch))
	r.Delete("/me/listings/{id}", httpx.H(s.handleDelete))
	r.Post("/me/listings/{id}/confirm-available", httpx.H(s.handleConfirm))
	r.Post("/me/listings/{id}/photos/upload-urls", httpx.H(s.handleUploadURLs))
	r.Get("/me/declaration", httpx.H(s.handleDeclaration))
	r.Post("/me/listings/{id}/declaration", httpx.H(s.handleSubmit))
	s.documentRoutes(r)
}

func publisher(r *http.Request) (auth.Principal, error) {
	return auth.RequireRole(r.Context(), "owner", "broker", "tenant")
}

func (s *Service) handleMine(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	items, err := s.Mine(r.Context(), p)
	if err != nil {
		return err
	}
	if items == nil {
		items = []*View{}
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleOne(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	v, err := s.One(r.Context(), p, chi.URLParam(r, "id"))
	if err != nil {
		return err
	}
	return httpx.OK(w, v)
}

const contentLimit = 256 << 10

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	var c domain.Content
	if err := httpx.Decode(r, &c, contentLimit); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	v, err := s.Create(r.Context(), p, c)
	if err != nil {
		return err
	}
	return httpx.OK(w, v)
}

// handlePatch saves content, runs an action, or sets beds, by what is sent.
func (s *Service) handlePatch(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := httpx.Decode(r, &raw, contentLimit); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	var v *View
	switch {
	case raw["action"] != nil:
		var action string
		if json.Unmarshal(raw["action"], &action) != nil {
			return apperr.Field("action", "Unknown action.")
		}
		v, err = s.Act(r.Context(), p, id, action)
	case raw["roomOptionId"] != nil:
		var in struct {
			RoomOptionID  string `json:"roomOptionId"`
			AvailableBeds int    `json:"availableBeds"`
		}
		b, _ := json.Marshal(raw)
		if json.Unmarshal(b, &in) != nil {
			return apperr.New(apperr.BadRequest)
		}
		v, err = s.SetBeds(r.Context(), p, id, in.RoomOptionID, in.AvailableBeds)
	default:
		var c domain.Content
		b, _ := json.Marshal(raw)
		if json.Unmarshal(b, &c) != nil {
			return apperr.New(apperr.BadRequest)
		}
		v, err = s.Save(r.Context(), p, id, c)
	}
	if err != nil {
		return err
	}
	return httpx.OK(w, v)
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	if err := s.Delete(r.Context(), p, chi.URLParam(r, "id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleConfirm(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	v, err := s.Act(r.Context(), p, chi.URLParam(r, "id"), "confirmAvailable")
	if err != nil {
		return err
	}
	return httpx.OK(w, v)
}

func (s *Service) handleUploadURLs(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	var in struct {
		Photos []UploadRequest `json:"photos"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	uploads, err := s.UploadURLs(r.Context(), p, chi.URLParam(r, "id"), in.Photos)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"uploads": uploads})
}

func (s *Service) handleDeclaration(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	d, err := s.CurrentDeclaration(r.Context(), s.d.Pool, p.Role)
	if err != nil {
		return err
	}
	return httpx.OK(w, d)
}

func (s *Service) handleSubmit(w http.ResponseWriter, r *http.Request) error {
	p, err := publisher(r)
	if err != nil {
		return err
	}
	if _, err := httpx.IdempotencyKey(r); err != nil {
		return err
	}
	var sig Signature
	if err := httpx.Decode(r, &sig, 2<<20); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "listing:write", 20); err != nil {
		return err
	}
	v, err := s.Submit(r.Context(), p, chi.URLParam(r, "id"), sig)
	if err != nil {
		return err
	}
	return httpx.OK(w, v)
}
