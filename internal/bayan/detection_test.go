package bayan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/nfnt/resize"
	"github.com/sleroq/bayan/internal/match"
	"github.com/sleroq/bayan/internal/storage"
)

type pictureDetection string

const (
	distinctPicture  pictureDetection = "distinct"
	duplicatePicture pictureDetection = "duplicate"
	sameTemplate     pictureDetection = "same-template"
)

func TestBayanDetectionFromTelegramCases(t *testing.T) {
	requireUnlockedBayanCorpus(t)

	tests := []struct {
		botReplyID int
		originalID int
		want       pictureDetection
		knownIssue string
	}{
		{botReplyID: 609365, originalID: 424991, want: distinctPicture},
		{botReplyID: 609747, originalID: 385834, want: distinctPicture},
		{botReplyID: 609276, originalID: 604440, want: duplicatePicture},
		{botReplyID: 609149, originalID: 474240, want: duplicatePicture},
		{botReplyID: 607015, originalID: 322262, want: sameTemplate},
		{botReplyID: 606654, originalID: 241418, want: distinctPicture},
		{botReplyID: 606571, originalID: 504540, want: duplicatePicture},
		{botReplyID: 606551, originalID: 163523, want: distinctPicture},
		{botReplyID: 606020, originalID: 284718, want: distinctPicture},
		{botReplyID: 606005, originalID: 605792, want: distinctPicture},
		{botReplyID: 605979, originalID: 243425, want: distinctPicture},
		{botReplyID: 605786, originalID: 537129, want: distinctPicture},
		{botReplyID: 605776, originalID: 449572, want: duplicatePicture},
		{botReplyID: 605773, originalID: 572864, want: distinctPicture},
		{botReplyID: 605758, originalID: 481513, want: duplicatePicture},
		{botReplyID: 605478, originalID: 508567, want: sameTemplate},
		{botReplyID: 605472, originalID: 374660, want: distinctPicture},
	}

	var validation metrics
	for _, test := range tests {
		current := fmt.Sprintf("%d-current.jpg", test.botReplyID)
		original := fmt.Sprintf("%d-original.jpg", test.botReplyID)
		score := compareImages(t, current, original)
		validation.record(test.want, score.Duplicate())
		if score.Duplicate() != (test.want == duplicatePicture) {
			if test.knownIssue == "" {
				t.Errorf("unexpected verdict for %d vs %d: %+v", test.botReplyID, test.originalID, score)
			} else {
				t.Logf("known failure %d: %s", test.botReplyID, test.knownIssue)
			}
		} else if test.knownIssue != "" {
			t.Errorf("remove resolved known issue for %d", test.botReplyID)
		}
	}
	validation.report(t, "manual validation")
	t.Run("review_manifest", testBayanReviewManifest)
}

func requireUnlockedBayanCorpus(t *testing.T) {
	t.Helper()
	manifest := filepath.Join("testdata", "bayan", "reviews.json")
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("read review manifest: %v", err)
	}
	if bytes.HasPrefix(data, []byte("\x00GITCRYPT\x00")) {
		if os.Getenv("BAYAN_EVALUATE") == "1" {
			t.Fatal("release evaluation requires git-crypt unlock")
		}
		t.Skip("Bayan regression corpus is encrypted; run git-crypt unlock")
	}
}

type bayanReview struct {
	Source struct {
		Name string `json:"name"`
		Type string `json:"type"`
		ID   int64  `json:"id"`
	} `json:"source"`
	BotReplyID      int              `json:"botReplyId"`
	CurrentID       int              `json:"currentId"`
	OriginalID      int              `json:"originalId"`
	Classification  pictureDetection `json:"classification"`
	Note            string           `json:"note"`
	BotReplyLink    string           `json:"botReplyLink"`
	CurrentLink     string           `json:"currentLink"`
	OriginalLink    string           `json:"originalLink"`
	CurrentMedia    string           `json:"currentMedia"`
	OriginalMedia   string           `json:"originalMedia"`
	Tags            []string         `json:"tags"`
	CurrentFixture  bayanFixture     `json:"currentFixture"`
	OriginalFixture bayanFixture     `json:"originalFixture"`
}

