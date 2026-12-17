package match

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
	"math"
	"math/bits"
	"math/rand/v2"

	"github.com/nfnt/resize"
)

const (
	maxKeypoints  = 64
	keypointBytes = 18
	briefRadius   = 12
)

type keypoint struct {
	x, y   byte
	lo, hi uint64
}

func encodeKeypoints(points []keypoint) []byte {
	data := make([]byte, 1, 1+keypointBytes*len(points))
	data[0] = byte(len(points))
	for _, p := range points {
		data = append(data, p.x, p.y)
		data = binary.LittleEndian.AppendUint64(data, p.lo)
		data = binary.LittleEndian.AppendUint64(data, p.hi)
	}
	return data
}

func decodeKeypoints(data []byte) []keypoint {
	if len(data) == 0 || data[0] > maxKeypoints || len(data) != 1+keypointBytes*int(data[0]) {
		return nil
	}
	points := make([]keypoint, data[0])
	data = data[1:]
	for i := range points {
		points[i] = keypoint{data[0], data[1], binary.LittleEndian.Uint64(data[2:]), binary.LittleEndian.Uint64(data[10:])}
		data = data[keypointBytes:]
	}
	return points
}

func extractKeypoints(img image.Image) []byte {
	// JPEG already has a luminance plane. Avoid resizing the chroma planes.
	if yuv, ok := img.(*image.YCbCr); ok {
		img = &image.Gray{Pix: yuv.Y, Stride: yuv.YStride, Rect: yuv.Rect}
	}
	points := make([]keypoint, 0, maxKeypoints)
	for _, size := range []int{256, 128} {
		small := resize.Resize(uint(size), uint(size), img, resize.Bilinear)
		gray, ok := small.(*image.Gray)
		if !ok {
			gray = image.NewGray(image.Rect(0, 0, size, size))
			draw.Draw(gray, gray.Rect, small, small.Bounds().Min, draw.Src)
		}
		points = appendCorners(points, gray, size)
		img = gray
	}
	return encodeKeypoints(points)
}

// Keep two separated Harris corners per cell so dense text cannot crowd
// out the rest of the picture. The coarser scale tolerates blur and ringing.
func appendCorners(points []keypoint, img *image.Gray, size int) []keypoint {
	// Leave room for the BRIEF samples and their 5x5 patches.
	interior := image.Rect(0, 0, size, size).Inset(briefRadius + 2)
	cell := size / 4
	for y := 0; y < size; y += cell {
		for x := 0; x < size; x += cell {
			bounds := image.Rect(x, y, x+cell, y+cell).Intersect(interior)
			var prev image.Point
			for range 2 {
				p := strongestCorner(img, bounds, prev)
				if p == (image.Point{}) {
					break
				}
				lo, hi := brief(img, p)
				points = append(points, keypoint{byte(p.X * 256 / size), byte(p.Y * 256 / size), lo, hi})
				prev = p
			}
		}
	}
	return points
}

func strongestCorner(img *image.Gray, bounds image.Rectangle, prev image.Point) image.Point {
	var best image.Point
	var score int64 = 3_000_000 // Ignore weak responses on flat backgrounds.
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			dx, dy := x-prev.X, y-prev.Y
			if dx*dx+dy*dy < 8*8 {
				continue
			}
			if s := harris(img, x, y); s > score {
				score, best = s, image.Pt(x, y)
			}
		}
	}
	return best
}

func harris(img *image.Gray, x, y int) int64 {
	var xx, yy, xy int64
	for j := y - 1; j <= y+1; j++ {
		for i := j*img.Stride + x - 1; i <= j*img.Stride+x+1; i++ {
			dx := int64(img.Pix[i+1]) - int64(img.Pix[i-1])
			dy := int64(img.Pix[i+img.Stride]) - int64(img.Pix[i-img.Stride])
			xx += dx * dx
			yy += dy * dy
			xy += dx * dy
		}
	}
	return xx*yy - xy*xy - (xx+yy)*(xx+yy)/25
}

// The sampling pattern is part of the persisted descriptor format.
var briefPattern = func() [128][2]image.Point {
	rng := rand.New(rand.NewPCG(1, 2))
	offset := func() int { return rng.IntN(2*briefRadius+1) - briefRadius }
	var pairs [128][2]image.Point
	for i := range pairs {
		pairs[i] = [2]image.Point{image.Pt(offset(), offset()), image.Pt(offset(), offset())}
	}
	return pairs
}()

func brief(img *image.Gray, center image.Point) (uint64, uint64) {
	// Compare 5x5 patches rather than individual noisy pixels.
	sum := func(p image.Point) int {
		s := 0
		for y := p.Y - 2; y <= p.Y+2; y++ {
			i := y*img.Stride + p.X - 2
			for _, v := range img.Pix[i : i+5] {
				s += int(v)
			}
		}
		return s
	}
	var desc [2]uint64
	for i, pair := range briefPattern {
		if sum(center.Add(pair[0])) < sum(center.Add(pair[1])) {
			desc[i/64] |= 1 << (i % 64)
		}
	}
	return desc[0], desc[1]
}

// Require a close neighbor that is unambiguously better than the runner-up.
func nearest(p keypoint, points []keypoint) int {
	best, first, second := -1, 129, 129
	for i, q := range points {
		d := bits.OnesCount64(p.lo^q.lo) + bits.OnesCount64(p.hi^q.hi)
		if d < first {
			best, first, second = i, d, first
		} else if d < second {
			second = d
		}
	}
	if first > 26 || second == 0 || 5*first > 4*second {
		return -1
	}
	return best
}

func matchKeypoints(a, b []byte) (inliers int, dx, dy float64, ok bool) {
	left, right := decodeKeypoints(a), decodeKeypoints(b)
	if len(left) < 12 || len(right) < 12 {
		return 0, 0, 0, false
	}
	if bytes.Equal(a, b) {
		return len(left), 0, 0, true
	}
	// Mutual matches prevent repeated UI features from voting more than once.
	shifts := make([]image.Point, 0, len(left))
	for i, p := range left {
		j := nearest(p, right)
		if j >= 0 && nearest(right[j], left) == i {
			q := right[j]
			shifts = append(shifts, image.Pt(int(q.x)-int(p.x), int(q.y)-int(p.y)))
		}
	}
	inliers, dx, dy = translationConsensus(shifts)
	return inliers, dx, dy, true
}

// Vote for a common translation within 8% of each dimension.
func translationConsensus(shifts []image.Point) (inliers int, dx, dy float64) {
	var consensus image.Point
	for _, candidate := range shifts {
		count := 0
		var sum image.Point
		for _, shift := range shifts {
			delta := shift.Sub(candidate)
			if math.Abs(float64(delta.X)) <= 20 && math.Abs(float64(delta.Y)) <= 20 {
				count++
				sum = sum.Add(shift)
			}
		}
		if count > inliers {
			inliers, consensus = count, sum
		} else if count == inliers && consensus != sum {
			// No unambiguous translation for aligning the bands.
			consensus = image.Point{}
		}
	}
	if inliers == 0 {
		return 0, 0, 0
	}
	scale := float64(inliers * 256)
	return inliers, float64(consensus.X) / scale, float64(consensus.Y) / scale
}
