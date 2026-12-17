package match

import (
	"bytes"
	"cmp"
	"context"
	"hash/fnv"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nfnt/resize"
)

const TextMinHashBytes = 64

type TextFingerprint struct {
	Len  uint16 // Normalized rune count, saturated at math.MaxUint16.
	Hash []byte // TextMinHashBytes bytes, or nil on failure or fewer than four runes.
}

type TextExtractor interface {
	ExtractText(ctx context.Context, img image.Image) (TextFingerprint, error)
}

// TesseractOCR uses the defaults from NewTesseractOCR() for zero-valued fields.
type TesseractOCR struct {
	Binary        string
	Languages     string
	MinConfidence float64
	MaxDimension  uint
	Timeout       time.Duration
}

func NewTesseractOCR() *TesseractOCR {
	return &TesseractOCR{
		Binary:        "tesseract",
		Languages:     "rus+eng",
		MinConfidence: 75,
		MaxDimension:  800,
		Timeout:       10 * time.Second,
	}
}

func (o TesseractOCR) Available() bool {
	_, err := exec.LookPath(cmp.Or(o.Binary, NewTesseractOCR().Binary))
	return err == nil
}

func (o TesseractOCR) ExtractText(ctx context.Context, img image.Image) (TextFingerprint, error) {
	defaults := NewTesseractOCR()
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(o.Timeout, defaults.Timeout))
	defer cancel()

	data, err := prepareOCRImage(img, cmp.Or(o.MaxDimension, defaults.MaxDimension))
	if err != nil {
		return TextFingerprint{}, err
	}
	binary := cmp.Or(o.Binary, defaults.Binary)
	langs := cmp.Or(o.Languages, defaults.Languages)
	cmd := exec.CommandContext(ctx, binary, "stdin", "stdout", "-l", langs, "--psm", "3", "--oem", "1", "tsv", "quiet")
	var output bytes.Buffer
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return TextFingerprint{}, cmp.Or(ctx.Err(), err)
	}
	return FingerprintText(parseTSV(output.String(), cmp.Or(o.MinConfidence, defaults.MinConfidence))), nil
}

func prepareOCRImage(img image.Image, maxDimension uint) ([]byte, error) {
	b := img.Bounds()
	if b.Empty() {
		return nil, errEmptyImage
	}
	if uint(max(b.Dx(), b.Dy())) > maxDimension {
		img = resize.Thumbnail(maxDimension, maxDimension, img, resize.Lanczos3)
		b = img.Bounds()
	}
	gray := image.NewGray(b)
	draw.Draw(gray, b, img, b.Min, draw.Src)
	var sum, samples int
	for y := b.Min.Y; y < b.Max.Y; y += 3 {
		for x := b.Min.X; x < b.Max.X; x += 3 {
			sum += int(gray.GrayAt(x, y).Y)
			samples++
		}
	}
	if sum < 110*samples {
		for i, y := range gray.Pix {
			gray.Pix[i] = 255 - y
		}
	}
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, gray, &jpeg.Options{Quality: 85})
	return buf.Bytes(), err
}

func parseTSV(tsv string, minConfidence float64) string {
	_, rows, _ := strings.Cut(tsv, "\n")
	var words []string
	for row := range strings.Lines(rows) {
		cols := strings.SplitN(row, "\t", 13)
		if len(cols) < 12 {
			continue
		}
		conf, err := strconv.ParseFloat(cols[10], 64)
		word := strings.TrimSpace(cols[11])
		if err == nil && conf >= minConfidence && conf <= 100 && word != "" {
			words = append(words, word)
		}
	}
	return strings.Join(words, " ")
}

var homoglyphs = map[rune]rune{
	'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'у': 'y', 'х': 'x',
	'к': 'k', 'м': 'm', 'т': 't', 'в': 'b', 'н': 'h', 'ё': 'e',
}

func FingerprintText(text string) TextFingerprint {
	var runes []rune
	for _, r := range strings.ToLower(text) {
		if latin, ok := homoglyphs[r]; ok {
			r = latin
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			runes = append(runes, r)
		}
	}
	fp := TextFingerprint{Len: uint16(min(len(runes), math.MaxUint16))}
	if len(runes) < 4 {
		return fp
	}
	shingles := make(map[string]struct{})
	for i := 4; i <= len(runes); i++ {
		shingles[string(runes[i-4:i])] = struct{}{}
	}
	fp.Hash = minHash(shingles)
	return fp
}

func minHash(shingles map[string]struct{}) []byte {
	var minima [TextMinHashBytes]uint64
	for i := range minima {
		minima[i] = math.MaxUint64
	}
	h := fnv.New64a()
	for shingle := range shingles {
		h.Reset()
		h.Write([]byte(shingle))
		seed := h.Sum64()
		// Double hashing: advance by h2 to generate h1 + k*h2.
		value, step := fmix64(seed), fmix64(seed^0x9e3779b97f4a7c15)
		for i := range minima {
			minima[i] = min(minima[i], value)
			value += step
		}
	}
	hash := make([]byte, TextMinHashBytes)
	for i, v := range minima {
		hash[i] = byte(v)
	}
	return hash
}

// MurmurHash3's 64-bit finalizer.
func fmix64(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	return x ^ (x >> 33)
}
