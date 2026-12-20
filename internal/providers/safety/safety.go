// Package safety asks the photo safety service (MEDIA-07) about one photo:
// an open-source nudity model on ONNX Runtime and Tesseract OCR, run in an
// isolated container on the internal network (backend/safety). The worker
// sends decoded pixels only, never the uploaded file, so the service parses
// no untrusted image format.
package safety

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/image/draw"
)

// ModelSide is the model's input: a 384 x 384 RGB image.
const ModelSide = 384

// ErrNotConfigured means no safety service in this deployment.
var ErrNotConfigured = errors.New("safety: service not configured")

// Result is the service's raw answer; the caller decides what is flagged.
type Result struct {
	NSFW float64 `json:"nsfw"` // probability 0..1
	Text string  `json:"text"` // OCR text
}

// Checker checks one photo.
type Checker interface {
	Check(ctx context.Context, img image.Image) (Result, error)
}

// Service is the HTTP client of the safety service.
type Service struct {
	URL    string // http://safety:8090
	Client *http.Client
}

var defaultClient = &http.Client{Timeout: 60 * time.Second}

// rgb returns the image's pixels as packed RGB bytes, scaled to w x h.
func rgb(img image.Image, w, h int) []byte {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.BiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Src, nil)
	out := make([]byte, 0, w*h*3)
	for i := 0; i < len(dst.Pix); i += 4 {
		out = append(out, dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2])
	}
	return out
}

// Check sends the model input (384 x 384) followed by the photo at its own
// size for OCR, both as packed RGB.
func (s *Service) Check(ctx context.Context, img image.Image) (Result, error) {
	if s.URL == "" {
		return Result{}, ErrNotConfigured
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > 4096 || h > 4096 {
		return Result{}, errors.New("safety: bad image size")
	}
	body := append(rgb(img, ModelSide, ModelSide), rgb(img, w, h)...)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.URL+"/check?w="+strconv.Itoa(w)+"&h="+strconv.Itoa(h), bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	client := s.Client
	if client == nil {
		client = defaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("safety: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("safety: status %d", res.StatusCode)
	}
	var out Result
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return Result{}, fmt.Errorf("safety: bad response: %w", err)
	}
	if out.NSFW < 0 || out.NSFW > 1 {
		return Result{}, errors.New("safety: score out of range")
	}
	return out, nil
}
