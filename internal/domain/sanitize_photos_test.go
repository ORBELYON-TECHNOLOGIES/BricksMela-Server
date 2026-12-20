package domain

import "testing"

// The app may never set a photo's URLs, blur-hash or size: only the server
// fills them from processed photos (MEDIA-06).
func TestSanitizeClearsServerOwnedPhotoFields(t *testing.T) {
	evil := "https://evil.example/x.webp"
	c := &Content{Photos: []Photo{
		{ID: "p1", Label: PhotoLabels[0], IsCover: true, URL: &evil, ThumbURL: &evil, BlurHash: &evil, Bytes: 9},
		{ID: "p2", Label: PhotoLabels[0], IsCover: true},
		{ID: "p1", Label: PhotoLabels[0]},
		{ID: "p3", Label: "selfie"},
	}}
	Sanitize(c, 10)
	if len(c.Photos) != 2 {
		t.Fatalf("photos: %+v", c.Photos)
	}
	p := c.Photos[0]
	if p.URL != nil || p.ThumbURL != nil || p.BlurHash != nil || p.Bytes != 0 {
		t.Fatalf("server-owned fields kept: %+v", p)
	}
	if !c.Photos[0].IsCover || c.Photos[1].IsCover {
		t.Fatal("exactly one cover must remain")
	}
}