type bayanFixture struct {
	Type       string   `json:"type"`
	SourcePath string   `json:"sourcePath"`
	Fixtures   []string `json:"fixtures"`
}

func testBayanReviewManifest(t *testing.T) {
	manifestPath := filepath.Join("testdata", "bayan", "reviews.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read review manifest: %v", err)
	}

	var reviews []bayanReview
	if err := json.Unmarshal(data, &reviews); err != nil {
		t.Fatalf("decode review manifest: %v", err)
	}
	if len(reviews) != 573 {
		t.Fatalf("review manifest has %d cases, want 573", len(reviews))
	}

	seen := make(map[int]struct{}, len(reviews))
	for _, review := range reviews {
		validateBayanReview(t, review, seen)
	}

	evaluate(t, reviews)
}

func validateBayanReview(t *testing.T, review bayanReview, seen map[int]struct{}) {
	t.Helper()
	if review.BotReplyID == 0 || review.CurrentID == 0 || review.OriginalID == 0 {
		t.Fatalf("review has empty message ID: %+v", review)
	}
	if _, exists := seen[review.BotReplyID]; exists {
		t.Fatalf("duplicate bot reply ID %d", review.BotReplyID)
	}
	seen[review.BotReplyID] = struct{}{}
	if !validPictureDetection(review.Classification) {
		t.Fatalf("message %d has invalid classification %q", review.BotReplyID, review.Classification)
	}
	if !review.hasSourceIdentity() {
		t.Fatalf("message %d has incomplete source identity", review.BotReplyID)
	}
	if review.Tags == nil {
		t.Fatalf("message %d has no tags array", review.BotReplyID)
	}
	validateBayanFixture(t, review.BotReplyID, review.CurrentMedia, review.CurrentFixture)
	validateBayanFixture(t, review.BotReplyID, review.OriginalMedia, review.OriginalFixture)
}

func validPictureDetection(classification pictureDetection) bool {
	return classification == duplicatePicture || classification == distinctPicture || classification == sameTemplate
}

func (review bayanReview) hasSourceIdentity() bool {
	return review.Source.ID != 0 &&
		review.Source.Name != "" &&
		review.Source.Type != "" &&
		review.BotReplyLink != "" &&
		review.CurrentLink != "" &&
		review.OriginalLink != ""
}

func validateBayanFixture(t *testing.T, botReplyID int, media string, fixture bayanFixture) {
	t.Helper()
	wantFiles := 1
	if fixture.Type == "video" {
		wantFiles = 4
	} else if fixture.Type != "image" {
		t.Fatalf("message %d has invalid fixture type %q", botReplyID, fixture.Type)
	}
	if media == "" || fixture.SourcePath != media || len(fixture.Fixtures) != wantFiles {
		t.Fatalf("message %d has invalid %s fixture for %q", botReplyID, fixture.Type, media)
	}
	for _, asset := range fixture.Fixtures {
		if asset == "" {
			t.Fatalf("message %d has an empty fixture path", botReplyID)
		}
	}
}

func videoFixtureHashes(t *testing.T, fixture bayanFixture, cache map[string]*goimagehash.ImageHash) *storage.VideoHashes {
	t.Helper()
	return &storage.VideoHashes{
		FrameA: cachedFixtureHash(t, fixture.Fixtures[0], cache),
		FrameB: cachedFixtureHash(t, fixture.Fixtures[1], cache),
		FrameC: cachedFixtureHash(t, fixture.Fixtures[2], cache),
		FrameD: cachedFixtureHash(t, fixture.Fixtures[3], cache),
	}
}

