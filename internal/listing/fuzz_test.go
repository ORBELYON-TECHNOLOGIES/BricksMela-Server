package listing

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

// FuzzInspectWebP (MEDIA-04, SEC-11): any uploaded file is accepted as a
// still WebP or refused, never a failure; what is accepted has its metadata
// removed, a consistent RIFF size, and passes the same check again unchanged.
func FuzzInspectWebP(f *testing.F) {
	if photo, err := os.ReadFile("../apptest/testdata/photo.webp"); err == nil {
		f.Add(photo)
	}
	f.Add([]byte("RIFF\x00\x00\x00\x00WEBP"))
	f.Add([]byte("\x89PNG\r\n\x1a\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		clean, img, err := inspectWebP(data)
		if err != nil {
			return
		}
		if img == nil || len(clean) < 12 || !bytes.Equal(clean[0:4], []byte("RIFF")) || !bytes.Equal(clean[8:12], []byte("WEBP")) {
			t.Fatal("an accepted photo is not a WebP file")
		}
		if int(binary.LittleEndian.Uint32(clean[4:8]))+8 != len(clean) {
			t.Fatal("the cleaned file's RIFF size is wrong")
		}
		for _, chunk := range [][]byte{[]byte("EXIF"), []byte("XMP "), []byte("ICCP")} {
			if bytes.Contains(clean, chunk) {
				t.Fatalf("metadata chunk %q kept", chunk)
			}
		}
		again, _, err := inspectWebP(clean)
		if err != nil || !bytes.Equal(again, clean) {
			t.Fatalf("the cleaned file does not pass again unchanged: %v", err)
		}
		_ = phash(img)
	})
}
