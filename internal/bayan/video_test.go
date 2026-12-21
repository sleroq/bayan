package bayan

import (
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/corona10/goimagehash"
	"github.com/sleroq/bayan/internal/storage"
)

func averageVideoHashDistance(left, right *storage.VideoHashes) (int, error) {
	pairs := [][2]*goimagehash.ImageHash{
		{left.FrameA, right.FrameA},
		{left.FrameB, right.FrameB},
		{left.FrameC, right.FrameC},
		{left.FrameD, right.FrameD},
	}
	distance := 0
	for _, pair := range pairs {
		frameDistance, err := pair[0].Distance(pair[1])
		if err != nil {
			return 0, err
		}
		distance += frameDistance
	}
	return distance / 4, nil
}

func TestExtractVideoFrames(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	t.Run("legacy sampling and file order", func(t *testing.T) {
		dir := t.TempDir()
		video := filepath.Join(dir, "BAAC.mp4")
		cmd := exec.CommandContext(t.Context(), "ffmpeg", "-loglevel", "error",
			"-f", "lavfi", "-i", "color=size=64x64:rate=5:duration=10", "-c:v", "mpeg4", video)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate sample: %v: %s", err, output)
		}
		files, err := extractVideoFrames(t.Context(), video, dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, file := range files {
			names = append(names, file.Name())
		}
		want := []string{"BAAC.mp4", "out1.jpg", "out10.jpg", "out2.jpg", "out3.jpg", "out4.jpg",
			"out5.jpg", "out6.jpg", "out7.jpg", "out8.jpg", "out9.jpg"}
		if !slices.Equal(names, want) {
			t.Fatalf("got %v, want %v", names, want)
		}
		if _, _, err := hashFrames(dir, files); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("failure includes stderr", func(t *testing.T) {
		dir := t.TempDir()
		_, err := extractVideoFrames(t.Context(), filepath.Join(dir, "missing.mp4"), dir)
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok {
			t.Fatalf("expected wrapped FFmpeg exit error, got %v", err)
		}
		stderr := strings.TrimSpace(string(exit.Stderr))
		if stderr == "" || !strings.HasSuffix(err.Error(), stderr) {
			t.Fatalf("expected FFmpeg stderr %q in diagnostic, got %v", stderr, err)
		}
	})
}
