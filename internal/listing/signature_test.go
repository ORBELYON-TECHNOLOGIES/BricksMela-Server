package listing

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"testing"
)

// pngFile builds a PNG whose header declares width x height (8-bit RGBA) and
// whose image data is the given bytes, compressed.
func pngFile(width, height uint32, pixels []byte) []byte {
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(kind string, data []byte) {
		_ = binary.Write(&out, binary.BigEndian, uint32(len(data)))
		body := append([]byte(kind), data...)
		out.Write(body)
		_ = binary.Write(&out, binary.BigEndian, crc32.ChecksumIEEE(body))
	}
	header := make([]byte, 13)
	binary.BigEndian.PutUint32(header[0:], width)
	binary.BigEndian.PutUint32(header[4:], height)
	header[8], header[9] = 8, 6 // 8 bits, RGBA
	chunk("IHDR", header)
	var data bytes.Buffer
	z, _ := zlib.NewWriterLevel(&data, zlib.BestCompression)
	_, _ = z.Write(pixels)
	_ = z.Close()
	chunk("IDAT", data.Bytes())
	chunk("IEND", nil)
	return out.Bytes()
}

// TestCheckSignature covers the drawn signature of DECL-02 as an upload from
// an untrusted client: a real drawing is stored in the server's own encoding,
// and a file that is small on the wire but expands to a huge image is refused
// without being expanded.
func TestCheckSignature(t *testing.T) {
	drawing := image.NewNRGBA(image.Rect(0, 0, 240, 90))
	for x := 20; x < 220; x++ {
		drawing.Set(x, 45, color.NRGBA{A: 255})
	}
	var good bytes.Buffer
	if err := png.Encode(&good, drawing); err != nil {
		t.Fatal(err)
	}
	clean, err := checkSignature(Signature{Agreed: true, SignaturePNG: good.Bytes()})
	if err != nil {
		t.Fatalf("a drawn signature was refused: %v", err)
	}
	again, err := png.Decode(bytes.NewReader(clean))
	if err != nil || again.Bounds() != drawing.Bounds() {
		t.Fatalf("stored signature: %v %v", again, err)
	}
	if _, _, _, a := again.At(100, 45).RGBA(); a == 0 {
		t.Fatal("the stroke was lost")
	}
	if _, err := checkSignature(Signature{Agreed: false, SignaturePNG: good.Bytes()}); err == nil {
		t.Fatal("accepted without agreement")
	}

	// 64 MiB of image data behind a header that says 100 x 40.
	bomb := pngFile(100, 40, make([]byte, 64<<20))
	if len(bomb) > maxSignatureBytes {
		t.Fatalf("the test file is %d bytes: too large to reach the decoder", len(bomb))
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := checkSignature(Signature{Agreed: true, SignaturePNG: bomb}); err == nil {
		t.Fatal("a file with more image data than its size allows was accepted")
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8<<20 {
		t.Fatalf("checking the file allocated %d MiB: it was expanded", grew>>20)
	}
	// A header that asks for a 16-megapixel canvas.
	if _, err := checkSignature(Signature{Agreed: true, SignaturePNG: pngFile(4096, 4096, make([]byte, 1024))}); err == nil {
		t.Fatal("a 4096 x 4096 signature was accepted")
	}
	// Not an image at all.
	if _, err := checkSignature(Signature{Agreed: true, SignaturePNG: []byte("\x89PNG\r\n\x1a\nnot really")}); err == nil {
		t.Fatal("a broken file was accepted")
	}
}

// FuzzCheckSignature (DECL-02, SEC-06): whatever is uploaded as the drawn
// signature is either refused or stored as a PNG the server encoded itself,
// within the size limits. It never panics and never keeps the caller's bytes.
func FuzzCheckSignature(f *testing.F) {
	var drawn bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 120, 40))
	img.Set(10, 10, color.RGBA{A: 255})
	_ = png.Encode(&drawn, img)
	f.Add(drawn.Bytes())
	f.Add(pngFile(120, 40, make([]byte, 120*40*4+40)))
	f.Add(pngFile(4096, 4096, []byte{0}))
	f.Add([]byte("\x89PNG\r\n\x1a\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		out, err := checkSignature(Signature{Agreed: true, SignaturePNG: data})
		if err != nil {
			if out != nil {
				t.Fatal("a refused signature returned bytes")
			}
			return
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("the stored signature is not a PNG: %v", err)
		}
		if cfg.Width < 50 || cfg.Height < 20 || cfg.Width*cfg.Height > maxSignaturePixels || len(out) > 4*maxSignatureBytes {
			t.Fatalf("the stored signature is %dx%d, %d bytes", cfg.Width, cfg.Height, len(out))
		}
	})
}
