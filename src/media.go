package main

import (
	"bytes"
	"fmt"
	"net/http"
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
