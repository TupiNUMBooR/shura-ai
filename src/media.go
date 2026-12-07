package main

import (
	"bytes"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
)

func imageType(payload []byte) string {
	if len(payload) >= 12 && bytes.Equal(payload[4:8], []byte("ftyp")) {
		switch string(payload[8:12]) {
		case "avif", "avis":
			return "image/avif"
		}
	}
	return http.DetectContentType(payload)
}

func normalizeVisionImage(file attachment, payload []byte) (attachment, error) {
	// Use the format detected from bytes and always give OpenAI a matching extension.
	switch imageType(payload) {
	case "image/jpeg":
		file.Filename, file.ContentType = "image.jpg", "image/jpeg"
	case "image/png":
		file.Filename, file.ContentType = "image.png", "image/png"
	case "image/webp":
		file.Filename, file.ContentType = "image.webp", "image/webp"
	case "image/gif":
		file.Filename, file.ContentType = "image.gif", "image/gif"
	default:
		return file, fmt.Errorf("unsupported image format %s", imageType(payload))
	}
	return file, nil
}

func prepareAttachment(file attachment, payload []byte) (attachment, string, error) {
	declared, _, _ := mime.ParseMediaType(file.ContentType)
	detected := imageType(payload)
	if strings.HasPrefix(detected, "image/") || strings.HasPrefix(declared, "image/") {
		file, err := normalizeVisionImage(file, payload)
		return file, "image", err
	}
	if strings.HasPrefix(declared, "video/") {
		return file, "", fmt.Errorf("unsupported attachment type %s", declared)
	}
	for _, media := range []string{detected, declared} {
		switch media {
		case "application/ogg", "audio/ogg":
			file.Filename, file.ContentType = "audio.ogg", "audio/ogg"
		case "audio/mpeg", "audio/mp3":
			file.Filename, file.ContentType = "audio.mp3", "audio/mpeg"
		case "audio/mp4", "audio/x-m4a", "audio/m4a":
			file.Filename, file.ContentType = "audio.m4a", "audio/mp4"
		case "audio/wave", "audio/wav", "audio/x-wav":
			file.Filename, file.ContentType = "audio.wav", "audio/wav"
		case "audio/webm":
			file.Filename, file.ContentType = "audio.webm", "audio/webm"
		case "audio/flac", "audio/x-flac":
			file.Filename, file.ContentType = "audio.flac", "audio/flac"
		default:
			continue
		}
		return file, "audio", nil
	}
	switch strings.ToLower(filepath.Ext(file.Filename)) {
	case ".ogg", ".m4a", ".mp3", ".mp4", ".mpeg", ".mpga", ".wav", ".webm", ".flac":
		return file, "audio", nil
	default:
		return file, "", fmt.Errorf("unsupported attachment type %q", file.ContentType)
	}
}
