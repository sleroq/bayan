package bayan

import (
	"context"
	"errors"
	"image"
	"image/color"
	"reflect"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/go-telegram/bot/models"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
	"go.uber.org/zap"
)

func TestSelectPhoto(t *testing.T) {
	small := models.PhotoSize{Width: 90, Height: 60}
	medium := models.PhotoSize{Width: 320, Height: 240}
	portrait := models.PhotoSize{Width: 480, Height: 640}
	large := models.PhotoSize{Width: 800, Height: 600}
	largest := models.PhotoSize{Width: 1280, Height: 960}
	for _, tc := range []struct {
		name   string
		photos []models.PhotoSize
		want   models.PhotoSize
	}{
		{"empty", nil, models.PhotoSize{}},
		{"single", []models.PhotoSize{small}, small},
		{"first large enough", []models.PhotoSize{small, medium, large, largest}, large},
		{"portrait at threshold", []models.PhotoSize{medium, portrait, large}, portrait},
		{"largest available", []models.PhotoSize{small, medium}, medium},
		{"unsorted above threshold", []models.PhotoSize{largest, large, medium}, large},
		{"unsorted below threshold", []models.PhotoSize{medium, small}, medium},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectPhoto(tc.photos); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

type stubOCR struct {
	text match.TextFingerprint
	err  error
}

func (ocr stubOCR) ExtractText(context.Context, image.Image) (match.TextFingerprint, error) {
	return ocr.text, ocr.err
}

func TestFingerprintPictureCanceledWaitingForOCR(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 64, 64))
	visual, err := match.Fingerprint(img)
	if err != nil {
		t.Fatal(err)
	}
	b := bayanBot{
		logger:   zap.NewNop(),
		ocr:      stubOCR{text: match.FingerprintText("A detailed caption about the weather")},
		ocrSlots: make(chan struct{}, 1),
	}
	b.ocrSlots <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := b.fingerprintPicture(ctx, img)
	if err != nil || !reflect.DeepEqual(got, visual) {
		t.Fatalf("expected visual-only fingerprint after cancellation, err=%v", err)
	}
}

func TestPictureOCRFailure(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 64, 64))
	b := bayanBot{logger: zap.NewNop()}
	visual, err := b.fingerprintPicture(t.Context(), img)
	if err != nil {
		t.Fatal(err)
	}
	b.ocr = stubOCR{text: match.FingerprintText("partial text"), err: errors.New("OCR failed")}
	got, err := b.fingerprintPicture(t.Context(), img)
	if err != nil || !reflect.DeepEqual(got, visual) {
		t.Fatalf("expected visual-only fingerprint after OCR failure, err=%v", err)
	}
}

func unrelatedKeypoints(t *testing.T) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 256, 256))
	for i := range img.Pix {
		img.Pix[i] = byte(i ^ (i / 256))
	}
	p, err := match.Fingerprint(img)
	if err != nil {
		t.Fatal(err)
	}
	return p.Keypoints
}

func TestPictureTextMismatch(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 256, 256))
	for i := range img.Pix {
		img.Pix[i] = byte(i * (i/256 + 1))
	}
	b := bayanBot{logger: zap.NewNop(), ocr: stubOCR{text: match.FingerprintText("A detailed caption about the weather")}}
	current, err := b.fingerprintPicture(t.Context(), img)
	if err != nil {
		t.Fatal(err)
	}
	other := match.FingerprintText("Fresh bread and pastries for sale")
	candidate := &storage.MessagePicture{ID: 1, Picture: current}
	candidate.TextLen, candidate.TextHash = other.Len, other.Hash
	candidate.PHash = goimagehash.NewImageHash(current.PHash.GetHash()^1, goimagehash.PHash)
	candidate.DHash = goimagehash.NewImageHash(current.DHash.GetHash()^3, goimagehash.DHash)

	// Hold the global hashes and bands fixed while changing local features.
	for _, tc := range []struct {
		name                  string
		keypoints             []byte
		automatic, comparison match.Result
	}{
		{"few matches", unrelatedKeypoints(t), match.Result{}, match.Result{}},
		{"many matches", current.Keypoints, match.Result{Kind: match.Related, Distance: 1}, match.Result{Kind: match.Related, Distance: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate.Keypoints = tc.keypoints
			score, err := match.Compare(current, candidate.Picture)
			if err != nil || score.Distinct != (tc.automatic == match.Result{}) {
				t.Fatalf("unexpected verdict: %+v, err=%v", score, err)
			}
			auto, compare := pictureResults(t, current, candidate)
			if auto != tc.automatic || compare != tc.comparison {
				t.Fatalf("automatic: %+v, compare: %+v, want %+v and %+v", auto, compare, tc.automatic, tc.comparison)
			}
		})
	}
}

func testStore(t *testing.T) *storage.Storage {
	t.Helper()
	s, err := storage.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func pictureResults(t *testing.T, pic match.Picture, candidate *storage.MessagePicture) (match.Result, match.Result) {
	t.Helper()
	b := bayanBot{store: testStore(t)}
	if err := b.store.SaveMessagePicture(&models.Message{ID: candidate.ID}, candidate.Picture); err != nil {
		t.Fatal(err)
	}
	find := func(mode storage.SearchMode) match.Result {
		hits, err := b.findPictures(t.Context(), &models.Message{ID: 42}, pic, mode)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 {
			return match.Result{}
		}
		return hits[0].Result
	}
	return find(storage.BestAutomatic), find(storage.AllSimilar)
}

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

	for _, tc := range []struct {
		name                  string
		id                    int
		p, d                  uint64
		bands                 []byte
		automatic, comparison match.Kind
	}{
		{"identical", 1, 0, 0, base.Bands, match.Duplicate, match.Duplicate},
		{"legacy near match", 1, 0x1ff, 0x3fff, nil, match.Duplicate, match.Duplicate},
		{"pHash boundary", 1, 0x3ff, 0, nil, "", ""},
		{"pHash too far for compare", 1, 0x3fff, 0, nil, "", ""},
		{"dHash boundary", 1, 0, 0x7fff, nil, "", ""},
		{"same global hashes with changed caption", 1, 0, 0, caption.Bands, match.Related, match.Related},
		{"self", 42, 0, 0, nil, "", ""},
		{"later post", 43, 0, 0, nil, "", match.Duplicate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := &storage.MessagePicture{ID: tc.id, Picture: match.Picture{
				PHash: goimagehash.NewImageHash(base.PHash.GetHash()^tc.p, goimagehash.PHash),
				DHash: goimagehash.NewImageHash(base.DHash.GetHash()^tc.d, goimagehash.DHash),
				Bands: tc.bands,
			}}
			auto, compare := pictureResults(t, base, candidate)
			if auto.Kind != tc.automatic || compare.Kind != tc.comparison {
				t.Fatalf("automatic: %+v, compare: %+v, want %q and %q", auto, compare, tc.automatic, tc.comparison)
			}
		})
	}
}
