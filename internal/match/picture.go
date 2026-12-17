package match

import (
	"errors"
	"image"
	"image/color"
	"math"
	"math/bits"
	"slices"

	"github.com/corona10/goimagehash"
	"github.com/nfnt/resize"
)

type Picture struct {
	PHash, DHash *goimagehash.ImageHash
	Bands        []byte
	Keypoints    []byte // Encoded local features, absent on legacy rows.
	TextLen      uint16 // Normalized high-confidence OCR character count.
	TextHash     []byte // 64-byte MinHash of 4-grams, absent without OCR.
}

type Distance struct {
	P, D     int
	Related  bool
	Distinct bool
	Similar  bool // Confirmed by local keypoints for broader /compare matches.
}

func (d Distance) Duplicate() bool {
	return d.P < 10 && d.D < 15 && !d.Related && !d.Distinct
}

func Compare(a, b Picture) (Distance, error) {
	p, err := a.PHash.Distance(b.PHash)
	if err != nil {
		return Distance{}, err
	}
	d, err := a.DHash.Distance(b.DHash)
	if err != nil {
		return Distance{}, err
	}
	score := Distance{P: p, D: d}
	if d >= 15 {
		return score, nil
	}
	if p >= 14 {
		inliers, _, _, ok := matchKeypoints(a.Keypoints, b.Keypoints)
		score.Similar = ok && inliers >= 10
		return score, nil
	}
	return verifyCandidate(a, b, score), nil
}

func verifyCandidate(a, b Picture, score Distance) Distance {
	inliers, _, dy, ok := matchKeypoints(a.Keypoints, b.Keypoints)
	if !score.strongVisual(inliers) && textMismatch(a, b) {
		score.Distinct = ok && inliers < 8
		score.Related = !score.Distinct && score.P < 10
		return score
	}
	if ok && inliers < 6 {
		score.Distinct = true
		return score
	}
	if score.P >= 10 {
		// Only surface looser /compare hits when local keypoints confirm overlap.
		score.Distinct = !ok
		return score
	}
	if inliers < 10 {
		dy = 0
	}
	score.Related = captionChanged(a.Bands, b.Bands, dy)
	return score
}

func (d Distance) strongVisual(inliers int) bool {
	return d.P+d.D <= 1 && inliers >= 3*maxKeypoints/4
}

func textMismatch(a, b Picture) bool {
	return a.TextLen >= 20 && b.TextLen >= 20 &&
		len(a.TextHash) == TextMinHashBytes && len(b.TextHash) == TextMinHashBytes &&
		minHashJaccard(a.TextHash, b.TextHash) < 0.15
}

// Correct for chance collisions between unrelated 8-bit hashes.
func minHashJaccard(a, b []byte) float64 {
	matches := 0
	for i := range a {
		if a[i] == b[i] {
			matches++
		}
	}
	return max(0, (float64(matches)/float64(len(a))-1.0/256)/(255.0/256))
}

var errEmptyImage = errors.New("empty image")

func Fingerprint(img image.Image) (Picture, error) {
	if img.Bounds().Empty() {
		return Picture{}, errEmptyImage
	}
	p, err := goimagehash.PerceptionHash(img)
	if err != nil {
		return Picture{}, err
	}
	d, err := goimagehash.DifferenceHash(img)
	if err != nil {
		return Picture{}, err
	}
	bands := make([]byte, bandBytes)
	edges(img, bands[:coarseBytes], 32, 8)
	edges(img, bands[coarseBytes:], 48, 20)
	return Picture{PHash: p, DHash: d, Bands: bands, Keypoints: extractKeypoints(img)}, nil
}

// Two bits per horizontal gradient: rising, falling, or flat. The finer
// scale ignores weak edges so JPEG artifacts don't look like new captions.
const coarseBytes = 32 * 32 / 4
const bandBytes = coarseBytes + 48*48/4

func edges(img image.Image, dst []byte, size, threshold int) {
	small := resize.Resize(uint(size+1), uint(size), img, resize.Bilinear)
	for y := range size {
		prev := int(color.GrayModel.Convert(small.At(0, y)).(color.Gray).Y)
		for x := range size {
			v := int(color.GrayModel.Convert(small.At(x+1, y)).(color.Gray).Y)
			i := y*size + x
			switch {
			case v-prev > threshold:
				dst[i/4] |= 1 << (2 * (i % 4))
			case prev-v > threshold:
				dst[i/4] |= 2 << (2 * (i % 4))
			}
			prev = v
		}
	}
}

func captionChanged(a, b []byte, dy float64) bool {
	if len(a) != bandBytes || len(b) != bandBytes {
		return false
	}
	coarse := bandChanges(a[:coarseBytes], b[:coarseBytes], 32, dy)
	// A global alignment change makes fine edges unreliable.
	if coarse[3] > 20 {
		return false
	}
	fine := bandChanges(a[coarseBytes:], b[coarseBytes:], 48, dy)
	return coarse[7] > 2*coarse[3]+20 || fine[7] > 2*fine[3]+23
}

// A changed caption tends to affect a single strip much more than the
// rest. Global rescaling or recompression changes many strips together.
func bandChanges(a, b []byte, size int, dy float64) [8]int {
	var scores [8]int
	width := len(a) / len(scores)
	// Align whole rows and compare only the overlap of the two pictures.
	if dy < 0 {
		a, b, dy = b, a, -dy
	}
	b = b[int(math.Round(dy*float64(size)))*size/4:]
	for i := range scores {
		// Smooth sparse strips with 1/8 of the sample count.
		changed, total := 0, width/2
		for j := i * width; j < min((i+1)*width, len(b)); j++ {
			changed += bits.OnesCount8(a[j] ^ b[j])
			total += bits.OnesCount8(a[j]) + bits.OnesCount8(b[j])
		}
		scores[i] = 100 * changed / total
	}
	slices.Sort(scores[:])
	return scores
}