func cachedFixtureHash(t *testing.T, fixture string, cache map[string]*goimagehash.ImageHash) *goimagehash.ImageHash {
	t.Helper()
	if hash := cache[fixture]; hash != nil {
		return hash
	}
	hash, _, err := hashPicFile(filepath.Join("testdata", "bayan", filepath.FromSlash(fixture)))
	if err != nil {
		t.Fatalf("hash fixture %q: %v", fixture, err)
	}
	cache[fixture] = hash
	return hash
}

func compareImages(t *testing.T, current, original string) match.Distance {
	t.Helper()
	load := func(name string) match.Picture {
		p, err := imageFixture(t.Context(), name, 0, nil)
		if err != nil {
			t.Fatalf("fingerprint %q: %v", name, err)
		}
		return p
	}
	return comparePictures(t, load(current), load(original))
}

func comparePictures(t *testing.T, current, original match.Picture) match.Distance {
	t.Helper()
	score, err := match.Compare(current, original)
	if err != nil {
		t.Fatal(err)
	}
	return score
}

func imageFixture(ctx context.Context, name string, size uint, ocr match.TextExtractor) (match.Picture, error) {
	f, err := os.Open(filepath.Join("testdata", "bayan", name))
	if err != nil {
		return match.Picture{}, err
	}
	defer func() { _ = f.Close() }()
	img, err := jpeg.Decode(f)
	if err != nil {
		return match.Picture{}, err
	}
	if size != 0 {
		img, err = simulatedPhoto(img, size)
		if err != nil {
			return match.Picture{}, err
		}
	}
	p, err := match.Fingerprint(img)
	if err != nil || ocr == nil {
		return p, err
	}
	text, err := ocr.ExtractText(ctx, img)
	if err != nil {
		return match.Picture{}, fmt.Errorf("extract text: %w", err)
	}
	p.TextLen, p.TextHash = text.Len, text.Hash
	return p, nil
}

func simulatedPhoto(img image.Image, size uint) (image.Image, error) {
	img = resize.Thumbnail(size, size, img, resize.Lanczos3)
	// Only the historical thumbnail benchmark includes an extra JPEG round trip.
	if size != 90 {
		return img, nil
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	return jpeg.Decode(&buf)
}

// Fingerprint each content-addressed path once per resolution. Bound concurrent
// Tesseract processes as well as the number of decoded images held in memory.
func fixturePictures(t *testing.T, reviews []bayanReview, size uint, ocr match.TextExtractor) map[string]*match.Picture {
	t.Helper()
	cache := make(map[string]*match.Picture)
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, r := range reviews {
		for _, f := range []bayanFixture{r.CurrentFixture, r.OriginalFixture} {
			name := f.Fixtures[0]
			if f.Type != "image" || cache[name] != nil {
				continue
			}
			p := new(match.Picture)
			cache[name] = p
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				var err error
				*p, err = imageFixture(t.Context(), name, size, ocr)
				if err != nil {
					t.Errorf("fingerprint %q at size %d: %v", name, size, err)
				}
			})
		}
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return cache
}

// If A and C were each reviewed as duplicates of B, compare A and C
// directly. These inferred labels are not part of the manual release gate.
func checkUnreportedPairs(t *testing.T, reviews []bayanReview, full map[string]*match.Picture) {
	neighbors := make(map[int][]int)
	files := make(map[int]string)
	for _, r := range reviews {
		if r.CurrentFixture.Type != "image" || r.Classification != duplicatePicture {
			continue
		}
		a, b := r.CurrentID, r.OriginalID
		files[a], files[b] = r.CurrentFixture.Fixtures[0], r.OriginalFixture.Fixtures[0]
		neighbors[a] = append(neighbors[a], b)
		neighbors[b] = append(neighbors[b], a)
	}
	var inferred metrics
	for _, ids := range neighbors {
		for i, a := range ids {
			for _, b := range ids[:i] {
				score := comparePictures(t, *full[files[a]], *full[files[b]])
				inferred.record(duplicatePicture, score.Duplicate())
				if !score.Duplicate() {
					t.Logf("possible missed duplicate: %d vs %d (%+v)", a, b, score)
				}
			}
		}
	}
	inferred.report(t, "inferred duplicate pairs")
}

