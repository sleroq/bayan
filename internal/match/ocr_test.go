package match

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strings"
	"testing"
)

func TestFingerprintTextNormalization(t *testing.T) {
	a := FingerprintText("АеОрСуХ КМТВНЁ! Ж-٣")
	b := FingerprintText("aeopcyxkmtbheж٣")
	if a.Len != 15 || a.Len != b.Len || len(a.Hash) != TextMinHashBytes || !bytes.Equal(a.Hash, b.Hash) {
		t.Fatalf("expected equivalent fingerprints: %+v, %+v", a, b)
	}
}

func TestFingerprintTextLengths(t *testing.T) {
	short := FingerprintText("Я, ты!")
	if short.Len != 3 || short.Hash != nil {
		t.Fatalf("short text: %+v", short)
	}
	one := FingerprintText("яяяя")
	many := FingerprintText(strings.Repeat("я", math.MaxUint16+1))
	if many.Len != math.MaxUint16 || len(one.Hash) != TextMinHashBytes || !bytes.Equal(one.Hash, many.Hash) {
		t.Fatal("repeating one shingle should saturate length without changing the hash")
	}
}

func TestMinHashSimilarity(t *testing.T) {
	const tweet = "Сегодня в парке открылась выставка фотографий дикой природы. Вход свободный до конца недели!"
	original := FingerprintText(tweet + " 12:45 · 1,230 views")
	similarity := func(text string) float64 {
		other := FingerprintText(text)
		matches := 0
		for i, v := range original.Hash {
			if v == other.Hash[i] {
				matches++
			}
		}
		return float64(matches) / TextMinHashBytes
	}
	if s := similarity(tweet + " 12:46"); s < 0.45 {
		t.Errorf("edited footer similarity = %f", s)
	}
	if s := similarity("Combine flour and butter in a large bowl and mix until the dough forms a ball."); s > 0.10 {
		t.Errorf("unrelated text similarity = %f", s)
	}
}

func TestParseTSV(t *testing.T) {
	const row = "5\t1\t1\t1\t1\t1\t0\t0\t10\t10\t"
	tsv := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		row + "75\t Hello \n" + row + "74.99\tnoise\n" + row + "-1\tblock\n" +
		row + "bad\tinvalid\nshort\trow\n" + row + "99.2\tмир\r\n"
	if got := parseTSV(tsv, 75); got != "Hello мир" {
		t.Fatalf("got %q", got)
	}
}

func TestOCRMissingBinary(t *testing.T) {
	o := TesseractOCR{Binary: "./nonexistent-tesseract"}
	fp, err := o.ExtractText(t.Context(), image.NewGray(image.Rect(0, 0, 20, 20)))
	if err == nil || fp.Len != 0 || fp.Hash != nil {
		t.Fatalf("got %+v, %v", fp, err)
	}
}

func TestPrepareOCRSmallImages(t *testing.T) {
	if _, err := prepareOCRImage(&image.Gray{}, 800); !errors.Is(err, errEmptyImage) {
		t.Fatalf("empty image: got %v", err)
	}
	for _, size := range []int{1, 10, 30} {
		img := image.NewGray(image.Rect(0, 0, size, size))
		data, err := prepareOCRImage(img, 800)
		if err != nil || len(data) == 0 {
			t.Errorf("%dx%d: got %d bytes, %v", size, size, len(data), err)
		}
	}
}

func TestOCRPreprocessing(t *testing.T) {
	light, dark := ocrTestImages()
	prepare := func(img image.Image, size uint) []byte {
		data, err := prepareOCRImage(img, size)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if !bytes.Equal(prepare(light, 800), prepare(dark, 800)) {
		t.Fatal("dark and light modes should produce identical JPEGs")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(prepare(light, 200)))
	if err != nil || cfg.Width != 200 || cfg.Height != 60 || cfg.ColorModel != color.GrayModel {
		t.Fatalf("JPEG config: %+v, %v", cfg, err)
	}
}

func TestOCRLightAndDark(t *testing.T) {
	o := NewTesseractOCR()
	if !o.Available() {
		t.Skip("tesseract not in PATH")
	}
	o.Languages = "eng"
	o.MinConfidence = 1
	light, dark := ocrTestImages()
	extract := func(img image.Image) TextFingerprint {
		fp, err := o.ExtractText(t.Context(), img)
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	a, b := extract(light), extract(dark)
	if a.Len != b.Len || len(a.Hash) != TextMinHashBytes || !bytes.Equal(a.Hash, b.Hash) {
		t.Fatalf("expected matching nonempty fingerprints: %+v, %+v", a, b)
	}
}

func ocrTestImages() (*image.Gray, *image.Gray) {
	// Draw HELLO in block letters without a font dependency.
	light := image.NewGray(image.Rect(0, 0, 400, 120))
	draw.Draw(light, light.Bounds(), image.White, image.Point{}, draw.Src)
	for y, row := range []string{
		"#   # ##### #     #      ### ",
		"#   # #     #     #     #   #",
		"#   # #     #     #     #   #",
		"##### ####  #     #     #   #",
		"#   # #     #     #     #   #",
		"#   # #     #     #     #   #",
		"#   # ##### ##### #####  ### ",
	} {
		for x, r := range row {
			if r == '#' {
				rect := image.Rect(0, 0, 10, 10).Add(image.Pt(55+x*10, 25+y*10))
				draw.Draw(light, rect, image.Black, image.Point{}, draw.Src)
			}
		}
	}
	dark := image.NewGray(light.Bounds())
	for i, v := range light.Pix {
		dark.Pix[i] = 255 - v
	}
	return light, dark
}
