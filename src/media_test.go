package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.White)
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestNormalizeVisionImageUsesDetectedFormat(t *testing.T) {
	input := testPNG(t)
	unnamed := attachment{Filename: "max-download", ContentType: "application/octet-stream"}
	meta, use, err := prepareAttachment(unnamed, input)
	if err != nil || use != "image" || meta.Filename != "image.png" || meta.ContentType != "image/png" {
		t.Fatalf("PNG should get a matching extension and MIME: %+v, %v", meta, err)
	}
}

func TestNormalizeVisionImageRejectsAVIF(t *testing.T) {
	payload := []byte("\x00\x00\x00\x18ftypavif\x00\x00\x00\x00avifmif1")
	unnamed := attachment{Filename: "download", ContentType: "application/octet-stream"}
	if _, _, err := prepareAttachment(unnamed, payload); err == nil || !strings.Contains(err.Error(), "image/avif") {
		t.Fatalf("want an unsupported-AVIF error, got %v", err)
	}
}

func TestPrepareAttachmentHandlesAudioMIME(t *testing.T) {
	for _, tc := range []struct {
		media, filename, wantType, wantName string
	}{
		{"audio/mpeg", "download", "audio/mpeg", "audio.mp3"},
		{"audio/x-m4a", "download", "audio/mp4", "audio.m4a"},
		{"audio/x-wav", "download", "audio/wav", "audio.wav"},
		{"application/ogg", "download", "audio/ogg", "audio.ogg"},
	} {
		t.Run(tc.media, func(t *testing.T) {
			got, use, err := prepareAttachment(attachment{Filename: tc.filename, ContentType: tc.media}, nil)
			if err != nil || use != "audio" || got.Filename != tc.wantName || got.ContentType != tc.wantType {
				t.Fatalf("prepare attachment = %+v, %q, %v", got, use, err)
			}
		})
	}
	if _, _, err := prepareAttachment(attachment{Filename: "clip.mp4", ContentType: "video/mp4"}, nil); err == nil {
		t.Fatal("explicit video MIME must not reach audio transcription")
	}
}

func TestNormalizeVisionImageAddsMissingWebPExtension(t *testing.T) {
	payload := []byte("RIFF\x1a\x00\x00\x00WEBPVP8L")
	meta, err := normalizeVisionImage(attachment{Filename: "download", ContentType: "image/webp"}, payload)
	if err != nil || meta.Filename != "image.webp" || meta.ContentType != "image/webp" {
		t.Fatalf("WebP should get a matching filename: %+v, %v", meta, err)
	}
}