type metrics struct{ tp, fn, distinctFP, relatedFP, tn int }

func (m *metrics) record(want pictureDetection, reply bool) {
	switch {
	case want == duplicatePicture && reply:
		m.tp++
	case want == duplicatePicture:
		m.fn++
	case !reply:
		m.tn++
	case want == sameTemplate:
		m.relatedFP++
	default:
		m.distinctFP++
	}
}

func (m metrics) report(t *testing.T, name string) {
	fp := m.relatedFP + m.distinctFP
	precision := 100 * float64(m.tp) / float64(max(1, m.tp+fp))
	recall := 100 * float64(m.tp) / float64(max(1, m.tp+m.fn))
	t.Logf("%s: TP=%d FN=%d FP=%d (distinct=%d related=%d) TN=%d precision=%.2f%% recall=%.2f%%",
		name, m.tp, m.fn, fp, m.distinctFP, m.relatedFP, m.tn, precision, recall)
}

type predictions struct{ duplicate, related, distinct int }

type imageMetrics struct {
	metrics
	rows map[pictureDetection]predictions
}

func (m *imageMetrics) recordImage(want pictureDetection, score match.Distance) {
	if m.rows == nil {
		m.rows = make(map[pictureDetection]predictions)
	}
	m.record(want, score.Duplicate())
	row := m.rows[want]
	switch score.Automatic().Kind {
	case match.Duplicate:
		row.duplicate++
	case match.Related:
		row.related++
	default:
		row.distinct++
	}
	m.rows[want] = row
}

func (m imageMetrics) report(t *testing.T, name string) {
	m.metrics.report(t, name)
	t.Logf("%s: actual -> duplicate / related / distinct", name)
	for _, label := range []pictureDetection{duplicatePicture, sameTemplate, distinctPicture} {
		row := m.rows[label]
		t.Logf("  %s -> %d / %d / %d", label, row.duplicate, row.related, row.distinct)
	}
}

type failures map[string]bool

func knownFailures(t *testing.T) failures {
	data, err := os.ReadFile("testdata/bayan/known-failures.txt")
	if err != nil {
		t.Fatal(err)
	}
	known := make(failures)
	for id := range strings.FieldsSeq(string(data)) {
		if strings.HasPrefix(id, "thumbnail:") && os.Getenv("BAYAN_EVALUATE") != "1" {
			continue
		}
		known[id] = true
	}
	return known
}

func (known failures) check(t *testing.T, mode string, r bayanReview, reply bool) {
	t.Helper()
	if reply == (r.Classification == duplicatePicture) {
		return
	}
	key := fmt.Sprintf("%s:%d", mode, r.BotReplyID)
	if !known[key] || r.Classification == duplicatePicture {
		t.Errorf("regression %s want %s", key, r.Classification)
	}
	delete(known, key)
}

func evaluate(t *testing.T, reviews []bayanReview) {
	known := knownFailures(t)
	var video, legacy, strict, global metrics
	var production imageMetrics
	full := fixturePictures(t, reviews, 0, nil)
	cache := make(map[string]*goimagehash.ImageHash)

	for _, r := range reviews {
		a, b := r.CurrentFixture, r.OriginalFixture
		if a.Type != b.Type {
			t.Fatalf("mixed media: %d", r.BotReplyID)
		}
		if a.Type == "video" {
			dist, err := averageVideoHashDistance(videoFixtureHashes(t, a, cache), videoFixtureHashes(t, b, cache))
			if err != nil {
				t.Fatal(err)
			}
			duplicate := match.Video(dist).Kind == match.Duplicate
			video.record(r.Classification, duplicate)
			known.check(t, "video", r, duplicate)
			continue
		}

		current, original := a.Fixtures[0], b.Fixtures[0]
		score := comparePictures(t, *full[current], *full[original])
		legacy.record(r.Classification, score.P < 10)
		strict.record(r.Classification, score.P < 8)
		old := match.Distance{P: score.P, D: score.D}
		global.record(r.Classification, old.Duplicate())
		known.check(t, "global", r, old.Duplicate())
		production.recordImage(r.Classification, score)
		known.check(t, "image", r, score.Duplicate())
	}

	legacy.report(t, "legacy p<10")
	strict.report(t, "strict p<8")
	global.report(t, "historical rows p<10 d<15")
	production.report(t, "images with regions")
	video.report(t, "video frames")
	if os.Getenv("BAYAN_EVALUATE") == "1" {
		evaluatePhotoSizes(t, reviews, full, known)
		checkUnreportedPairs(t, reviews, full)
	}

	for key := range known {
		t.Errorf("resolved or missing failure: %s", key)
	}
	checkReleaseLimits(t, production.metrics, video)
}

