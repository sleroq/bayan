package bayan

import (
	"image"
	"image/color"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

func TestAutomaticPictureMatch(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 33, 32))
	base, err := match.Fingerprint(img)
	if err != nil {
		t.Fatal(err)
	}
	for y := range 4 {
		for x := 1; x < 33; x += 2 {
			img.SetGray(x, y, color.Gray{Y: 255})
		}
	}
	caption, err := match.Fingerprint(img)
	if err != nil {
		t.Fatal(err)
	}

	filter := pictureMatchFilter(base, 42)
	for _, tc := range []struct {
		name  string
		id    int
		p, d  uint64
		bands []byte
		want  bool
	}{
		{"identical", 1, 0, 0, base.Bands, true},
		{"legacy near match", 1, 0x1ff, 0x3fff, nil, true},
		{"pHash boundary", 1, 0x3ff, 0, nil, false},
		{"dHash boundary", 1, 0, 0x7fff, nil, false},
		{"same global hashes with changed caption", 1, 0, 0, caption.Bands, false},
		{"self", 42, 0, 0, nil, false},
		{"later post", 43, 0, 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := match.Picture{
				PHash: goimagehash.NewImageHash(base.PHash.GetHash()^tc.p, goimagehash.PHash),
				DHash: goimagehash.NewImageHash(base.DHash.GetHash()^tc.d, goimagehash.DHash),
				Bands: tc.bands,
			}
			_, ok, err := filter(&storage.MessagePicture{ID: tc.id, Picture: candidate})
			if err != nil || ok != tc.want {
				t.Fatalf("match=%v, err=%v, want %v", ok, err, tc.want)
			}
		})
	}
}
