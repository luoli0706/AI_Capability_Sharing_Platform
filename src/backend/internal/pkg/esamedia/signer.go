package esamedia

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// IsAcceleratableImageExt reports whether ext is a raster image extension eligible for ESA acceleration.
// SVG is intentionally excluded so it never leaves the authenticated backend security headers.
func IsAcceleratableImageExt(ext string) bool {
	normalized := strings.ToLower(strings.TrimSpace(ext))
	if normalized == "" {
		return false
	}
	if !strings.HasPrefix(normalized, ".") {
		normalized = "." + normalized
	}
	switch normalized {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico", ".avif":
		return true
	default:
		return false
	}
}

// BuildObfMediaObjectKey constructs an ASCII-only OSS object key without an image extension
// for transport-obfuscated image bytes, e.g. "media-obf/5/123_0123456789abcdef.bin".
func BuildObfMediaObjectKey(prefix string, kbAssetID, docID uint64, fileHash string) string {
	cleanPrefix := strings.Trim(strings.TrimSpace(prefix), "/")
	if cleanPrefix == "" {
		cleanPrefix = "media-obf"
	}

	var sanitizedHash strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(fileHash)) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			sanitizedHash.WriteRune(r)
			if sanitizedHash.Len() >= 16 {
				break
			}
		}
	}

	if sanitizedHash.Len() > 0 {
		return fmt.Sprintf("%s/%d/%d_%s.bin", cleanPrefix, kbAssetID, docID, sanitizedHash.String())
	}
	return fmt.Sprintf("%s/%d/%d.bin", cleanPrefix, kbAssetID, docID)
}

// SignTypeAURL signs an OSS object key using Aliyun ESA Type A URL authentication:
// <baseURL>/<objectKey>?<paramName>=<timestamp>-<rand>-0-<md5(uri-timestamp-rand-0-privateKey)>.
func SignTypeAURL(baseURL, objectKey, privateKey, paramName string, now time.Time) (string, error) {
	return signTypeAURLWithRand(baseURL, objectKey, privateKey, paramName, now, rand.Reader)
}

func signTypeAURLWithRand(baseURL, objectKey, privateKey, paramName string, now time.Time, rng io.Reader) (string, error) {
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if cleanBase == "" {
		return "", fmt.Errorf("esamedia: baseURL is required")
	}
	cleanKey := strings.TrimLeft(strings.TrimSpace(objectKey), "/")
	if cleanKey == "" {
		return "", fmt.Errorf("esamedia: objectKey is required")
	}
	uri := "/" + cleanKey

	cleanSecret := strings.TrimSpace(privateKey)
	if cleanSecret == "" {
		return cleanBase + uri, nil
	}

	cleanParam := strings.TrimSpace(paramName)
	if cleanParam == "" {
		cleanParam = "auth_key"
	}

	randBytes := make([]byte, 16)
	if _, err := io.ReadFull(rng, randBytes); err != nil {
		return "", fmt.Errorf("esamedia: generate rand: %w", err)
	}
	randStr := hex.EncodeToString(randBytes)
	ts := strconv.FormatInt(now.Unix(), 10)
	const uid = "0"

	rawSign := fmt.Sprintf("%s-%s-%s-%s-%s", uri, ts, randStr, uid, cleanSecret)
	sum := md5.Sum([]byte(rawSign))
	md5Hash := hex.EncodeToString(sum[:])

	authVal := fmt.Sprintf("%s-%s-%s-%s", ts, randStr, uid, md5Hash)
	return fmt.Sprintf("%s%s?%s=%s", cleanBase, uri, cleanParam, authVal), nil
}
