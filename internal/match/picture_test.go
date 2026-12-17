package match

import (
	"bytes"
	"errors"
	"image"
	"slices"
	"testing"

	"github.com/corona10/goimagehash"
)

// The first n descriptors match the reference set; the rest differ by 64 bits.
func testFeatures(n int) []byte {
	points := make([]keypoint, 12)
	for i := range points {
		points[i] = keypoint{x: byte(i * 16), y: 30, lo: 1 << i}
		if i >= n {
			points[i].hi = ^uint64(0)
		}
	}
	return encodeKeypoints(points)
}

func TestComparePicture(t *testing.T) {
	a := Picture{
		PHash:     goimagehash.NewImageHash(0, goimagehash.PHash),
		DHash:     goimagehash.NewImageHash(0, goimagehash.DHash),
		Keypoints: testFeatures(12), Bands: make([]byte, bandBytes),
		TextLen: 20, TextHash: make([]byte, 64),
	}
	otherText := bytes.Repeat([]byte{1}, 64)

	for _, tc := range []struct {
		name   string
		points []byte
		length uint16
		text   []byte
		want   Kind
	}{
		{"legacy", nil, 0, nil, Duplicate},
		{"no OCR", testFeatures(6), 0, nil, Duplicate},
		{"UI collision", testFeatures(5), 0, nil, ""},
		{"matching text", testFeatures(6), 20, a.TextHash, Duplicate},
		{"short text", testFeatures(6), 19, otherText, Duplicate},
		{"partial hash", testFeatures(6), 20, otherText[:63], Duplicate},
		{"different captions", testFeatures(8), 20, otherText, Related},
		{"different tweets", testFeatures(7), 20, otherText, ""},
		{"text only", nil, 20, otherText, Related},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Picture{
				PHash:     goimagehash.NewImageHash(3, goimagehash.PHash),
				DHash:     goimagehash.NewImageHash(7, goimagehash.DHash),
				Keypoints: tc.points, TextLen: tc.length, TextHash: tc.text,
			}
			d, err := Compare(a, b)
			if err != nil {
				t.Fatal(err)
			}
			want := Distance{P: 2, D: 3, Related: tc.want == Related, Distinct: tc.want == ""}
			if d != want || d.Duplicate() != (tc.want == Duplicate) {
				t.Fatalf("got %+v, want %+v", d, want)
			}

			automatic := Result{Kind: tc.want, Distance: 2}
			comparison := Result{Kind: tc.want, Distance: 2}
			if d.Distinct {
				automatic = Result{}
				comparison = Result{}
			}
			if d.Automatic() != automatic || d.Comparison() != comparison {
				t.Errorf("automatic=%+v comparison=%+v, want %+v and %+v", d.Automatic(), d.Comparison(), automatic, comparison)
			}
		})
	}
}

func TestFingerprintSmallImages(t *testing.T) {
	if _, err := Fingerprint(&image.Gray{}); !errors.Is(err, errEmptyImage) {
		t.Fatalf("empty image: got %v", err)
	}
	for _, size := range []int{1, 10, 30} {
		if _, err := Fingerprint(image.NewGray(image.Rect(0, 0, size, size))); err != nil {
			t.Errorf("%dx%d: %v", size, size, err)
		}
	}
}

func TestCheckerboardSelfMatch(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 256, 256))
	for i := range img.Pix {
		x, y := i%img.Stride, i/img.Stride
		if (x/16+y/16)%2 == 0 {
			img.Pix[i] = 255
		}
	}
	a, err := Fingerprint(img)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Compare(a, a)
	if err != nil || !d.Duplicate() {
		t.Fatalf("self-match: %+v, %v", d, err)
	}
}

func TestStrongVisualIgnoresOCRButChecksCaption(t *testing.T) {
	a := Picture{
		PHash:     goimagehash.NewImageHash(0, goimagehash.PHash),
		DHash:     goimagehash.NewImageHash(0, goimagehash.DHash),
		Keypoints: encodeKeypoints(make([]keypoint, 3*maxKeypoints/4)),
		Bands:     make([]byte, bandBytes), TextLen: 20, TextHash: make([]byte, TextMinHashBytes),
	}
	b := a
	b.PHash = goimagehash.NewImageHash(1, goimagehash.PHash)
	b.TextHash = bytes.Repeat([]byte{1}, TextMinHashBytes)
	if d, err := Compare(a, b); err != nil || !d.Duplicate() {
		t.Fatalf("noisy OCR: %+v, %v", d, err)
	}
	b.Bands = slices.Clone(a.Bands)
	for i := range 8 {
		b.Bands[i] = 0x55
	}
	if d, err := Compare(a, b); err != nil || !d.Related {
		t.Fatalf("changed caption: %+v, %v", d, err)
	}
}

