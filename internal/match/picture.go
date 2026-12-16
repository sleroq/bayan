package match

import (
	"image"
	"image/color"
	"math/bits"
	"slices"

	"github.com/corona10/goimagehash"
	"github.com/nfnt/resize"
)

type Picture struct {
	PHash, DHash *goimagehash.ImageHash
	Bands        []byte
}

type Distance struct {
	P, D    int
	Related bool
}

func (d Distance) Duplicate() bool {
	return d.P < 10 && d.D < 15 && !d.Related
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
	if score.Duplicate() && len(a.Bands) == bandBytes && len(b.Bands) == bandBytes {
		coarse := bandChanges(a.Bands[:coarseBytes], b.Bands[:coarseBytes])
		// A global alignment change makes fine edges unreliable.
		if coarse[3] <= 20 {
			fine := bandChanges(a.Bands[coarseBytes:], b.Bands[coarseBytes:])
			score.Related = coarse[7] > 2*coarse[3]+20 || fine[7] > 2*fine[3]+23
		}
	}
	return score, nil
}

func Fingerprint(img image.Image) (Picture, error) {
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
	return Picture{PHash: p, DHash: d, Bands: bands}, nil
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

// A changed caption tends to affect a single strip much more than the
// rest. Global rescaling or recompression changes many strips together.
func bandChanges(a, b []byte) [8]int {
	var scores [8]int
	width := len(a) / len(scores)
	for i := range scores {
		// Smooth sparse strips with 1/8 of the sample count.
		changed, total := 0, width/2
		for j := i * width; j < (i+1)*width; j++ {
			changed += bits.OnesCount8(a[j] ^ b[j])
			total += bits.OnesCount8(a[j]) + bits.OnesCount8(b[j])
		}
		scores[i] = 100 * changed / total
	}
	slices.Sort(scores[:])
	return scores
}
