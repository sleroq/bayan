package bayan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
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
		{botReplyID: 606654, originalID: 241418, want: distinctPicture, knownIssue: "current false positive"},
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
		score := compareImages(t, current, original, false)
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
		if os.Getenv("BAYAN_EVALUATE") != "" {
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
	if os.Getenv("BAYAN_EVALUATE") != "" {
		checkUnreportedPairs(t, reviews)
	}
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

func compareImages(t *testing.T, current, original string, thumbnail bool) match.Distance {
	t.Helper()
	score, err := match.Compare(imageFixture(t, current, thumbnail), imageFixture(t, original, thumbnail))
	if err != nil {
		t.Fatal(err)
	}
	return score
}

func imageFixture(t *testing.T, name string, thumbnail bool) match.Picture {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "bayan", name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if thumbnail {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, resize.Thumbnail(90, 90, img, resize.Lanczos3), &jpeg.Options{Quality: 75}); err != nil {
			t.Fatal(err)
		}
		img, err = jpeg.Decode(&buf)
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := match.Fingerprint(img)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// If A and C were each reviewed as duplicates of B, compare A and C
// directly. These inferred labels are not part of the manual release gate.
func checkUnreportedPairs(t *testing.T, reviews []bayanReview) {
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
				score := compareImages(t, files[a], files[b], false)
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

type failures map[string]bool

func knownFailures(t *testing.T) failures {
	data, err := os.ReadFile("testdata/bayan/known-failures.txt")
	if err != nil {
		t.Fatal(err)
	}
	known := make(failures)
	for id := range strings.FieldsSeq(string(data)) {
		if strings.HasPrefix(id, "thumbnail:") && os.Getenv("BAYAN_EVALUATE") == "" {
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
	var video, legacy, strict, global, production, thumb metrics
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
			video.record(r.Classification, videoMatches(dist))
			known.check(t, "video", r, videoMatches(dist))
			continue
		}

		score := compareImages(t, a.Fixtures[0], b.Fixtures[0], false)
		legacy.record(r.Classification, score.P < 10)
		strict.record(r.Classification, score.P < 8)
		old := score
		old.Related = false
		global.record(r.Classification, old.Duplicate())
		known.check(t, "global", r, old.Duplicate())
		production.record(r.Classification, score.Duplicate())
		known.check(t, "image", r, score.Duplicate())
		if os.Getenv("BAYAN_EVALUATE") != "" {
			small := compareImages(t, a.Fixtures[0], b.Fixtures[0], true)
			thumb.record(r.Classification, small.Duplicate())
			known.check(t, "thumbnail", r, small.Duplicate())
		}
	}

	legacy.report(t, "legacy p<10")
	strict.report(t, "strict p<8")
	global.report(t, "historical rows p<10 d<15")
	production.report(t, "images with regions")
	video.report(t, "video frames")
	if os.Getenv("BAYAN_EVALUATE") != "" {
		thumb.report(t, "simulated 90px thumbnails")
	}

	for key := range known {
		t.Errorf("resolved or missing failure: %s", key)
	}
	checkReleaseLimits(t, production, video)
}

func checkReleaseLimits(t *testing.T, production, video metrics) {
	t.Helper()
	if production.distinctFP > 10 || production.relatedFP > 25 || production.tp < 275 || video.tp < 135 {
		t.Error("corpus release limits exceeded")
	}
}