func TestCaptionAlignment(t *testing.T) {
	a, b := make([]byte, bandBytes), make([]byte, bandBytes)
	// A one-row translation moves a strip of edges, not a new caption.
	for i := range 8 {
		a[i] = 0x55
		b[8+i] = 0x55
	}
	if !captionChanged(a, b, 0) || captionChanged(a, b, 1.0/32) || captionChanged(b, a, -1.0/32) {
		t.Fatal("expected the same strip after vertical alignment in either direction")
	}
}

func TestKeypointRoundTrip(t *testing.T) {
	points := make([]keypoint, maxKeypoints)
	for i := range points {
		points[i] = keypoint{byte(i), byte(255 - i), 1 << i, 1 << (63 - i)}
	}
	data := encodeKeypoints(points)
	if len(data) != 1153 || !slices.Equal(decodeKeypoints(data), points) {
		t.Fatal("keypoints did not round-trip in 1153 bytes")
	}
	if n, x, y, ok := matchKeypoints(data, data); !ok || n != len(points) || x != 0 || y != 0 {
		t.Fatalf("self-match: %d inliers, shift (%v,%v), ok=%t", n, x, y, ok)
	}
	for _, invalid := range [][]byte{nil, data[:len(data)-1], encodeKeypoints(points[:11])} {
		if _, _, _, ok := matchKeypoints(data, invalid); ok {
			t.Error("matched incomplete keypoints")
		}
	}
}

func TestExtractKeypoints(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 256, 256))
	flat := extractKeypoints(img)
	if _, _, _, ok := matchKeypoints(flat, flat); ok {
		t.Fatal("solid images should skip keypoint matching")
	}
	for i := range img.Pix {
		img.Pix[i] = byte(i * (i/256 + 1))
	}
	first, second := extractKeypoints(img), extractKeypoints(img)
	if !bytes.Equal(first, second) || len(decodeKeypoints(first)) != maxKeypoints {
		t.Fatal("expected deterministic features from both scales")
	}
}

func TestComparisonFiltersUnrelatedHits(t *testing.T) {
	a := Picture{
		PHash:     goimagehash.NewImageHash(0, goimagehash.PHash),
		DHash:     goimagehash.NewImageHash(0, goimagehash.DHash),
		Keypoints: testFeatures(12),
	}
	for _, tc := range []struct {
		name   string
		p, d   uint64
		points []byte
		want   Result
	}{
		{"near pHash with keypoints", 0x7ff, 0x1f, testFeatures(8), Result{Kind: Similar, Distance: 11}},
		{"near pHash rejected by keypoints", 0x7ff, 0x1f, testFeatures(5), Result{}},
		{"near pHash without legacy keypoints", 0x3ff, 0x3fff, nil, Result{}},
		{"legacy duplicate still matches", 0xff, 0x3fff, nil, Result{Kind: Duplicate, Distance: 8}},
		{"far pHash with strong keypoints", 0xfffff, 0x1f, testFeatures(10), Result{Kind: Similar, Distance: 20}},
		{"far pHash with weak keypoints", 0xfffff, 0x1f, testFeatures(9), Result{}},
		{"far pHash without legacy keypoints", 0xfffff, 0x1f, nil, Result{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Picture{
				PHash:     goimagehash.NewImageHash(tc.p, goimagehash.PHash),
				DHash:     goimagehash.NewImageHash(tc.d, goimagehash.DHash),
				Keypoints: tc.points,
			}
			score, err := Compare(a, b)
			if err != nil {
				t.Fatal(err)
			}
			if got := score.Comparison(); got != tc.want {
				t.Fatalf("got %+v (score=%+v), want %+v", got, score, tc.want)
			}
		})
	}
}
