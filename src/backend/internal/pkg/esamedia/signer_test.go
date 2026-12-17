package esamedia

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestIsAcceleratableImageExt(t *testing.T) {
	yes := []string{".png", "PNG", ".jpg", ".JPEG", ".gif", ".webp", ".bmp", ".ico", ".avif", "webp"}
	for _, ext := range yes {
		if !IsAcceleratableImageExt(ext) {
			t.Fatalf("expected %q to be acceleratable", ext)
		}
	}
	no := []string{"", ".svg", "svg", ".pdf", ".md", ".txt", ".vmd", ".html"}
	for _, ext := range no {
		if IsAcceleratableImageExt(ext) {
			t.Fatalf("expected %q NOT to be acceleratable", ext)
		}
	}
}

func TestBuildObfMediaObjectKey(t *testing.T) {
	key := BuildObfMediaObjectKey("/media-obf/", 5, 123, "ABCDEF0123456789deadbeef")
	if key != "media-obf/5/123_abcdef0123456789.bin" {
		t.Fatalf("unexpected key with hash: %q", key)
	}
	noHash := BuildObfMediaObjectKey("", 5, 123, "")
	if noHash != "media-obf/5/123.bin" {
		t.Fatalf("unexpected key without hash: %q", noHash)
	}
	if strings.Contains(key, ".png") || strings.Contains(key, ".jpg") {
		t.Fatalf("key should not contain image extension: %q", key)
	}
}

func TestSignTypeAURL(t *testing.T) {
	fixedTime := time.Unix(1795550000, 0)
	fixedRand := bytes.Repeat([]byte{0xab}, 16)
	expectedRand := hex.EncodeToString(fixedRand)

	signed, err := signTypeAURLWithRand(
		"https://img.7thcv.cn/",
		"media-obf/5/123_abcdef0123456789.bin",
		"my-esa-secret",
		"",
		fixedTime,
		bytes.NewReader(fixedRand),
	)
	if err != nil {
		t.Fatalf("signTypeAURLWithRand failed: %v", err)
	}

	uri := "/media-obf/5/123_abcdef0123456789.bin"
	rawSign := fmt.Sprintf("%s-1795550000-%s-0-my-esa-secret", uri, expectedRand)
	sum := md5.Sum([]byte(rawSign))
	expectedMD5 := hex.EncodeToString(sum[:])
	want := fmt.Sprintf("https://img.7thcv.cn%s?auth_key=1795550000-%s-0-%s", uri, expectedRand, expectedMD5)

	if signed != want {
		t.Fatalf("signed URL mismatch:\ngot:  %s\nwant: %s", signed, want)
	}

	customParam, err := signTypeAURLWithRand(
		"https://img.7thcv.cn",
		"/media-obf/5/123.bin",
		"my-esa-secret",
		"token",
		fixedTime,
		bytes.NewReader(fixedRand),
	)
	if err != nil {
		t.Fatalf("custom param sign failed: %v", err)
	}
	if !strings.Contains(customParam, "?token=1795550000-") {
		t.Fatalf("expected custom param name in %q", customParam)
	}

	noSecret, err := SignTypeAURL("https://img.7thcv.cn", "media-obf/5/123.bin", "", "auth_key", fixedTime)
	if err != nil {
		t.Fatalf("no-secret sign failed: %v", err)
	}
	if noSecret != "https://img.7thcv.cn/media-obf/5/123.bin" {
		t.Fatalf("unexpected no-secret URL: %q", noSecret)
	}
}
