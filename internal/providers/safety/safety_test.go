package safety

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"os"
	"strings"
	"testing"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/webp"
)

// These tests run against a real safety service (backend/safety) when
// BM_SAFETY_URL is set, for example http://127.0.0.1:8090.
func service(t *testing.T) *Service {
	u := os.Getenv("BM_SAFETY_URL")
	if u == "" {
		t.Skip("BM_SAFETY_URL not set: safety service test skipped")
	}
	return &Service{URL: u}
}

// sign draws a 'TO-LET' board with a phone number, as a publisher might
// photograph one.
func sign(line string) image.Image {
	small := image.NewRGBA(image.Rect(0, 0, 7*len(line)+20, 33))
	draw.Draw(small, small.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	d := font.Drawer{Dst: small, Src: image.NewUniform(color.Black), Face: basicfont.Face7x13, Dot: fixed.P(10, 22)}
	d.DrawString(line)
	big := image.NewRGBA(image.Rect(0, 0, small.Bounds().Dx()*5, small.Bounds().Dy()*5))
	xdraw.CatmullRom.Scale(big, big.Bounds(), small, small.Bounds(), draw.Src, nil)
	return big
}

func TestServiceReadsContactText(t *testing.T) {
	s := service(t)
	res, err := s.Check(context.Background(), sign("TO-LET CALL 9830012345"))
	if err != nil {
		t.Fatal(err)
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, res.Text)
	if !strings.Contains(digits, "9830012345") {
		t.Fatalf("OCR text %q", res.Text)
	}
	if res.NSFW >= 0.5 {
		t.Fatalf("a text board scored %.3f", res.NSFW)
	}
}

func TestServiceScoresARoomAsSafe(t *testing.T) {
	s := service(t)
	data, err := os.ReadFile("../../apptest/testdata/photo.webp")
	if err != nil {
		t.Fatal(err)
	}
	img, err := webp.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Check(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("room photo: nsfw %.4f, text %q", res.NSFW, res.Text)
	if res.NSFW >= 0.5 {
		t.Fatalf("an ordinary room scored %.3f", res.NSFW)
	}
}

func TestServiceRefusesBadRequests(t *testing.T) {
	s := service(t)
	if _, err := s.Check(context.Background(), image.NewRGBA(image.Rect(0, 0, 5000, 10))); err == nil {
		t.Fatal("an oversized image was accepted")
	}
	if _, err := (&Service{}).Check(context.Background(), sign("x")); err != ErrNotConfigured {
		t.Fatalf("no URL: %v", err)
	}
}