func evaluatePhotoSizes(t *testing.T, reviews []bayanReview, full map[string]*match.Picture, known failures) {
	thumbnails := fixturePictures(t, reviews, 90, nil)
	var thumb metrics
	var mixed imageMetrics
	for _, r := range reviews {
		if r.CurrentFixture.Type != "image" {
			continue
		}
		current, original := r.CurrentFixture.Fixtures[0], r.OriginalFixture.Fixtures[0]
		oldPhoto := thumbnails[original]
		small := comparePictures(t, *thumbnails[current], *oldPhoto)
		thumb.record(r.Classification, small.Duplicate())
		known.check(t, "thumbnail", r, small.Duplicate())

		row := match.Picture{PHash: oldPhoto.PHash, DHash: oldPhoto.DHash}
		mixed.recordImage(r.Classification, comparePictures(t, *full[current], row))
	}
	thumb.report(t, "simulated 90px thumbnails")
	mixed.report(t, "full resolution vs legacy 90px rows")
	if mixed.tp != 275 || mixed.fn != 0 {
		t.Errorf("legacy rows: got %d true positives and %d misses, want 275 and 0", mixed.tp, mixed.fn)
	}

	ocr := match.NewTesseractOCR()
	if !ocr.Available() {
		t.Log("skipping OCR evaluation: tesseract not in PATH")
		return
	}
	photos := fixturePictures(t, reviews, 800, ocr)
	var visual metrics
	var withOCR imageMetrics
	for _, r := range reviews {
		if r.CurrentFixture.Type != "image" {
			continue
		}
		current, original := *photos[r.CurrentFixture.Fixtures[0]], *photos[r.OriginalFixture.Fixtures[0]]
		score := comparePictures(t, current, original)
		withOCR.recordImage(r.Classification, score)

		// Compare at the same resolution to separate resizing effects from OCR.
		current.TextLen, current.TextHash = 0, nil
		original.TextLen, original.TextHash = 0, nil
		baseline := comparePictures(t, current, original)
		visual.record(r.Classification, baseline.Duplicate())
		if r.Classification == duplicatePicture && !score.Duplicate() {
			t.Logf("missed duplicate at 800px: %d (visual=%+v OCR=%+v)", r.BotReplyID, baseline, score)
		}
	}
	visual.report(t, "simulated 800px visual only")
	withOCR.report(t, "images with regions + OCR")
	checkOCRReleaseLimits(t, withOCR)
}

func checkOCRReleaseLimits(t *testing.T, withOCR imageMetrics) {
	t.Helper()
	if withOCR.tp != 275 || withOCR.fn != 0 || withOCR.distinctFP > 2 || withOCR.relatedFP > 18 {
		t.Errorf("OCR release limits exceeded: tp=%d fn=%d distinctFP=%d relatedFP=%d",
			withOCR.tp, withOCR.fn, withOCR.distinctFP, withOCR.relatedFP)
	}
}

func checkReleaseLimits(t *testing.T, production, video metrics) {
	t.Helper()
	if production.distinctFP > 2 || production.relatedFP > 22 || production.tp < 275 || video.tp < 135 {
		t.Error("corpus release limits exceeded")
	}
}
